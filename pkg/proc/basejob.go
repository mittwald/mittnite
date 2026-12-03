package proc

import (
	"bufio"
	"bytes"
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"sync"
	"syscall"
	"time"

	log "github.com/sirupsen/logrus"
)

var (
	_ Job = &CommonJob{}

	ProcessWillBeRestartedError      = errors.New("process will be restarted")
	ProcessWillBeStoppedError        = errors.New("process will be stopped")
	ProcessStoppedIntentionallyError = errors.New("process stopped intentionally")
)

func (job *baseJob) SignalAll(sig syscall.Signal) {
	l := log.WithField("job.name", job.Config.Name).WithField("signal", sig)

	if job.cmd == nil || job.cmd.Process == nil {
		l.Warn("failed to send signal to process group: job is not running")
		return
	}

	l.Info("sending signal to process group")
	if err := syscall.Kill(-job.cmd.Process.Pid, sig); err != nil {
		l.WithError(err).Warn("failed to send signal to process group")
	}
}

func (job *baseJob) Signal(sig os.Signal) {
	l := log.WithField("job.name", job.Config.Name).WithField("signal", sig)

	if job.cmd == nil || job.cmd.Process == nil {
		l.Warn("failed to send signal to process: job is not running")
		return
	}

	l.Info("sending signal to process")
	if err := job.cmd.Process.Signal(sig); err != nil {
		l.WithError(err).Warn("failed to send signal to process")
	}
}

func (job *baseJob) Reset() {
	job.phaseMu.Lock()
	defer job.phaseMu.Unlock()
	job.phase = JobPhase{}
}

func (job *baseJob) MarkForRestart() {
	job.restart.Store(true)
}

func (job *baseJob) IsControllable() bool {
	return job.Config.Controllable
}

// GetPhase returns a snapshot of the job's current phase.
func (job *baseJob) GetPhase() JobPhase {
	job.phaseMu.Lock()
	defer job.phaseMu.Unlock()
	return job.phase
}

func (job *baseJob) SetPhase(reason JobPhaseReason) {
	job.phaseMu.Lock()
	defer job.phaseMu.Unlock()
	if job.phase.Reason == reason {
		return
	}
	job.phase = JobPhase{Reason: reason, LastChange: time.Now()}
}

func (job *baseJob) GetName() string {
	return job.Config.Name
}

func (job *baseJob) StreamStdOut(ctx context.Context, outChan chan []byte, errChan chan error, follow bool, tailLen int) {
	if len(job.Config.Stdout) == 0 {
		return
	}
	job.readStdFile(ctx, &job.stdOutWg, job.Config.Stdout, outChan, errChan, follow, tailLen)
}

func (job *baseJob) StreamStdErr(ctx context.Context, outChan chan []byte, errChan chan error, follow bool, tailLen int) {
	if len(job.Config.Stderr) == 0 {
		return
	}
	job.readStdFile(ctx, &job.stdErrWg, job.Config.Stderr, outChan, errChan, follow, tailLen)
}

func (job *baseJob) StreamStdOutAndStdErr(ctx context.Context, outChan chan []byte, stdOutErrChan, stdErrErrChan chan error, follow bool, tailLen int) {
	job.StreamStdOut(ctx, outChan, stdOutErrChan, follow, tailLen)
	if job.Config.Stdout != job.Config.Stderr {
		job.StreamStdErr(ctx, outChan, stdErrErrChan, follow, tailLen)
	}
}

