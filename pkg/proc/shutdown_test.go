package proc

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/pprof"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/mittwald/mittnite/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateStopOrder(t *testing.T) {
	job := func(name string, after ...string) config.JobConfig {
		return config.JobConfig{BaseJobConfig: config.BaseJobConfig{Name: name}, StopAfter: after}
	}

	assert.NoError(t, validateStopOrder([]config.JobConfig{job("api"), job("master", "api"), job("cron")}))
	assert.ErrorContains(t, validateStopOrder([]config.JobConfig{job("master", "api")}), `unknown job "api"`)
	assert.ErrorContains(t, validateStopOrder([]config.JobConfig{job("master", "master")}), "must not name the job itself")
	assert.ErrorContains(t, validateStopOrder([]config.JobConfig{job("a", "b"), job("b", "c"), job("c", "a")}), "stopAfter cycle")

	// duplicate names: the runner uses the first definition, the API may start
	// another one, so a cycle through any definition is rejected
	assert.ErrorContains(t, validateStopOrder([]config.JobConfig{job("a", "b"), job("b", "a"), job("a")}), "stopAfter cycle")
	assert.ErrorContains(t, validateStopOrder([]config.JobConfig{job("a"), job("a", "a")}), "must not name the job itself")

	lazy := func(name string, after ...string) config.JobConfig {
		j := job(name, after...)
		j.Laziness = &config.Laziness{}
		return j
	}
	assert.ErrorContains(t, validateStopOrder([]config.JobConfig{lazy("web"), job("db", "web")}), `must not name the lazy job "web"`)
	assert.ErrorContains(t, validateStopOrder([]config.JobConfig{job("db"), lazy("web", "db")}), "not supported for lazy jobs")
}

func TestStopJobsInOrderCancelsEveryLiveRunOfAJob(t *testing.T) {
	runner := NewRunner(context.Background(), nil, false, &config.Ignition{})

	newRun := func(after ...string) (*jobStop, context.Context) {
		ctx, cancel := context.WithCancel(context.Background())
		return &jobStop{cancel: cancel, done: make(chan struct{}), after: after}, ctx
	}

	// two runs of "api" (startJob admits one live run per name; the registry
	// keeps a list regardless) and one "master" run waiting for api
	api1, api1Ctx := newRun()
	api2, api2Ctx := newRun()
	master, masterCtx := newRun("api")
	runner.jobStops["api"] = []*jobStop{api1, api2}
	runner.jobStops["master"] = []*jobStop{master}

	runner.stopJobsInOrder()

	for _, ctx := range []context.Context{api1Ctx, api2Ctx} {
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
			t.Fatal("every run of api must be cancelled")
		}
	}

	close(api1.done)
	select {
	case <-masterCtx.Done():
		t.Fatal("master must wait for all runs of api")
	case <-time.After(100 * time.Millisecond):
	}

	close(api2.done)
	select {
	case <-masterCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("master must be cancelled once all runs of api have exited")
	}
}

func TestNewCommonJobRejectsInvalidStopConfig(t *testing.T) {
	for _, c := range []config.JobConfig{
		{BaseJobConfig: config.BaseJobConfig{Name: "a", Command: "true", StopTimeout: "soon"}},
		{BaseJobConfig: config.BaseJobConfig{Name: "a", Command: "true", StopTimeout: "0s"}},
		{BaseJobConfig: config.BaseJobConfig{Name: "a", Command: "true"}, StopDelay: "-1s"},
	} {
		_, err := NewCommonJob(&c)
		assert.Error(t, err, "%+v", c)
	}
}

