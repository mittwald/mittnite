package proc

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"

	"github.com/mittwald/mittnite/internal/config"
	log "github.com/sirupsen/logrus"
)

func NewRunner(ctx context.Context, api *Api, keepRunning bool, ignitionConfig *config.Ignition) *Runner {
	return &Runner{
		IgnitionConfig: ignitionConfig,
		ctx:            ctx,
		jobs:           []Job{},
		bootJobs:       make([]*BootJob, 0, len(ignitionConfig.BootJobs)),
		api:            api,
		keepRunning:    keepRunning,
		jobStops:       map[string][]*jobStop{},
	}
}

func (r *Runner) StartAPI() error {
	return r.startAPIV1()
}

func waitGroupToChannel(wg *sync.WaitGroup) <-chan struct{} {
	d := make(chan struct{})
	go func() {
		wg.Wait()
		close(d)
	}()

	return d
}

func (r *Runner) Boot() error {
	wg := sync.WaitGroup{}
	bootErrs := make(chan error)

	for j := range r.IgnitionConfig.BootJobs {
		job, err := NewBootJob(&r.IgnitionConfig.BootJobs[j])
		if err != nil {
			return fmt.Errorf("error initializing boot job %s: %w", r.IgnitionConfig.BootJobs[j].Name, err)
		}

		r.bootJobs = append(r.bootJobs, job)
	}

	for _, job := range r.bootJobs {
		wg.Add(1)
		go func(job *BootJob, ctx context.Context) {
			defer wg.Done()

			if job.timeout != 0 {
				toCtx, cancel := context.WithTimeout(ctx, job.timeout)
				defer cancel()

				ctx = toCtx
			}

			if err := job.Run(ctx); err != nil {
				bootErrs <- err
			}
		}(job, r.ctx)
	}

	select {
	case <-waitGroupToChannel(&wg):
		return nil

	case <-r.ctx.Done():
		log.Info("context cancelled, waiting for boot jobs to shut down")
		done := waitGroupToChannel(&wg)
		timeout := time.After(r.bootShutdownTimeout())
		for {
			select {
			case <-done:
				return r.ctx.Err()

			case err := <-bootErrs:
				log.WithError(err).Warn("boot job failed during shutdown")

			case <-timeout:
				log.Warn("timed out waiting for boot jobs to shut down")
				return r.ctx.Err()
			}
		}

	case err := <-bootErrs:
		log.WithError(err).Error("boot job failed")
		return err
	}
}

func (r *Runner) Run() error {
	r.errChan = make(chan error)
	r.stopMu.Lock()
	r.waitGroup = &sync.WaitGroup{}
	r.stopMu.Unlock()
	r.runDone = make(chan struct{})
	defer close(r.runDone)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	r.exec()

	// with keepRunning, wgChan stays nil and never fires, so the runner only
	// exits via context cancellation or a job error
	var wgChan <-chan struct{}
	if !r.keepRunning {
		wgChan = waitGroupToChannel(r.waitGroup)
	}

	for {
		select {
		case <-r.ctx.Done():
			log.Info("context cancelled, waiting for jobs to shut down")
			// close the admission of new runs before waiting (idempotent;
			// the watcher started in exec may have done it already)
			r.stopJobsInOrder()
			return r.waitForJobsToShutDown(r.effectiveShutdownTimeout())

		// wait for them all to finish, or one to fail
		case <-wgChan:
			return nil

		// watch files
		case <-ticker.C:
			r.tick()

		// handle errors
		case err := <-r.errChan:
			if r.ctx.Err() != nil {
				// the shutdown has begun (select picks among ready cases at
				// random): keep the order, as waitForJobsToShutDown does
				log.WithError(err).Warn("job failed during shutdown")
				r.stopJobsInOrder()
				return r.waitForJobsToShutDown(r.effectiveShutdownTimeout())
			}

			log.WithError(err).Error("job failed")
			// the remaining jobs no longer follow the parent context; stop
			// them at once (the job others wait for may be the failed one)
			// and wait for that before giving up
			r.stopJobsNow()
			_ = r.waitForJobsToShutDown(r.effectiveStopNowTimeout())
			return err
		}
	}
}

