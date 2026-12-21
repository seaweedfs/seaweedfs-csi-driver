//go:build linux

package mountmanager

import (
	"os"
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