func TestShutdownTimeoutFollowsLongestStopChain(t *testing.T) {
	ignitionConfig := &config.Ignition{Jobs: []config.JobConfig{
		{BaseJobConfig: config.BaseJobConfig{Name: "api", Command: "true", StopTimeout: "15m"}},
		{BaseJobConfig: config.BaseJobConfig{Name: "master", Command: "true", StopTimeout: "1m"}, StopAfter: []string{"api"}, StopDelay: "30s"},
		{BaseJobConfig: config.BaseJobConfig{Name: "cron", Command: "true"}},
	}}

	runner := NewRunner(context.Background(), nil, false, ignitionConfig)
	require.NoError(t, runner.Init())

	// api: 15m + 1s drain; master: after api, 30s delay + 1m + 1s drain; + 5s
	assert.Equal(t, 15*time.Minute+time.Second+30*time.Second+time.Minute+time.Second+5*time.Second, runner.shutdownTimeout)
}

// runUntilStarted starts the runner and waits until all jobs are running and
// every file in ready exists (written by the job once its trap is installed).
func runUntilStarted(t *testing.T, ignitionConfig *config.Ignition, ready ...string) (cancel context.CancelFunc, result <-chan error) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	runner := NewRunner(ctx, nil, false, ignitionConfig)
	require.NoError(t, runner.Init())

	runResult := make(chan error, 1)
	go func() { runResult <- runner.Run() }()

	require.Eventually(t, func() bool {
		for _, job := range runner.jobs {
			if !job.GetPhase().Is(JobPhaseReasonStarted) {
				return false
			}
		}
		for _, f := range ready {
			if _, err := os.Stat(f); err != nil {
				return false
			}
		}
		return true
	}, 5*time.Second, 20*time.Millisecond, "jobs should start")

	return cancel, runResult
}

func TestShutdownKillsJobAfterItsStopTimeout(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "ready")
	ignitionConfig := &config.Ignition{Jobs: []config.JobConfig{{
		BaseJobConfig: config.BaseJobConfig{
			Name:        "ignores-sigterm",
			Command:     "sh",
			Args:        []string{"-c", `trap "" TERM; touch ` + ready + `; while :; do sleep 0.1; done`},
			StopTimeout: "1s",
		},
	}}}

	cancel, runResult := runUntilStarted(t, ignitionConfig, ready)

	start := time.Now()
	cancel()

	select {
	case <-runResult:
	case <-time.After(8 * time.Second):
		t.Fatal("runner did not return; the default 10s stop timeout was used")
	}

	elapsed := time.Since(start)
	assert.GreaterOrEqual(t, elapsed, time.Second, "SIGKILL must not come before stopTimeout")
	assert.Less(t, elapsed, 5*time.Second, "SIGKILL must come right after stopTimeout")
}

func TestShutdownStopsJobsAfterTheirStopAfterJobsAndDelay(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "order")
	apiReady, masterReady := filepath.Join(dir, "api-ready"), filepath.Join(dir, "master-ready")

	// api needs 1s after SIGTERM; master must only get its SIGTERM once api has
	// exited and the stopDelay has passed
	ignitionConfig := &config.Ignition{Jobs: []config.JobConfig{
		{
			BaseJobConfig: config.BaseJobConfig{
				Name:    "master",
				Command: "sh",
				Args:    []string{"-c", `trap "echo master >> ` + marker + `; exit 0" TERM; touch ` + masterReady + `; while :; do sleep 0.1; done`},
			},
			StopAfter: []string{"api"},
			StopDelay: "300ms",
		},
		{
			BaseJobConfig: config.BaseJobConfig{
				Name:    "api",
				Command: "sh",
				Args:    []string{"-c", `trap "sleep 1; echo api >> ` + marker + `; exit 0" TERM; touch ` + apiReady + `; while :; do sleep 0.1; done`},
			},
		},
	}}

	cancel, runResult := runUntilStarted(t, ignitionConfig, apiReady, masterReady)

	start := time.Now()
	cancel()

	select {
	case err := <-runResult:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(10 * time.Second):
		t.Fatal("runner did not return after context cancellation")
	}

	content, err := os.ReadFile(marker)
	require.NoError(t, err)
	assert.Equal(t, "api\nmaster\n", string(content), "master must be stopped after api has exited")
	assert.GreaterOrEqual(t, time.Since(start), 1300*time.Millisecond, "master must be stopped only after api (1s) and stopDelay (300ms)")
}

