package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// ErrNeedsCredentials is returned by Apply when the saved setting's
// credentials could not be decrypted. Replication stays off until an
// administrator enters them again.
var ErrNeedsCredentials = errors.New("backups paused: the saved backup credentials can't be decrypted (was " + EnvSecretsKey + " changed?); enter them again on the backup settings page")

// Defaults for the Supervisor's timing fields.
const (
	// DefaultStopTimeout is how long Stop waits after SIGTERM before killing
	// Litestream. Litestream spends up to its shutdown-sync-timeout (30s by
	// default) pushing the last changes out, so this allows that and more.
	DefaultStopTimeout = 45 * time.Second

	DefaultMinBackoff  = time.Second
	DefaultMaxBackoff  = time.Minute
	DefaultStableAfter = time.Minute
)

// Supervisor runs `litestream replicate` as a child process of golftrack-pb,
// so the backup setting can change without restarting the container (#174).
//
// Apply swaps the running destination: it stops the current Litestream
// (letting it finish its final sync), renders the new config and starts a
// new one. If Litestream exits on its own it is started again, waiting
// longer after each quick failure. Shutdown stops it and removes the
// rendered files.
//
// At most one Litestream runs at a time, so two never replicate the same
// database.
type Supervisor struct {
	// Binary is the Litestream executable; DefaultBinary when empty.
	Binary string

	// DataDir is the PocketBase data directory. It must be absolute.
	DataDir string

	// StopTimeout, MinBackoff, MaxBackoff and StableAfter default to the
	// Default* constants when zero. A run that lasts StableAfter resets the
	// backoff to MinBackoff.
	StopTimeout time.Duration
	MinBackoff  time.Duration
	MaxBackoff  time.Duration
	StableAfter time.Duration

	Logger         *slog.Logger
	Stdout, Stderr io.Writer

	// applyMu serialises Apply and Shutdown.
	applyMu sync.Mutex
	run     *run // the current run loop; nil when stopped

	// statusMu guards status, which the run loop updates.
	statusMu sync.Mutex
	status   Status
}

// Status is the supervisor's view of replication, for the status panel
// (#175). It carries no secrets.
type Status struct {
	// Running is true while a Litestream process is up.
	Running bool `json:"running"`

	// Source and Destination describe the setting last applied.
	Source      Source `json:"source"`
	Destination string `json:"destination"`

	// NeedsCredentials is set when the saved setting's credentials could
	// not be decrypted, so nothing runs.
	NeedsCredentials bool `json:"needsCredentials"`

	// StartedAt is when the current (or last) Litestream process started.
	StartedAt time.Time `json:"startedAt,omitzero"`

	// LastError is the most recent failure: a setting that could not be
	// applied, or Litestream exiting unexpectedly. Cleared by Apply.
	LastError   string    `json:"lastError,omitempty"`
	LastErrorAt time.Time `json:"lastErrorAt,omitzero"`

	// Restarts counts unexpected exits since the setting was last applied.
	Restarts int `json:"restarts"`
}

// Status returns a snapshot of the supervisor's state.
func (s *Supervisor) Status() Status {
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	return s.status
}

func (s *Supervisor) updateStatus(f func(*Status)) {
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	f(&s.status)
}

func (s *Supervisor) fail(err error) error {
	s.updateStatus(func(st *Status) {
		st.LastError = err.Error()
		st.LastErrorAt = time.Now()
	})
	return err
}