func (job *baseJob) startOnce(ctx context.Context, process chan<- *os.Process) error {
	l := log.WithField("job.name", job.Config.Name)
	job.stopExpected.Store(false)
	defer job.closeStdFiles()

	if err := job.CreateAndOpenStdFile(job.Config); err != nil {
		return err
	}

	cmd := exec.Command(job.Config.Command, job.Config.Args...)
	cmd.Env = os.Environ()
	cmd.Dir = job.Config.WorkingDirectory

	// pipe command's stdout and stderr through the line forwarder if the
	// output is decorated with timestamps and/or the job name; otherwise just
	// redirect stdout and err to job.stdout and job.stderr
	//
	// the pipes are created manually instead of via cmd.StdoutPipe, because
	// cmd.Wait closes those as soon as the main process exits, racing the
	// readers' final reads ("read |0: file already closed") and cutting off
	// output of forked child processes that outlive the main process. The
	// reader goroutines own the read ends and close them on EOF, which arrives
	// once all child-side writers are gone.
	var pipeWriteEnds []*os.File
	if job.Config.TimestampsEnabled() || job.Config.NamePrefixEnabled() {
		stdoutReader, stdoutWriter, err := os.Pipe()
		if err != nil {
			return fmt.Errorf("failed to create stdout pipe for process: %s", err.Error())
		}

		stderrReader, stderrWriter, err := os.Pipe()
		if err != nil {
			stdoutReader.Close()
			stdoutWriter.Close()
			return fmt.Errorf("failed to create stderr pipe for process: %s", err.Error())
		}

		cmd.Stdout = stdoutWriter
		cmd.Stderr = stderrWriter
		pipeWriteEnds = []*os.File{stdoutWriter, stderrWriter}

		var layout string
		if job.Config.TimestampsEnabled() {
			layout = job.resolveTimestampLayout(l)
		}

		var namePrefix []byte
		if job.Config.NamePrefixEnabled() {
			namePrefix = []byte("[" + job.Config.Name + "] ")
		}

		var forwardersDone sync.WaitGroup
		forwardersDone.Add(2)
		// capture the targets outside the closures: when the flush wait below
		// times out, these goroutines outlive startOnce, and a restart's
		// CreateAndOpenStdFile reassigns job.stdout/job.stderr unsynchronized
		stdout, stderr := job.stdout, job.stderr
		go func() {
			defer forwardersDone.Done()
			job.forwardOutput(stdoutReader, stdout, layout, namePrefix)
		}()
		go func() {
			defer forwardersDone.Done()
			job.forwardOutput(stderrReader, stderr, layout, namePrefix)
		}()

		// let the forwarders drain the job's remaining output before startOnce
		// returns: the deferred closeStdFiles closes file-backed log targets,
		// and after a failed boot job or on shutdown mittnite itself may exit
		// right afterwards — either would cut off the job's final lines. The
		// readers see EOF as soon as the last write end is gone, so the full
		// second is only spent when children outlive the job — what they
		// write within the window is still forwarded; into closed file
		// targets, later output is discarded.
		defer func() {
			done := make(chan struct{})
			go func() {
				forwardersDone.Wait()
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(time.Second):
			}
		}()
	} else {
		cmd.Stdout = job.stdout
		cmd.Stderr = job.stderr
	}

	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}

	if job.Config.Env != nil {
		cmd.Env = append(cmd.Env, job.Config.Env...)
	}

	l.Info("starting job")

	startErr := cmd.Start()

	// a started child holds duplicates of the pipe write ends; close ours so
	// the readers see EOF once all child-side writers are gone (immediately,
	// if the start failed)
	for _, w := range pipeWriteEnds {
		w.Close()
	}

	if startErr != nil {
		return fmt.Errorf("failed to start job %s: %s", job.Config.Name, startErr.Error())
	}

	// Only set job.cmd if cmd.Start() was successful
	job.cmd = cmd
	registerManagedPid(cmd.Process.Pid, job.Config.Name)

	if process != nil {
		process <- job.cmd.Process
	}

	// buffered so the wait goroutine can always deliver its result and exit,
	// even when startOnce returns through the force-kill path without reading
	errChan := make(chan error, 1)

	go func() {
		err := job.cmd.Wait()
		unregisterManagedPid(cmd.Process.Pid)
		errChan <- err
	}()

	select {
	// job errChan or failed
	case err := <-errChan:
		if err := syscall.Kill(-job.cmd.Process.Pid, syscall.SIGTERM); err != nil {
			if e, ok := err.(syscall.Errno); ok && e == 3 {
				// this is fine; error 3 means that the process group does not exist anymore
			} else {
				l.WithError(err).Error("failed to send SIGTERM to job's process group")
			}
		}

		if job.restart.Load() {
			l.Info("job stopped for restart")
			job.restart.Store(false)
			return ProcessWillBeRestartedError
		}

		if job.stop.Load() {
			l.Info("job stopped")
			return ProcessWillBeStoppedError
		}

		if err != nil {
			if job.stopExpected.Load() && terminatedBySignal(err, syscall.SIGTERM) {
				job.stopExpected.Store(false)
				l.Info("process stopped as requested")
				return ProcessStoppedIntentionallyError
			}
			l.WithError(err).Error("job exited with error")
		}
		return err
	case <-ctx.Done():
		// ctx canceled, try to terminate job
		_ = syscall.Kill(-job.cmd.Process.Pid, syscall.SIGTERM)
		stopTimeout := job.effectiveStopTimeout()
		l.WithField("job.stopTimeout", stopTimeout.String()).Info("sent SIGTERM to job's process group")

		select {
		case <-time.After(stopTimeout):
			// process seems to hang, kill process
			_ = syscall.Kill(-job.cmd.Process.Pid, syscall.SIGKILL)
			l.Error("forcefully killed job")

			// return only once the process has exited, so jobs waiting for
			// this one (stopAfter) are not stopped while it still runs; the
			// runner's shutdown budget bounds a process that never exits.
			// Boot jobs are not part of the stop order and their timeout must
			// bound the boot, so they wait at most maxWaitAfterKill.
			if job.maxWaitAfterKill == 0 {
				<-errChan
				return nil
			}
			select {
			case <-errChan:
			case <-time.After(job.maxWaitAfterKill):
				l.Error("process did not exit after SIGKILL")
			}
			return nil

		case err := <-errChan:
			// all good
			return err
		}
	}
}