// waitForJobsToShutDown lets the job goroutines finish their SIGTERM →
// SIGKILL escalation (see startOnce) before the runner returns and mittnite
// exits; errChan keeps being drained so no job goroutine blocks on a final
// send. The timeout is a safety net in case a job goroutine hangs anyway.
func (r *Runner) waitForJobsToShutDown(budget time.Duration) error {
	done := waitGroupToChannel(r.waitGroup)
	timeout := time.After(budget)

	for {
		select {
		case <-done:
			return r.ctx.Err()

		// a job failing during the ordered shutdown does not cut it short:
		// its exit already releases the jobs waiting for it (stopAfter), and
		// stopping the others at once would end their in-flight work
		case err := <-r.errChan:
			log.WithError(err).Warn("job failed during shutdown")

		case <-timeout:
			log.Warn("timed out waiting for jobs to shut down")
			return r.ctx.Err()
		}
	}
}

// bootShutdownTimeout is the safety net for boot jobs on shutdown: their
// longest stopTimeout plus 5 seconds.
func (r *Runner) bootShutdownTimeout() time.Duration {
	longest := ShutdownWaitingTimeSeconds * time.Second
	for _, job := range r.bootJobs {
		if d := job.effectiveStopTimeout(); d > longest {
			longest = d
		}
	}

	return longest + 5*time.Second
}

func (r *Runner) tick() {
	log.Debugf("active goroutines: %d", runtime.NumGoroutine())
	for _, job := range r.jobs {
		job.Watch()
	}

	if !r.keepRunning {
		return
	}

	var toRestart []Job
	for _, job := range r.jobs {
		commonJob, ok := job.(*CommonJob)
		if !ok {
			continue
		}
		phase := commonJob.GetPhase()
		switch {
		case phase.Is(JobPhaseReasonFailed):
			toRestart = append(toRestart, job)
		case phase.Is(JobPhaseReasonCompleted) && !commonJob.Config.OneTime:
			toRestart = append(toRestart, job)
		}
	}

	for _, job := range toRestart {
		r.removeJob(job)
		r.addJobIfNotExists(job)
		// refused while the old run has not exited yet; the phase stays,
		// so a later tick retries
		_ = r.startJob(job, JobPhaseReasonUnknown)
	}
}

func (r *Runner) Init() error {
	if err := validateStopOrder(r.IgnitionConfig.Jobs); err != nil {
		return err
	}

	// the budgets cover every definition: the runner uses the first one of a
	// name, the API may start another one
	defined := make([]Job, 0, len(r.IgnitionConfig.Jobs))
	for j := range r.IgnitionConfig.Jobs {
		var job Job
		var err error

		// init non-lazy jobs
		if r.IgnitionConfig.Jobs[j].Laziness == nil {
			job, err = NewCommonJob(&r.IgnitionConfig.Jobs[j])
		} else {
			job, err = NewLazyJob(&r.IgnitionConfig.Jobs[j])
		}
		if err != nil {
			return fmt.Errorf("error initializing job %s: %w", r.IgnitionConfig.Jobs[j].Name, err)
		}
		defined = append(defined, job)
		r.addJobIfNotExists(job)
	}

	r.shutdownTimeout = stopBudget(defined)
	r.stopNowTimeout = stopNowBudget(defined)

	return nil
}

// effectiveShutdownTimeout falls back to the budget of the current jobs when
// Init has not run (e.g. in tests that assemble the runner by hand).
func (r *Runner) effectiveShutdownTimeout() time.Duration {
	if r.shutdownTimeout > 0 {
		return r.shutdownTimeout
	}
	return stopBudget(r.jobs)
}

// effectiveStopNowTimeout is the stopJobsNow counterpart of
// effectiveShutdownTimeout.
func (r *Runner) effectiveStopNowTimeout() time.Duration {
	if r.stopNowTimeout > 0 {
		return r.stopNowTimeout
	}
	return stopNowBudget(r.jobs)
}

