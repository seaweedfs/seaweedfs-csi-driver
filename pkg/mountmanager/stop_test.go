//go:build linux

package mountmanager

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

// startFakeWeedProcess starts the fake weed of the given mode as a weed mount
// process, which a test stops itself, once the fake handles SIGTERM.
func startFakeWeedProcess(t *testing.T, mode string) *weedMountProcess {
	t.Helper()
	f := newTakeoverFixture(t, mode, true, nil)
	p, err := spawnWeedMount(f.m.weedBinary, "", f.req.MountArgs, f.target, f.req.VolumeID, f.req.LocalSocket, false)
	if err != nil {
		t.Fatal(err)
	}
	// Killed and collected before the fixture's own cleanup restores what
	// the process's exit handling uses.
	t.Cleanup(func() {
		p.cmd.Process.Kill()
		<-p.done
	})
	ready := f.req.LocalSocket + ".ready"
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(ready); err == nil {
			return p
		}
		if time.Now().After(deadline) {
			t.Fatalf("the fake weed did not get ready")
		}
	}
}

// A weed mount that is still flushing when an unmount stops it is waited for
// beyond the 5 s it used to get, and exits by itself.
func TestStopWaitsForWeedToFinishShutdown(t *testing.T) {
	p := startFakeWeedProcess(t, "slowterm")
	start := time.Now()
	if err := p.stop(weedStopTimeout); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 8*time.Second {
		t.Fatalf("stop returned after %v, before the weed finished its shutdown", elapsed)
	}
	if p.exitErr != nil {
		t.Fatalf("weed was cut off instead of exiting by itself: %v", p.exitErr)
	}
}

// A weed mount that ignores SIGTERM is killed once the wait has passed.
func TestStopKillsWeedThatIgnoresSIGTERM(t *testing.T) {
	p := startFakeWeedProcess(t, "ignoreterm")
	start := time.Now()
	if err := p.stop(time.Second); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < time.Second {
		t.Fatalf("stop returned after %v, before the wait", elapsed)
	}
	if p.exitErr == nil {
		t.Fatal("expected the weed to have been killed")
	}
}

// A service that stops lets its weed mounts finish their shutdown: they would be
// killed with it, and lose what they have not uploaded. They do not wait for
// each other, nor for a takeover, which holds the lock of its volume.
func TestStopAllLetsEveryWeedFinishShutdown(t *testing.T) {
	m := NewManager(Config{})
	m.volumeLocks.get("vol").Lock()
	cacheDir := t.TempDir()
	var processes []*weedMountProcess
	for range 2 {
		p := startFakeWeedProcess(t, "slowterm")
		processes = append(processes, p)
		m.mounts[p.target] = &mountEntry{volumeID: "vol", targetPath: p.target, cacheDir: cacheDir, process: p}
	}

	stopped := make(chan struct{})
	go func() {
		m.StopAll()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(14 * time.Second):
		t.Fatal("the mounts of a volume do not stop at the same time")
	}
	for _, p := range processes {
		select {
		case <-p.exited:
		default:
			t.Fatal("a weed mount still runs")
		}
		if p.exitErr != nil {
			t.Errorf("weed was cut off instead of exiting by itself: %v", p.exitErr)
		}
	}
	if _, err := os.Stat(cacheDir); err != nil {
		t.Errorf("the cache directory is gone: %v", err)
	}
}

// A weed that was started while the service stops does not serve a mount: it
// would be killed with the service.
func TestStoppingServiceTracksNoNewWeed(t *testing.T) {
	f := newTakeoverFixture(t, "bind", true, nil)
	f.m.StopAll()
	defer f.stopTracked(t)
	if _, err := f.m.Takeover(f.req); err == nil {
		t.Error("a takeover succeeded although the service is stopping")
	}
	if f.m.getMount(f.target) != nil {
		t.Error("the new weed is tracked")
	}
}

// A weed whose start is still under way when the service stops is waited for as
// well, and gets the time to finish its shutdown.
func TestStopAllWaitsForAWeedThatIsBeingStarted(t *testing.T) {
	p := startFakeWeedProcess(t, "slowterm")
	m := NewManager(Config{})
	starting, release := make(chan struct{}), make(chan struct{})
	origStart := startWeedMount
	startWeedMount = func(string, []string, string, string, string) (*weedMountProcess, error) {
		close(starting)
		<-release
		return p, nil
	}
	defer func() { startWeedMount = origStart }()

	mounted := make(chan error, 1)
	go func() {
		_, err := m.Mount(newMountRequest(t.TempDir(), "vol", "a"))
		mounted <- err
	}()
	<-starting
	stopped := make(chan struct{})
	go func() {
		m.StopAll()
		close(stopped)
	}()
	for stopping := false; !stopping; time.Sleep(time.Millisecond) {
		m.mu.Lock()
		stopping = m.stopping
		m.mu.Unlock()
	}
	close(release)

	<-stopped
	select {
	case <-p.exited:
		if p.exitErr != nil {
			t.Errorf("weed was cut off instead of exiting by itself: %v", p.exitErr)
		}
	default:
		t.Error("the service stopped while the weed mount still runs")
	}
	if err := <-mounted; err == nil {
		t.Error("a mount succeeded although the service is stopping")
	}
}

// A successor whose cleanup hangs does not keep the weed that still serves the
// mount from being stopped.
func TestStopAllStopsTheWeedOfASuccessorThatHangs(t *testing.T) {
	p := startFakeWeedProcess(t, "slowterm")
	origTimeout := weedStopTimeout
	weedStopTimeout = time.Second
	defer func() { weedStopTimeout = origTimeout }()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	successor := &weedMountProcess{cmd: cmd, target: p.target, exited: make(chan struct{}), done: make(chan struct{})}
	close(successor.exited)

	m := NewManager(Config{})
	m.mounts[p.target] = &mountEntry{volumeID: "vol", targetPath: p.target, process: p, successor: successor}
	m.StopAll()
	select {
	case <-p.exited:
	default:
		t.Error("the weed mount still runs")
	}
}