func (job *baseJob) closeStdFiles() {
	// when opening a configured log file failed, job.stdout/job.stderr still
	// point at the process-wide streams — never close those
	hasStdout := len(job.Config.Stdout) > 0 && job.stdout != os.Stdout
	hasStderr := len(job.Config.Stderr) > 0 && job.Config.Stderr != job.Config.Stdout && job.stderr != os.Stderr
	if hasStdout {
		job.stdout.Close()
	}

	if hasStderr {
		job.stderr.Close()
	}
}

// resolveTimestampLayout determines the timestamp layout for the job's log
// output and logs the choice at debug level once per process start; only an
// unknown configured format warns. timestamp.layout always carries the
// effective Go time layout; timestamp.format the configured key.
func (job *baseJob) resolveTimestampLayout(l *log.Entry) string {
	if job.Config.CustomTimestampFormat != "" {
		l.WithField("timestamp.layout", job.Config.CustomTimestampFormat).
			Debug("logging with custom timestamp layout")
		return job.Config.CustomTimestampFormat
	}

	format := job.Config.TimestampFormat
	if format == "" {
		// documented default, must not hit the unknown-format warning below
		format = "RFC3339"
	}

	layout, exists := TimeLayouts[format]
	if !exists {
		l.WithField("timestamp.format", format).
			WithField("timestamp.layout", time.RFC3339).
			Warn("unknown timestamp format, defaulting to RFC3339")
		return time.RFC3339
	}

	l.WithField("timestamp.format", format).
		WithField("timestamp.layout", layout).
		Debug("logging with timestamp layout")
	return layout
}

// forwardOutput copies process output from r to w line by line, prefixing
// each line with a timestamp in the given layout (if non-empty) followed by
// the given job-name prefix (if non-empty). Lines longer than the read buffer
// are forwarded in chunks — the prefixes are only written at the start of a
// line and the newline only at its end — so overlong lines are split across
// writes instead of aborting the forwarding (bufio.Scanner's token limit
// would abort it, and closing the read end would then kill the child with
// SIGPIPE on its next write). The chunks are separate writes, so on a target
// shared with other forwarders, their output can interleave between the
// chunks of an overlong line.
func (job *baseJob) forwardOutput(r io.ReadCloser, w io.Writer, timestampLayout string, namePrefix []byte) {
	defer r.Close()

	l := log.WithField("job.name", job.Config.Name)

	reader := bufio.NewReaderSize(r, 64*1024)

	var timeBuffer []byte
	var lineBuffer bytes.Buffer
	continuation := false
	writeFailed := false

	for {
		line, isPrefix, err := reader.ReadLine()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				l.WithError(err).Error("error reading from process")
			}
			return
		}

		lineBuffer.Reset()
		if !continuation {
			if timestampLayout != "" {
				// reuse the time buffer to avoid per-line allocations
				timeBuffer = time.Now().AppendFormat(timeBuffer[:0], timestampLayout)
				lineBuffer.WriteByte('[')
				lineBuffer.Write(timeBuffer)
				lineBuffer.WriteString("] ")
			}
			lineBuffer.Write(namePrefix)
		}
		lineBuffer.Write(line)
		if !isPrefix {
			lineBuffer.WriteByte('\n')
		}
		continuation = isPrefix

		if _, err := w.Write(lineBuffer.Bytes()); err != nil {
			if errors.Is(err, os.ErrClosed) {
				// the file-backed log target is closed once the job stops;
				// keep draining the pipe so children that outlived the job
				// are not killed by SIGPIPE, but discard their output
				l.Debug("log target closed, discarding further output")
				w = io.Discard
				continue
			}
			// a persistently broken target would otherwise be logged at
			// the child's write rate; log once per failure streak and keep
			// trying, so a recovered target resumes forwarding
			if !writeFailed {
				writeFailed = true
				l.WithError(err).Error("error writing log line for process, suppressing repeated errors until a write succeeds")
			}
			continue
		}
		writeFailed = false
	}
}