func TestFatalJobErrorStopsTheRemainingJobs(t *testing.T) {
	maxAttempts := 1
	ignitionConfig := &config.Ignition{Jobs: []config.JobConfig{
		{
			BaseJobConfig: config.BaseJobConfig{Name: "long-running", Command: "sleep", Args: []string{"30"}},
		},
		{
			BaseJobConfig: config.BaseJobConfig{Name: "failing", Command: "sh", Args: []string{"-c", "sleep 0.5; exit 1"}},
			MaxAttempts:   &maxAttempts,
		},
	}}

	runner := NewRunner(context.Background(), nil, false, ignitionConfig)
	require.NoError(t, runner.Init())

	runResult := make(chan error, 1)
	go func() { runResult <- runner.Run() }()

	select {
	case err := <-runResult:
		require.ErrorContains(t, err, "failing")
	case <-time.After(10 * time.Second):
		t.Fatal("runner did not return the job error")
	}

	// the parent context is never cancelled here; the runner itself must have
	// stopped the remaining job before it returns
	assert.True(t, runner.jobs[0].GetPhase().Is(JobPhaseReasonStopped), "long-running job should be stopped before Run returns")
}

func TestFatalJobErrorStopsRemainingJobsWithoutStopOrder(t *testing.T) {
	maxAttempts := 1
	dir := t.TempDir()
	marker := filepath.Join(dir, "order")
	apiReady, masterReady := filepath.Join(dir, "api-ready"), filepath.Join(dir, "master-ready")

	// master waits for api in the ordered shutdown; api needs 2s after
	// SIGTERM. After a fatal error both must get SIGTERM at once.
	ignitionConfig := &config.Ignition{Jobs: []config.JobConfig{
		{
			BaseJobConfig: config.BaseJobConfig{
				Name:    "master",
				Command: "sh",
				Args:    []string{"-c", `trap "echo master >> ` + marker + `; exit 0" TERM; touch ` + masterReady + `; while :; do sleep 0.1; done`},
			},
			StopAfter: []string{"api"},
			StopDelay: "5s",
		},
		{
			BaseJobConfig: config.BaseJobConfig{
				Name:    "api",
				Command: "sh",
				Args:    []string{"-c", `trap "sleep 2; echo api >> ` + marker + `; exit 0" TERM; touch ` + apiReady + `; while :; do sleep 0.1; done`},
			},
		},
		{
			BaseJobConfig: config.BaseJobConfig{
				Name:    "failing",
				Command: "sh",
				Args:    []string{"-c", "while [ ! -e " + apiReady + " ] || [ ! -e " + masterReady + " ]; do sleep 0.1; done; exit 1"},
			},
			MaxAttempts: &maxAttempts,
		},
	}}

	runner := NewRunner(context.Background(), nil, false, ignitionConfig)
	require.NoError(t, runner.Init())

	runResult := make(chan error, 1)
	go func() { runResult <- runner.Run() }()

	select {
	case err := <-runResult:
		require.ErrorContains(t, err, "failing")
	case <-time.After(15 * time.Second):
		t.Fatal("runner did not return the job error")
	}

	content, err := os.ReadFile(marker)
	require.NoError(t, err)
	assert.Equal(t, "master\napi\n", string(content), "master must not wait for api after a fatal error")
}

