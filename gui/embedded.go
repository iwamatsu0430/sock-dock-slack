package main

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/iwamatsu0430/sock-dock-slack/internal/daemon"
	"github.com/iwamatsu0430/sock-dock-slack/internal/paths"
)

// Gateway states shown in the UI.
const (
	GatewayRunning  = "running"  // running inside this app
	GatewayExternal = "external" // another sockdock (e.g. the CLI service) is running
	GatewaySetup    = "setup"    // config or tokens missing
	GatewayStopped  = "stopped"  // stopped by the user
	GatewayError    = "error"    // failed to start or stopped unexpectedly
)

// GatewayState is the embedded gateway's state.
type GatewayState struct {
	State string `json:"state"`
	Error string `json:"error,omitempty"`
	// Missing is "config" or "tokens" when State is "setup".
	Missing string `json:"missing,omitempty"`
}

// embedded runs the gateway inside the menu bar app and restarts it when it
// stops on its own.
type embedded struct {
	dirs     paths.Dirs
	version  string
	onChange func()

	// startDaemon and retryDelay are replaced in tests.
	startDaemon func(daemon.Options) (*daemon.Daemon, error)
	retryDelay  func(attempt int) time.Duration

	// startMu lets one start run at a time: a second one would find the first
	// one's lock and take it for another SockDock.
	startMu sync.Mutex

	mu      sync.Mutex
	d       *daemon.Daemon
	state   GatewayState
	stopped bool // the user asked it to stop; do not restart
	gen     int  // bumps on every start and stop, so stale watchers and retries do nothing
	fails   int  // failed starts in a row
	// stopping is closed when the last stopped daemon has fully shut down
	// (and released its lock); Start waits for it.
	stopping <-chan struct{}
}

// stopWait caps how long Start waits for the previous daemon to finish. Its
// own shutdown is capped at 30 seconds.
const stopWait = 45 * time.Second

const (
	restartDelay    = 15 * time.Second
	maxRestartDelay = 2 * time.Minute
)

// restartBackoff is how long to wait before the next start after this many
// failed starts in a row: 15 seconds, doubling up to 2 minutes.
func restartBackoff(fails int) time.Duration {
	d := restartDelay
	for i := 0; i < fails && d < maxRestartDelay; i++ {
		d *= 2
	}
	return min(d, maxRestartDelay)
}

func newEmbedded(dirs paths.Dirs, version string) *embedded {
	return &embedded{
		dirs: dirs, version: version, state: GatewayState{State: GatewayStopped},
		startDaemon: daemon.Start, retryDelay: restartBackoff,
	}
}

// State returns the current state.
func (e *embedded) State() GatewayState {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state
}

// Start starts the gateway unless it already runs here. If it cannot start
// (e.g. no network), it keeps trying in the background.
func (e *embedded) Start() GatewayState { return e.start(0) }

// start does the work of Start. A retry passes the gen it belongs to and does
// nothing if there was another start or a stop since; 0 always starts.
func (e *embedded) start(retryOf int) GatewayState {
	e.startMu.Lock()
	defer e.startMu.Unlock()

	e.mu.Lock()
	if e.d != nil || (retryOf != 0 && e.gen != retryOf) {
		st := e.state
		e.mu.Unlock()
		return st
	}
	if retryOf == 0 {
		e.fails = 0
	}
	e.stopped = false
	e.gen++
	gen := e.gen
	prev := e.stopping
	e.mu.Unlock()

	// A daemon this app just stopped may still hold the lock; starting before
	// it lets go would look like another SockDock running.
	if prev != nil {
		select {
		case <-prev:
		case <-time.After(stopWait):
		}
	}
	d, err := e.startDaemon(daemon.Options{Dirs: e.dirs, Version: e.version})

	e.mu.Lock()
	if e.gen != gen {
		// Stopped while starting: do not leave it running.
		st := e.state
		e.mu.Unlock()
		if err == nil {
			c, cancel := context.WithTimeout(context.Background(), stopWait)
			defer cancel()
			_ = d.Stop(c)
		}
		return st
	}
	switch {
	case err == nil:
		e.d = d
		e.fails = 0
		e.state = GatewayState{State: GatewayRunning}
		go e.watch(d, gen)
	case errors.Is(err, daemon.ErrLocked):
		e.state = GatewayState{State: GatewayExternal}
	case errors.Is(err, daemon.ErrNoConfig):
		e.state = GatewayState{State: GatewaySetup, Missing: "config", Error: err.Error()}
	case errors.Is(err, daemon.ErrNoTokens):
		e.state = GatewayState{State: GatewaySetup, Missing: "tokens", Error: err.Error()}
	default:
		e.state = GatewayState{State: GatewayError, Error: err.Error()}
		go e.retry(gen, e.retryDelay(e.fails))
		e.fails++
	}
	st := e.state
	e.mu.Unlock()
	e.changed()
	return st
}

// Stop stops the gateway and keeps it stopped.
func (e *embedded) Stop(timeout time.Duration) {
	e.mu.Lock()
	d := e.d
	e.d = nil
	e.stopped = true
	e.gen++
	if e.state.State == GatewayRunning {
		e.state = GatewayState{State: GatewayStopped}
	}
	if d != nil {
		e.stopping = d.Done()
	}
	e.mu.Unlock()
	if d != nil {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		_ = d.Stop(ctx)
	}
	e.changed()
}

// Restart stops (if running) and starts again, e.g. after tokens changed.
func (e *embedded) Restart() GatewayState {
	e.Stop(30 * time.Second)
	return e.Start()
}

// Reload re-reads the config of the embedded gateway.
func (e *embedded) Reload() error {
	e.mu.Lock()
	d := e.d
	e.mu.Unlock()
	if d == nil {
		return errors.New("the gateway is not running in this app")
	}
	return d.Reload()
}

// watch restarts the gateway if it stops on its own (e.g. Slack unreachable
// for too long).
func (e *embedded) watch(d *daemon.Daemon, gen int) {
	<-d.Done()
	e.mu.Lock()
	if e.gen != gen || e.stopped {
		e.mu.Unlock()
		return
	}
	e.d = nil
	msg := "the gateway stopped"
	if err := d.Err(); err != nil {
		msg = err.Error()
	}
	e.state = GatewayState{State: GatewayError, Error: msg + " — restarting shortly"}
	e.mu.Unlock()
	e.changed()

	e.retry(gen, e.retryDelay(0))
}

// retry starts the gateway again after a delay, unless something else started
// or stopped it in the meantime.
func (e *embedded) retry(gen int, delay time.Duration) {
	time.Sleep(delay)
	e.start(gen)
}

func (e *embedded) changed() {
	if e.onChange != nil {
		e.onChange()
	}
}
