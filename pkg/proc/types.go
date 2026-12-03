package proc

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/mux"
	"github.com/gorilla/websocket"

	"github.com/mittwald/mittnite/internal/config"
)

const (
	// ShutdownWaitingTimeSeconds is the default stopTimeout of a job: the
	// time between SIGTERM and SIGKILL when mittnite shuts down
	ShutdownWaitingTimeSeconds = 10
)

var TimeLayouts = map[string]string{
	"RFC3339":     time.RFC3339,
	"RFC3339Nano": time.RFC3339Nano,
	"RFC1123":     time.RFC1123,
	"RFC1123Z":    time.RFC1123Z,
	"RFC850":      time.RFC850,
	"RFC822":      time.RFC822,
	"RFC822Z":     time.RFC822Z,
	"Layout":      time.Layout,
	"ANSIC":       time.ANSIC,
	"UnixDate":    time.UnixDate,
	"RubyDate":    time.RubyDate,
	"Kitchen":     time.Kitchen,
	"Stamp":       time.Stamp,
	"StampMilli":  time.StampMilli,
	"StampMicro":  time.StampMicro,
	"StampNano":   time.StampNano,
	"DateTime":    time.DateTime,
	"DateOnly":    time.DateOnly,
	"TimeOnly":    time.TimeOnly,
}

type Runner struct {
	jobs        []Job
	bootJobs    []*BootJob
	api         *Api
	waitGroup   *sync.WaitGroup
	ctx         context.Context
	errChan     chan error
	keepRunning bool

	// stopMu guards jobStops and shuttingDown; job runs are started from
	// Run and from the API, and a job may have more than one live run
	stopMu       sync.Mutex
	jobStops     map[string][]*jobStop
	shuttingDown bool

	// shutdownTimeout is the safety net for the job shutdown, see stopBudget
	shutdownTimeout time.Duration
	// stopNowTimeout is the safety net for stopJobsNow, see stopNowBudget
	stopNowTimeout time.Duration
	// runDone is closed when Run returns; it ends the shutdown watcher
	runDone chan struct{}

	IgnitionConfig *config.Ignition
}

// jobStop belongs to one started job goroutine: cancel tells the job to
// terminate its process, done is closed once the goroutine has returned.
type jobStop struct {
	cancel context.CancelFunc
	done   chan struct{}

	after []string      // jobs that must have exited before the stop
	delay time.Duration // wait after those before the stop
}

type Api struct {
	listenAddr string
	srv        *http.Server
	router     *mux.Router
	upgrader   websocket.Upgrader
}

func NewApi(listenAddress string) *Api {
	return &Api{
		router:     mux.NewRouter(),
		listenAddr: listenAddress,
		upgrader: websocket.Upgrader{
			ReadBufferSize:  1024,
			WriteBufferSize: 1024,
		},
	}
}

type baseJob struct {
	Config *config.BaseJobConfig

	ctx       context.Context
	interrupt context.CancelFunc
	stdErrWg  sync.WaitGroup
	stdOutWg  sync.WaitGroup

	cmd          *exec.Cmd
	restart      atomic.Bool
	stop         atomic.Bool
	stopExpected atomic.Bool
	stdout       *os.File
	stderr       *os.File
	lastError    error
	stopTimeout  time.Duration

	// maxWaitAfterKill bounds the wait for the process to exit after
	// SIGKILL; 0 waits until it has exited
	maxWaitAfterKill time.Duration

	phaseMu sync.Mutex
	phase   JobPhase
}

type BootJob struct {
	baseJob
	Config *config.BootJobConfig

	timeout time.Duration
}

type CommonJob struct {
	baseJob
	Config *config.JobConfig

	watchingFiles map[string]time.Time
	stopDelay     time.Duration
}

type CommonJobStatus struct {
	Pid     int               `json:"pid,omitempty"`
	Running bool              `json:"running"`
	Phase   JobPhase          `json:"phase"`
	Config  *config.JobConfig `json:"config"`
}

type LazyJob struct {
	CommonJob

	process *os.Process

	lazyStartLock     sync.Mutex
	processWg         sync.WaitGroup // running startOnce of the lazy process
	activeConnections uint32

	spinUpTimeout        time.Duration
	coolDownTimeout      time.Duration
	lastConnectionClosed time.Time
}

type Job interface {
	Init()
	Run(context.Context, chan<- error) error
	Watch()
	Reset()

	GetPhase() JobPhase
	SetPhase(JobPhaseReason)
	GetName() string
}

// init initializes the baseJob in place; baseJob must not be copied once
// initialized, since it contains sync.WaitGroup and atomic.Bool fields.
// Configured log files are not opened here — startOnce does that on every
// start — so constructors stay free of file I/O and a broken log path of a
// boot job can be rescued by its canFail handling instead of failing the
// construction.
func (job *baseJob) init(jobConfig *config.BaseJobConfig) {
	job.Config = jobConfig
	job.stdout = os.Stdout
	job.stderr = os.Stderr
	job.SetPhase(JobPhaseReasonAwaitingReadiness)
}