func TestLazyJobDoesNotStartAfterCancellation(t *testing.T) {
	job, err := NewLazyJob(&config.JobConfig{
		BaseJobConfig: config.BaseJobConfig{Name: "lazy", Command: "sleep", Args: []string{"30"}},
		Laziness:      &config.Laziness{},
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	assert.ErrorIs(t, job.AssertStarted(ctx), context.Canceled)
	assert.Nil(t, job.process, "no process must be started once the context is cancelled")
}

func TestListenerClosesAcceptedConnectionWhenShutdownWinsTheStart(t *testing.T) {
	job, err := NewLazyJob(&config.JobConfig{
		BaseJobConfig: config.BaseJobConfig{Name: "lazy", Command: "sleep", Args: []string{"30"}},
		Laziness:      &config.Laziness{},
	})
	require.NoError(t, err)

	listener, err := NewListener(job, &config.Listener{Address: "127.0.0.1:0", Forward: "127.0.0.1:1"})
	require.NoError(t, err)
	addr := listener.socket.Addr().String()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	accepted := make(chan struct{})
	testHookAccepted = func() { close(accepted) }
	defer func() { testHookAccepted = nil }()

	// hold the start lock, so the accept loop blocks in AssertStarted with
	// the accepted connection in hand while the shutdown begins
	job.lazyStartLock.Lock()

	runResult := make(chan error, 1)
	go func() { runResult <- listener.Run(ctx) }()

	client, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer client.Close()

	<-accepted // the accept loop calls AssertStarted next, which blocks on the lock
	cancel()
	require.ErrorIs(t, <-runResult, context.Canceled)
	job.lazyStartLock.Unlock()

	// the accepted connection must be closed instead of being left hanging
	require.NoError(t, client.SetReadDeadline(time.Now().Add(3*time.Second)))
	_, err = client.Read(make([]byte, 1))
	assert.ErrorIs(t, err, io.EOF, "accepted connection must be closed on shutdown")

	// and the listening socket must be closed, so new clients are refused
	assert.Eventually(t, func() bool {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			return true
		}
		c.Close()
		return false
	}, 3*time.Second, 50*time.Millisecond, "listener socket must be closed on shutdown")

	assert.Nil(t, job.process, "no process must be started")
}

func TestStartJobIsRefusedOnceShuttingDown(t *testing.T) {
	ignitionConfig := &config.Ignition{Jobs: []config.JobConfig{
		{BaseJobConfig: config.BaseJobConfig{Name: "late", Command: "sleep", Args: []string{"30"}}},
	}}

	runner := NewRunner(context.Background(), nil, false, ignitionConfig)
	require.NoError(t, runner.Init())
	runner.errChan = make(chan error, 1)
	runner.waitGroup = &sync.WaitGroup{}

	runner.stopJobsNow() // shutdown has begun
	assert.ErrorIs(t, runner.startJob(runner.jobs[0], JobPhaseReasonUnknown), errShuttingDown)

	assert.Empty(t, runner.jobStops, "no run must be registered once the shutdown has begun")

	done := make(chan struct{})
	go func() { runner.waitGroup.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("no run must be counted in the wait group once the shutdown has begun")
	}
}

func TestStartJobBeforeRunIsRefusedWithoutBlockingTheRunner(t *testing.T) {
	ignitionConfig := &config.Ignition{Jobs: []config.JobConfig{
		{BaseJobConfig: config.BaseJobConfig{Name: "early", Command: "sleep", Args: []string{"30"}}},
	}}

	runner := NewRunner(context.Background(), nil, false, ignitionConfig)
	require.NoError(t, runner.Init())

	// e.g. a start via the API before Run has set up the wait group
	require.NotPanics(t, func() {
		assert.ErrorIs(t, runner.startJob(runner.jobs[0], JobPhaseReasonUnknown), errRunnerNotRunning)
	})
	assert.Empty(t, runner.jobStops)

	locked := make(chan struct{})
	go func() { runner.stopJobsNow(); close(locked) }()
	select {
	case <-locked:
	case <-time.After(time.Second):
		t.Fatal("stopMu must not stay locked after a refused start")
	}
}

func TestConcurrentStartsOfAJobAdmitOneRun(t *testing.T) {
	watched := filepath.Join(t.TempDir(), "watched.conf")
	require.NoError(t, os.WriteFile(watched, []byte("x"), 0o644))

	ignitionConfig := &config.Ignition{Jobs: []config.JobConfig{
		{
			BaseJobConfig: config.BaseJobConfig{Name: "watched", Command: "sleep", Args: []string{"30"}},
			Watches:       []config.Watch{{Filename: watched}},
		},
	}}

	runner := NewRunner(context.Background(), nil, false, ignitionConfig)
	require.NoError(t, runner.Init())
	runner.errChan = make(chan error, 2)
	runner.waitGroup = &sync.WaitGroup{}

	// e.g. two API starts of the same job at once: runs of a job share its
	// state, so -race reports the overlap if both are admitted
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- runner.startJob(runner.jobs[0], JobPhaseReasonUnknown) }()
	}
	errs := []error{<-results, <-results}
	assert.ElementsMatch(t, []error{nil, errJobHasLiveRun}, errs, "exactly one start must be admitted")

	runner.stopJobsNow()
	done := make(chan struct{})
	go func() { runner.waitGroup.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("the run did not stop")
	}
}

