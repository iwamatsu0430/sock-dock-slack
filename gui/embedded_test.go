package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/iwamatsu0430/sock-dock-slack/internal/daemon"
	"github.com/iwamatsu0430/sock-dock-slack/internal/lockfile"
	"github.com/iwamatsu0430/sock-dock-slack/internal/paths"
)

func testDirs(t *testing.T) paths.Dirs {
	t.Helper()
	dir := t.TempDir()
	return paths.Dirs{ConfigFile: filepath.Join(dir, "config.yaml"), DataDir: dir, LogDir: filepath.Join(dir, "logs")}
}

func TestEmbeddedNeedsConfig(t *testing.T) {
	changes := 0
	e := newEmbedded(testDirs(t), "test")
	e.onChange = func() { changes++ }
	st := e.Start()
	if st.State != GatewaySetup || st.Missing != "config" {
		t.Fatalf("state = %+v", st)
	}
	if changes == 0 {
		t.Error("onChange not called")
	}
	e.Stop(0)
	if got := e.State().State; got != GatewaySetup {
		t.Fatalf("stopping a gateway that never ran should keep the setup state, got %s", got)
	}
}

func TestEmbeddedDefersToAnotherSockdock(t *testing.T) {
	d := testDirs(t)
	if err := os.MkdirAll(d.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := lockfile.Acquire(d.LockPath())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	if st := newEmbedded(d, "test").Start(); st.State != GatewayExternal {
		t.Fatalf("state = %+v", st)
	}
}

func TestEmbeddedKeepsRetryingAfterFailedStarts(t *testing.T) {
	e := newEmbedded(testDirs(t), "test")
	attempts := make(chan int, 10)
	n := 0 // only touched by startDaemon, which runs one at a time
	e.startDaemon = func(daemon.Options) (*daemon.Daemon, error) {
		n++
		attempts <- n
		if n < 4 {
			return nil, errors.New("no network")
		}
		return nil, daemon.ErrNoTokens // ends the retries without a real gateway
	}
	e.retryDelay = func(int) time.Duration { return time.Millisecond }
	if st := e.Start(); st.State != GatewayError {
		t.Fatalf("state = %+v", st)
	}
	for want := 1; want <= 4; want++ {
		select {
		case <-attempts:
		case <-time.After(5 * time.Second):
			t.Fatalf("attempt %d never came", want)
		}
	}
	select {
	case <-attempts:
		t.Fatal("retried although setup is needed")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestEmbeddedStopCancelsRetry(t *testing.T) {
	e := newEmbedded(testDirs(t), "test")
	attempts := make(chan struct{}, 10)
	e.startDaemon = func(daemon.Options) (*daemon.Daemon, error) {
		attempts <- struct{}{}
		return nil, errors.New("no network")
	}
	e.retryDelay = func(int) time.Duration { return 50 * time.Millisecond }
	e.Start()
	<-attempts
	e.Stop(0)
	select {
	case <-attempts:
		t.Fatal("retried after Stop")
	case <-time.After(200 * time.Millisecond):
	}
}

func TestEmbeddedStopDuringStart(t *testing.T) {
	e := newEmbedded(testDirs(t), "test")
	entered, release := make(chan struct{}, 10), make(chan struct{})
	e.startDaemon = func(daemon.Options) (*daemon.Daemon, error) {
		entered <- struct{}{}
		<-release
		return nil, errors.New("no network")
	}
	e.retryDelay = func(int) time.Duration { return time.Millisecond }
	done := make(chan struct{})
	go func() { e.Start(); close(done) }()
	<-entered
	e.Stop(0)
	close(release)
	<-done
	select {
	case <-entered:
		t.Fatal("retried after Stop")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestRestartBackoff(t *testing.T) {
	for fails, want := range []time.Duration{15 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute, 2 * time.Minute} {
		if got := restartBackoff(fails); got != want {
			t.Errorf("restartBackoff(%d) = %s, want %s", fails, got, want)
		}
	}
	if got := restartBackoff(1000); got != 2*time.Minute {
		t.Errorf("restartBackoff(1000) = %s", got)
	}
}
