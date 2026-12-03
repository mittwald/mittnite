package proc

import (
	"fmt"
	"time"

	"github.com/mittwald/mittnite/internal/config"
	log "github.com/sirupsen/logrus"
)

// stopOrderer is implemented by jobs that take part in the ordered shutdown
// (common and lazy jobs).
type stopOrderer interface {
	GetName() string
	stopAfterJobs() []string
	stopDelayDuration() time.Duration
	effectiveStopTimeout() time.Duration
}

func (job *CommonJob) stopAfterJobs() []string {
	return job.Config.StopAfter
}

func (job *CommonJob) stopDelayDuration() time.Duration {
	return job.stopDelay
}

// validateStopOrder rejects stopAfter references to unknown jobs, cycles,
// which would block the shutdown until the safety timeout, and lazy jobs in
// the stop order. Duplicate job names are merged: the runner uses the first
// definition, the API may start another one, so the union must be acyclic.
//
// Lazy jobs are kept out of the stop order: whether a lazy job has a process
// at shutdown depends on its traffic, so an order relative to it would only
// sometimes take effect.
func validateStopOrder(jobs []config.JobConfig) error {
	after := make(map[string][]string, len(jobs))
	lazy := make(map[string]bool, len(jobs))
	for _, j := range jobs {
		after[j.Name] = append(after[j.Name], j.StopAfter...)
		if j.Laziness != nil {
			lazy[j.Name] = true
			if len(j.StopAfter) > 0 || j.StopDelay != "" {
				return fmt.Errorf("job %s: stopAfter and stopDelay are not supported for lazy jobs", j.Name)
			}
		}
	}

	for _, j := range jobs {
		for _, dep := range j.StopAfter {
			if dep == j.Name {
				return fmt.Errorf("job %s: stopAfter must not name the job itself", j.Name)
			}
			if _, ok := after[dep]; !ok {
				return fmt.Errorf("job %s: stopAfter names unknown job %q", j.Name, dep)
			}
			if lazy[dep] {
				return fmt.Errorf("job %s: stopAfter must not name the lazy job %q", j.Name, dep)
			}
		}
	}

	const (
		unvisited = iota
		visiting
		visited
	)
	state := make(map[string]int, len(after))

	var visit func(name string, path []string) error
	visit = func(name string, path []string) error {
		switch state[name] {
		case visiting:
			return fmt.Errorf("stopAfter cycle: %v", append(path, name))
		case visited:
			return nil
		}

		state[name] = visiting
		for _, dep := range after[name] {
			if err := visit(dep, append(path, name)); err != nil {
				return err
			}
		}
		state[name] = visited

		return nil
	}

	for _, j := range jobs {
		if err := visit(j.Name, nil); err != nil {
			return err
		}
	}

	return nil
}

// unregisterJobStop removes a finished job run from the shutdown registry.
func (r *Runner) unregisterJobStop(name string, stop *jobStop) {
	r.stopMu.Lock()
	defer r.stopMu.Unlock()

	runs := r.jobStops[name]
	for i, s := range runs {
		if s == stop {
			r.jobStops[name] = append(runs[:i:i], runs[i+1:]...)
			break
		}
	}
	if len(r.jobStops[name]) == 0 {
		delete(r.jobStops, name)
	}
}

// stopJobsInOrder cancels every running job run: runs of jobs without
// stopAfter at once, the others once all runs of the jobs they wait for have
// exited, each after its stopDelay. No runs are started afterwards
// (Runner.startJob).
func (r *Runner) stopJobsInOrder() {
	r.stopMu.Lock()
	if r.shuttingDown {
		r.stopMu.Unlock()
		return
	}
	r.shuttingDown = true
	stops := make(map[string][]*jobStop, len(r.jobStops))
	for name, runs := range r.jobStops {
		stops[name] = append([]*jobStop(nil), runs...)
	}
	r.stopMu.Unlock()

	// the helpers end with Run (runDone), e.g. when the safety timeout has
	// cut the shutdown short; runDone is nil, and never ready, outside Run
	runDone := r.runDone
	for name, runs := range stops {
		for _, s := range runs {
			go func(name string, s *jobStop) {
				l := log.WithField("job.name", name)

				for _, dep := range s.after {
					if len(stops[dep]) == 0 {
						continue
					}

					l.WithField("job.stopAfter", dep).Info("waiting for job to stop first")
					for _, ds := range stops[dep] {
						select {
						case <-ds.done:
						case <-runDone:
							return
						}
					}
				}

				if s.delay > 0 {
					l.WithField("job.stopDelay", s.delay.String()).Info("delaying stop")
					select {
					case <-time.After(s.delay):
					case <-runDone:
						return
					}
				}

				s.cancel()
			}(name, s)
		}
	}
}

// stopJobsNow cancels every running job run at once, ignoring stopAfter and
// stopDelay; used when a job has failed fatally.
func (r *Runner) stopJobsNow() {
	r.stopMu.Lock()
	defer r.stopMu.Unlock()

	r.shuttingDown = true
	for _, runs := range r.jobStops {
		for _, s := range runs {
			s.cancel()
		}
	}
}

// stopNowBudget is the safety net for stopJobsNow: the longest single
// stopTimeout plus one second for draining output, plus 5 seconds.
func stopNowBudget(jobs []Job) time.Duration {
	longest := ShutdownWaitingTimeSeconds * time.Second
	for _, job := range jobs {
		if o, ok := job.(stopOrderer); ok && o.effectiveStopTimeout() > longest {
			longest = o.effectiveStopTimeout()
		}
	}

	return longest + time.Second + 5*time.Second
}

// stopBudget is the safety net for waitForJobsToShutDown: the longest chain
// of stopAfter waits, stopDelays and stopTimeouts plus one second per link
// for draining the job's output, plus 5 seconds. Computed once in Init from
// the validated job graph.
func stopBudget(jobs []Job) time.Duration {
	// several definitions of a name are merged: the longest one counts
	byName := make(map[string][]stopOrderer, len(jobs))
	for _, job := range jobs {
		if o, ok := job.(stopOrderer); ok {
			byName[job.GetName()] = append(byName[job.GetName()], o)
		}
	}

	finish := make(map[string]time.Duration, len(byName))
	var finishedAfter func(name string) time.Duration
	finishedAfter = func(name string) time.Duration {
		if d, ok := finish[name]; ok {
			return d
		}

		var longest time.Duration
		for _, o := range byName[name] {
			var start time.Duration
			for _, dep := range o.stopAfterJobs() {
				if d := finishedAfter(dep); d > start {
					start = d
				}
			}

			if d := start + o.stopDelayDuration() + o.effectiveStopTimeout() + time.Second; d > longest {
				longest = d
			}
		}
		finish[name] = longest

		return longest
	}

	longest := ShutdownWaitingTimeSeconds * time.Second
	for name := range byName {
		if d := finishedAfter(name); d > longest {
			longest = d
		}
	}

	return longest + 5*time.Second
}