func TestStopBudgetCoversEveryDefinitionOfAJob(t *testing.T) {
	job := func(stopTimeout string) config.JobConfig {
		return config.JobConfig{BaseJobConfig: config.BaseJobConfig{Name: "api", Command: "true", StopTimeout: stopTimeout}}
	}

	// the runner keeps the first definition, the API may start another one;
	// the longest is neither the first nor the last
	runner := NewRunner(context.Background(), nil, false, &config.Ignition{Jobs: []config.JobConfig{job("20s"), job("2m"), job("30s")}})
	require.NoError(t, runner.Init())

	assert.Equal(t, 2*time.Minute+time.Second+5*time.Second, runner.shutdownTimeout)
	assert.Equal(t, 2*time.Minute+time.Second+5*time.Second, runner.stopNowTimeout)
}

func TestStopHelpersEndWithRun(t *testing.T) {
	helpers := func() int {
		var buf bytes.Buffer
		require.NoError(t, pprof.Lookup("goroutine").WriteTo(&buf, 1))
		return strings.Count(buf.String(), "proc.(*Runner).stopJobsInOrder.func")
	}

	runner := NewRunner(context.Background(), nil, false, &config.Ignition{})
	runner.runDone = make(chan struct{})

	cancelled := make(chan string, 2)
	api := &jobStop{cancel: func() {}, done: make(chan struct{})} // never exits
	master := &jobStop{cancel: func() { cancelled <- "master" }, done: make(chan struct{}), after: []string{"api"}}
	cron := &jobStop{cancel: func() { cancelled <- "cron" }, done: make(chan struct{}), delay: time.Hour}
	runner.jobStops["api"] = []*jobStop{api}
	runner.jobStops["master"] = []*jobStop{master}
	runner.jobStops["cron"] = []*jobStop{cron}

	runner.stopJobsInOrder()
	require.Eventually(t, func() bool { return helpers() == 2 }, 3*time.Second, 20*time.Millisecond,
		"master waits for api, cron for its delay")

	close(runner.runDone) // e.g. Run returned after the safety timeout

	assert.Eventually(t, func() bool { return helpers() == 0 }, 3*time.Second, 20*time.Millisecond,
		"the helpers must end with Run")
	assert.Empty(t, cancelled, "no job must be cancelled out of order once Run has returned")
}