// Apply makes eff the running backup setting. It returns once the old
// Litestream has stopped and the new one has been started (or, for "off",
// once nothing runs). An error means nothing is running; it is also kept in
// Status.
func (s *Supervisor) Apply(eff Effective) error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()

	s.stopLocked()

	s.updateStatus(func(st *Status) {
		*st = Status{
			Source:           eff.Source,
			Destination:      eff.Config.Summary(),
			NeedsCredentials: eff.NeedsCredentials,
		}
	})

	if eff.Config.Kind == KindNone || eff.Config.Kind == "" {
		s.logger().Info("Backups are off; Litestream is not running", "source", eff.Source)
		return nil
	}
	if eff.NeedsCredentials {
		return s.fail(ErrNeedsCredentials)
	}

	bin := s.Binary
	if bin == "" {
		bin = DefaultBinary
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		return s.fail(fmt.Errorf("litestream not found: %w", err))
	}

	runDir := RunDir(s.DataDir)
	rendered, err := Render(eff.Config, s.DataDir, runDir)
	if err != nil {
		return s.fail(err)
	}
	if err := writeRendered(runDir, rendered); err != nil {
		return s.fail(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	r := &run{
		path:   path,
		args:   append([]string{"replicate"}, configArgs(runDir)...),
		env:    childEnv(rendered.Env),
		cancel: cancel,
		done:   make(chan struct{}),
	}
	started := make(chan error, 1)
	go s.loop(ctx, r, started)
	s.run = r
	if err := <-started; err != nil {
		// The loop keeps retrying with backoff; report the first failure.
		return fmt.Errorf("start litestream: %w", err)
	}
	s.logger().Info("Litestream started", "destination", eff.Config.Summary(), "source", eff.Source)
	return nil
}

// Shutdown stops Litestream, letting it finish its final sync, and removes
// the rendered config and credential files. Call it when the app exits.
func (s *Supervisor) Shutdown() {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	s.stopLocked()
}

// stopLocked ends the run loop, if any, and removes the runtime directory.
// The caller holds applyMu.
func (s *Supervisor) stopLocked() {
	if s.run != nil {
		s.run.cancel()
		<-s.run.done
		s.run = nil
	}
	if err := removeRunDir(RunDir(s.DataDir)); err != nil {
		s.logger().Error("Could not remove Litestream's runtime files", "error", err)
	}
}

// run is one applied setting's Litestream, restarted as needed.
type run struct {
	path   string
	args   []string
	env    []string
	cancel context.CancelFunc
	done   chan struct{} // closed when the loop has stopped its process
}

// loop starts Litestream and starts it again whenever it exits, until ctx is
// cancelled. The first start's result is sent on started.
func (s *Supervisor) loop(ctx context.Context, r *run, started chan<- error) {
	defer close(r.done)

	backoff := s.minBackoff()
	first := true
	for {
		begun := time.Now()
		cmd := exec.Command(r.path, r.args...)
		cmd.Env = r.env
		cmd.Stdout, cmd.Stderr = s.Stdout, s.Stderr
		cmd.SysProcAttr = sysProcAttr()

		err := cmd.Start()
		if first {
			started <- err
			first = false
		}
		if err != nil {
			s.fail(fmt.Errorf("start litestream: %w", err))
			s.logger().Error("Could not start Litestream", "error", err, "retryIn", backoff)
		} else {
			s.updateStatus(func(st *Status) {
				st.Running = true
				st.StartedAt = begun
			})

			exited := make(chan error, 1)
			go func() { exited <- cmd.Wait() }()

			select {
			case <-ctx.Done():
				s.terminate(cmd, exited)
				s.updateStatus(func(st *Status) { st.Running = false })
				return
			case err := <-exited:
				s.updateStatus(func(st *Status) {
					st.Running = false
					st.Restarts++
				})
				if err == nil {
					err = errors.New("exited with status 0")
				}
				s.fail(fmt.Errorf("litestream stopped unexpectedly: %w", err))
				if time.Since(begun) >= s.stableAfter() {
					backoff = s.minBackoff()
				}
				s.logger().Error("Litestream stopped unexpectedly; restarting", "error", err, "retryIn", backoff)
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, s.maxBackoff())
	}
}

// terminate asks Litestream to stop (SIGTERM, on which it does a final sync)
// and kills it if it has not exited after StopTimeout.
func (s *Supervisor) terminate(cmd *exec.Cmd, exited <-chan error) {
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		// Already gone; reap it.
		<-exited
		return
	}
	select {
	case <-exited:
	case <-time.After(s.stopTimeout()):
		s.logger().Error("Litestream did not stop in time; killing it", "timeout", s.stopTimeout())
		_ = cmd.Process.Kill()
		<-exited
	}
}

func (s *Supervisor) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

func (s *Supervisor) stopTimeout() time.Duration { return orDefault(s.StopTimeout, DefaultStopTimeout) }
func (s *Supervisor) minBackoff() time.Duration  { return orDefault(s.MinBackoff, DefaultMinBackoff) }
func (s *Supervisor) maxBackoff() time.Duration  { return orDefault(s.MaxBackoff, DefaultMaxBackoff) }
func (s *Supervisor) stableAfter() time.Duration { return orDefault(s.StableAfter, DefaultStableAfter) }

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}