// runCommandWithJobDecoration runs the already-configured cmd, forwarding its
// output to the given targets with the job's timestamp/name decoration, so
// auxiliary commands (watch pre/post commands) are attributable like the
// job's own output. Without decoration — or when pipe creation fails — the
// targets are attached directly. The forwarders get the same bounded drain
// as startOnce; a child outliving the command keeps a forwarder running past
// the return, which is safe because the targets are the process-wide streams
// and never closed.
func (job *baseJob) runCommandWithJobDecoration(cmd *exec.Cmd, stdout, stderr *os.File) error {
	runDirect := func() error {
		cmd.Stdout = stdout
		cmd.Stderr = stderr
		return cmd.Run()
	}

	if !job.Config.TimestampsEnabled() && !job.Config.NamePrefixEnabled() {
		return runDirect()
	}

	l := log.WithField("job.name", job.Config.Name)

	stdoutReader, stdoutWriter, err := os.Pipe()
	if err != nil {
		return runDirect()
	}
	stderrReader, stderrWriter, err := os.Pipe()
	if err != nil {
		stdoutReader.Close()
		stdoutWriter.Close()
		return runDirect()
	}

	cmd.Stdout = stdoutWriter
	cmd.Stderr = stderrWriter

	var layout string
	if job.Config.TimestampsEnabled() {
		layout = job.resolveTimestampLayout(l)
	}

	var namePrefix []byte
	if job.Config.NamePrefixEnabled() {
		namePrefix = []byte("[" + job.Config.Name + "] ")
	}

	var forwardersDone sync.WaitGroup
	forwardersDone.Add(2)
	go func() {
		defer forwardersDone.Done()
		job.forwardOutput(stdoutReader, stdout, layout, namePrefix)
	}()
	go func() {
		defer forwardersDone.Done()
		job.forwardOutput(stderrReader, stderr, layout, namePrefix)
	}()

	runErr := cmd.Start()

	// the started child holds duplicates of the pipe write ends; close ours
	// so the forwarders see EOF once all child-side writers are gone
	// (immediately, if the start failed)
	stdoutWriter.Close()
	stderrWriter.Close()

	if runErr == nil {
		runErr = cmd.Wait()
	}

	// bounded drain, like startOnce: EOF arrives right after cmd.Wait in the
	// normal case, the cap only bites when the command forked children that
	// keep the pipe write ends open
	done := make(chan struct{})
	go func() {
		forwardersDone.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
	}

	return runErr
}

func (job *baseJob) readStdFile(ctx context.Context, wg *sync.WaitGroup, filePath string, outChan chan []byte, errChan chan error, follow bool, tailLen int) {
	stdFile, err := os.OpenFile(filePath, os.O_RDONLY, 0o666)
	if err != nil {
		errChan <- err
		return
	}

	defer stdFile.Close()

	seekTail(ctx, wg, tailLen, stdFile, outChan)

	read := func() {
		scanner := bufio.NewScanner(stdFile)

		for scanner.Scan() {
			select {
			case <-ctx.Done():
				return
			case outChan <- scanner.Bytes():
			default:
				if follow {
					continue
				}
				return
			}
		}

		if err := scanner.Err(); err != nil {
			select {
			case <-ctx.Done():
				return
			case errChan <- err:
			default:
				return
			}
		}
	}
	for {
		select {
		default:
			read()
			if !follow {
				errChan <- io.EOF
				return
			}

			continue
		case <-ctx.Done():
			return
		}
	}
}

func seekTail(ctx context.Context, wg *sync.WaitGroup, lines int, stdFile *os.File, outChan chan []byte) {
	wg.Add(1)
	defer wg.Done()

	if lines < 0 {
		return
	}

	if lines == 0 {
		_, _ = stdFile.Seek(0, io.SeekEnd)
		return
	}

	scanner := bufio.NewScanner(stdFile)
	tailBuffer := list.New()
	for scanner.Scan() {
		line := scanner.Bytes()
		if tailBuffer.Len() >= lines {
			tailBuffer.Remove(tailBuffer.Front())
		}
		tailBuffer.PushBack(line)
	}
	for tailBuffer.Len() > 0 {
		select {
		case <-ctx.Done():
			return
		default:
			item := tailBuffer.Front()
			line, ok := item.Value.([]byte)
			if ok {
				outChan <- line
			}
			tailBuffer.Remove(item)
		}
	}
}

func prepareStdFile(filePath string) (*os.File, error) {
	if err := os.MkdirAll(path.Dir(filePath), 0o755); err != nil {
		return nil, err
	}
	return os.OpenFile(filePath, os.O_RDWR|os.O_CREATE|os.O_APPEND|os.O_SYNC, 0o666)
}