func TestTickRestartsAFailedJobOnceItsRunHasExited(t *testing.T) {
	ignitionConfig := &config.Ignition{Jobs: []config.JobConfig{
		{BaseJobConfig: config.BaseJobConfig{Name: "failing", Command: "sleep", Args: []string{"30"}}},
	}}

	runner := NewRunner(context.Background(), nil, true, ignitionConfig)
	require.NoError(t, runner.Init())
	runner.errChan = make(chan error, 1)
	runner.waitGroup = &sync.WaitGroup{}
	job := runner.jobs[0].(*CommonJob)

	// the failed run has set its phase but not exited yet
	oldRun := &jobStop{cancel: func() {}, done: make(chan struct{})}
	runner.jobStops["failing"] = []*jobStop{oldRun}
	job.SetPhase(JobPhaseReasonFailed)

	runner.tick()
	assert.Equal(t, []*jobStop{oldRun}, runner.jobStops["failing"], "no restart while the old run is live")
	assert.True(t, job.GetPhase().Is(JobPhaseReasonFailed), "the phase must stay for the next tick")

	runner.unregisterJobStop("failing", oldRun)
	runner.tick()
	assert.Len(t, runner.jobStops["failing"], 1, "the failed job must be restarted once its run has exited")

	runner.stopJobsNow()
	done := make(chan struct{})
	go func() { runner.waitGroup.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("the run did not stop")
	}
}

func TestAPIStartAnswersARefusedStart(t *testing.T) {
	ignitionConfig := &config.Ignition{Jobs: []config.JobConfig{
		{BaseJobConfig: config.BaseJobConfig{Name: "api", Command: "sleep", Args: []string{"30"}, Controllable: true}},
	}}

	runner := NewRunner(context.Background(), nil, false, ignitionConfig)
	require.NoError(t, runner.Init())
	runner.errChan = make(chan error, 1)
	runner.waitGroup = &sync.WaitGroup{}
	job := runner.jobs[0].(*CommonJob)

	call := func(handler http.HandlerFunc) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/job/api/start", nil)
		req = req.WithContext(context.WithValue(req.Context(), contextKeyJob, job))
		rec := httptest.NewRecorder()
		handler(rec, req)
		return rec.Code
	}

	// a live run that has no process (yet): IsRunning is false
	runner.jobStops["api"] = []*jobStop{{cancel: func() {}, done: make(chan struct{})}}
	assert.Equal(t, http.StatusConflict, call(runner.apiV1StartJob))
	assert.Equal(t, http.StatusConflict, call(runner.apiV1RestartJob))
	delete(runner.jobStops, "api")

	runner.stopJobsNow()
	assert.Equal(t, http.StatusServiceUnavailable, call(runner.apiV1StartJob))
	assert.Equal(t, http.StatusServiceUnavailable, call(runner.apiV1RestartJob))
}

func TestAPIRestartRejectsRunningJobDuringShutdown(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		name := "ordered shutdown"
		if canceled {
			name = "canceled runner context"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			runner := NewRunner(ctx, nil, false, &config.Ignition{Jobs: []config.JobConfig{
				{BaseJobConfig: config.BaseJobConfig{Name: "backend", Command: "sleep", Args: []string{"30"}}},
			}})
			require.NoError(t, runner.Init())
			job := runner.jobs[0].(*CommonJob)
			job.cmd = exec.Command("sleep", "30")
			job.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			job.interrupt = func() {}
			require.NoError(t, job.cmd.Start())
			t.Cleanup(func() {
				_ = job.cmd.Process.Kill()
				_ = job.cmd.Wait()
			})
			require.True(t, job.IsRunning())

			if canceled {
				cancel()
			} else {
				runner.stopJobsInOrder()
			}

			req := httptest.NewRequest(http.MethodPost, "/v1/job/backend/restart", nil)
			req = req.WithContext(context.WithValue(req.Context(), contextKeyJob, job))
			rec := httptest.NewRecorder()
			runner.apiV1RestartJob(rec, req)

			assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
			assert.Contains(t, rec.Body.String(), errShuttingDown.Error())
			assert.False(t, job.restart.Load(), "rejected restart must not request a replacement process")
			assert.True(t, job.IsRunning(), "rejected restart must leave the process running")
		})
	}
}