// validateStdFiles opens and immediately closes the configured log files, so
// broken log paths fail at config load without holding file handles;
// startOnce is the single owner of the per-run handles.
func validateStdFiles(jobConfig *config.BaseJobConfig) error {
	for _, path := range []string{jobConfig.Stdout, jobConfig.Stderr} {
		if path == "" {
			continue
		}

		f, err := prepareStdFile(path)
		if err != nil {
			return err
		}
		f.Close()
	}

	return nil
}

func (job *baseJob) CreateAndOpenStdFile(jobConfig *config.BaseJobConfig) error {
	if jobConfig.Stdout != "" {
		stdout, err := prepareStdFile(jobConfig.Stdout)
		if err != nil {
			return err
		}
		job.stdout = stdout
	}

	if jobConfig.Stderr != "" {
		if jobConfig.Stderr == jobConfig.Stdout {
			job.stderr = job.stdout
			return nil
		}

		stderr, err := prepareStdFile(jobConfig.Stderr)
		if err != nil {
			return err
		}
		job.stderr = stderr
	}

	return nil
}

func NewCommonJob(c *config.JobConfig) (*CommonJob, error) {
	j := CommonJob{
		Config: c,
	}

	j.baseJob.init(&c.BaseJobConfig)

	if err := validateStdFiles(&c.BaseJobConfig); err != nil {
		return nil, err
	}

	if err := j.parseStopConfig(); err != nil {
		return nil, err
	}

	return &j, nil
}

func NewLazyJob(c *config.JobConfig) (*LazyJob, error) {
	j := LazyJob{
		CommonJob: CommonJob{
			Config: c,
		},
	}

	j.baseJob.init(&c.BaseJobConfig)

	if err := validateStdFiles(&c.BaseJobConfig); err != nil {
		return nil, err
	}

	if err := j.parseStopConfig(); err != nil {
		return nil, err
	}

	if c.Laziness.SpinUpTimeout != "" {
		t, err := time.ParseDuration(c.Laziness.SpinUpTimeout)
		if err != nil {
			return nil, err
		}

		j.spinUpTimeout = t
	} else {
		j.spinUpTimeout = 5 * time.Second
	}

	if c.Laziness.CoolDownTimeout != "" {
		t, err := time.ParseDuration(c.Laziness.CoolDownTimeout)
		if err != nil {
			return nil, err
		}

		j.coolDownTimeout = t
	} else {
		j.coolDownTimeout = 15 * time.Minute
	}

	return &j, nil
}

func NewBootJob(c *config.BootJobConfig) (*BootJob, error) {
	bj := BootJob{
		Config: c,
	}

	bj.baseJob.init(&c.BaseJobConfig)
	// below the 5s slack of bootShutdownTimeout
	bj.maxWaitAfterKill = 2 * time.Second

	t, err := parseStopTimeout(c.StopTimeout)
	if err != nil {
		return nil, err
	}
	bj.stopTimeout = t

	if ts := c.Timeout; ts != "" {
		t, err := time.ParseDuration(ts)
		if err != nil {
			return nil, err
		}

		bj.timeout = t
	} else {
		bj.timeout = 30 * time.Second
	}

	return &bj, nil
}

// parseStopConfig reads stopTimeout and stopDelay of a common or lazy job.
func (job *CommonJob) parseStopConfig() error {
	t, err := parseStopTimeout(job.Config.StopTimeout)
	if err != nil {
		return err
	}
	job.stopTimeout = t

	d, err := parseDuration("stopDelay", job.Config.StopDelay, 0)
	if err != nil {
		return err
	}
	job.stopDelay = d

	return nil
}

// parseDuration parses a non-negative Go duration; an empty value yields def.
func parseDuration(name, value string, def time.Duration) (time.Duration, error) {
	if value == "" {
		return def, nil
	}

	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q: %w", name, value, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("invalid %s %q: must not be negative", name, value)
	}

	return d, nil
}

// parseStopTimeout parses a job's stopTimeout; it must be positive, an empty
// value yields the default.
func parseStopTimeout(value string) (time.Duration, error) {
	d, err := parseDuration("stopTimeout", value, ShutdownWaitingTimeSeconds*time.Second)
	if err != nil {
		return 0, err
	}
	if d == 0 {
		return 0, fmt.Errorf("invalid stopTimeout %q: must be positive", value)
	}
	return d, nil
}

// effectiveStopTimeout is the time between SIGTERM and SIGKILL on shutdown;
// jobs built without a constructor (stopTimeout unset) get the default.
func (job *baseJob) effectiveStopTimeout() time.Duration {
	if job.stopTimeout <= 0 {
		return ShutdownWaitingTimeSeconds * time.Second
	}
	return job.stopTimeout
}