func (r *Runner) exec() {
	// stop the jobs in order once mittnite shuts down
	runDone := r.runDone
	go func() {
		select {
		case <-r.ctx.Done():
			r.stopJobsInOrder()
		case <-runDone:
		}
	}()

	for i := range r.jobs {
		_ = r.startJob(r.jobs[i], JobPhaseReasonUnknown)
	}
}

func (r *Runner) jobExistsAndIsControllable(job *CommonJob) bool {
	return job != nil && job.IsControllable()
}

func (r *Runner) addAndStartJob(job Job) {
	r.addJobIfNotExists(job)
	_ = r.startJob(job, job.GetPhase().Reason)
}

func (r *Runner) addJobIfNotExists(job Job) {
	for _, j := range r.jobs {
		if j.GetName() == job.GetName() {
			return
		}
	}
	r.jobs = append(r.jobs, job)
}

var (
	errRunnerNotRunning = errors.New("the runner is not running yet")
	errShuttingDown     = errors.New("mittnite is shutting down")
	errJobHasLiveRun    = errors.New("the job is still running")
)

// startJob starts a run of job. It refuses the start, without changing the
// job's phase, before Run, once the shutdown has begun, and while the job
// has a live run: runs of the same job share its state and must not overlap.
func (r *Runner) startJob(job Job, initialPhase JobPhaseReason) error {
	// admit the run and count it in the same critical section the shutdown
	// uses to start stopping, so no run is added once the final wait may run
	r.stopMu.Lock()
	var refused error
	switch {
	case r.waitGroup == nil:
		refused = errRunnerNotRunning
	case r.shuttingDown || r.ctx.Err() != nil:
		refused = errShuttingDown
	case len(r.jobStops[job.GetName()]) > 0:
		refused = errJobHasLiveRun
	}
	if refused != nil {
		r.stopMu.Unlock()
		log.WithField("job.name", job.GetName()).WithError(refused).Info("not starting job")
		return refused
	}

	job.SetPhase(initialPhase)
	phase := job.GetPhase()
	if phase.Is(JobPhaseReasonStopped) || phase.Is(JobPhaseReasonFailed) || phase.Is(JobPhaseReasonCrashLooping) {
		r.stopMu.Unlock()
		return nil
	}

	// the job gets its own context, so the shutdown can stop jobs in the
	// configured order (stopJobsInOrder) instead of all at once
	ctx, cancel := context.WithCancel(context.Background())
	stop := &jobStop{cancel: cancel, done: make(chan struct{})}
	if o, ok := job.(stopOrderer); ok {
		stop.after = o.stopAfterJobs()
		stop.delay = o.stopDelayDuration()
	}

	r.jobStops[job.GetName()] = append(r.jobStops[job.GetName()], stop)
	r.waitGroup.Add(1)
	r.stopMu.Unlock()

	// outside stopMu: watch globs and stats may block on slow mounts
	job.Init()

	go func() {
		defer r.waitGroup.Done()

		err := job.Run(ctx, r.errChan)

		// release jobs waiting for this one (stopAfter) before reporting an
		// error, which may block until the runner reads it
		cancel()
		r.unregisterJobStop(job.GetName(), stop)
		close(stop.done)

		if err != nil {
			r.errChan <- err
		}
	}()

	return nil
}

func (r *Runner) removeJob(job Job) {
	for i, j := range r.jobs {
		if j.GetName() == job.GetName() {
			r.jobs[i] = r.jobs[len(r.jobs)-1]
			r.jobs[len(r.jobs)-1] = nil
			r.jobs = r.jobs[:len(r.jobs)-1]
			return
		}
	}
}

func (r *Runner) findCommonJobByName(name string) *CommonJob {
	for i, job := range r.jobs {
		if job.GetName() == name {
			commonJob, ok := r.jobs[i].(*CommonJob)
			if !ok {
				return nil
			}
			return commonJob
		}
	}
	return nil
}

func (r *Runner) findCommonIgnitionJobByName(name string) (*CommonJob, error) {
	for i, ignJob := range r.IgnitionConfig.Jobs {
		if ignJob.Name == name && ignJob.Laziness == nil {
			return NewCommonJob(&r.IgnitionConfig.Jobs[i])
		}
	}
	return nil, fmt.Errorf("can't find ignition config for job %q", name)
}
