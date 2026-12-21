//go:build linux

package mountmanager

import (
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"k8s.io/mount-utils"
)

// fakeWeedModeEnv switches the test binary into a stand-in for weed mount:
// sh cannot bind a unix socket, so the tests run themselves. The stand-in
// reads -localSocket from its arguments, as weed does, and acts as follows:
//   - bind: serves the handover socket until it is told to stop;
//   - bindlate: the same after 700 ms;
//   - hang: does nothing until it is told to stop;
//   - refuse: logs a reason and exits with status 1;
//   - exit0: exits with status 0;
//   - exitlate: exits with status 1 after 500 ms;
//   - handover, handoverlate (after 2 s): take the handover socket over
//     from whoever listens on it, as a weed mount that takes a mount over
//     does, serve it, and exit with status 0 once another process has taken
//     it over from them;
//   - handoverslow: the same, but it exits 500 ms after another process has
//     taken the socket over;
//   - handoverstay: the same, but it does not exit when another process has
//     taken the socket over, only when it is told to stop;
//   - nohandover: a weed without the handover; it exits with status 0;
//   - slowhelp: a weed whose help takes 2 s; it exits with status 0;
//   - hanghelp: a weed whose help hangs for 2 s after it named the handover
//     socket; it exits with status 0;
//   - killhelp: a weed whose help is killed by SIGKILL before it prints;
//   - slowterm: on SIGTERM it takes 8 s to exit with status 0, as a weed
//     mount does that still flushes its uploads;
//   - ignoreterm: it ignores SIGTERM and runs until it is killed.
//
// slowterm and ignoreterm create <localSocket>.ready once their handling of
// SIGTERM is in place.
//
// Run as `mount -h`, it prints the help of weed mount, which names the
// handover socket in every mode but nohandover.
const fakeWeedModeEnv = "FAKE_WEED_MODE"

func TestMain(m *testing.M) {
	if mode := os.Getenv(fakeWeedModeEnv); mode != "" {
		runFakeWeed(mode)
		os.Exit(0)
	}
	code := m.Run()
	removeWeedCopies()
	os.Exit(code)
}

func runFakeWeed(mode string) {
	if len(os.Args) == 3 && os.Args[1] == "mount" && os.Args[2] == "-h" {
		if mode == "killhelp" {
			syscall.Kill(os.Getpid(), syscall.SIGKILL)
		}
		if mode == "slowhelp" {
			time.Sleep(2 * time.Second)
		}
		fmt.Fprintln(os.Stderr, "Usage of mount:")
		if mode != "nohandover" {
			fmt.Fprintln(os.Stderr, "  -localSocket string\n    \tOn Linux the mount also listens next to it, on <localSocket without .sock>.handover.sock")
		}
		if mode == "hanghelp" {
			time.Sleep(2 * time.Second)
		}
		os.Exit(2)
	}
	var localSocket string
	for _, arg := range os.Args[1:] {
		if v, ok := strings.CutPrefix(arg, "-localSocket="); ok {
			localSocket = v
		}
	}
	switch mode {
	case "bind", "bindlate":
		if mode == "bindlate" {
			time.Sleep(700 * time.Millisecond)
		}
		l, err := net.Listen("unix", HandoverSocketPath(localSocket))
		if err != nil {
			fmt.Fprintln(os.Stderr, "listen:", err)
			os.Exit(2)
		}
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				c.Close()
			}
		}()
		waitForSignal()
	case "handover", "handoverlate", "handoverslow", "handoverstay":
		if mode == "handoverlate" {
			time.Sleep(2 * time.Second)
		}
		path := HandoverSocketPath(localSocket)
		os.Remove(path)
		l, err := net.Listen("unix", path)
		if err != nil {
			fmt.Fprintln(os.Stderr, "listen:", err)
			os.Exit(2)
		}
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				c.Close()
			}
		}()
		own, _ := os.Stat(path)
		if mode != "handoverstay" {
			go func() {
				for {
					time.Sleep(20 * time.Millisecond)
					if cur, err := os.Stat(path); err != nil || !os.SameFile(own, cur) {
						if mode == "handoverslow" {
							time.Sleep(500 * time.Millisecond)
						}
						os.Exit(0)
					}
				}
			}()
		}
		waitForSignal()
	case "slowterm":
		c := make(chan os.Signal, 1)
		signal.Notify(c, syscall.SIGTERM)
		markFakeWeedReady(localSocket)
		<-c
		time.Sleep(8 * time.Second)
		os.Exit(0)
	case "ignoreterm":
		signal.Ignore(syscall.SIGTERM)
		markFakeWeedReady(localSocket)
		for {
			time.Sleep(time.Second)
		}
	case "exitlate":
		time.Sleep(500 * time.Millisecond)
		os.Exit(1)
	case "hang":
		waitForSignal()
	case "refuse":
		fmt.Fprintln(os.Stderr, "F1204 mount.go:1] takeover refused: the running mount has other options")
		os.Exit(1)
	case "exit0":
	}
}

// markFakeWeedReady tells a test that the fake weed handles SIGTERM as its
// mode says.
func markFakeWeedReady(localSocket string) {
	if err := os.WriteFile(localSocket+".ready", nil, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "ready marker:", err)
		os.Exit(2)
	}
}

func waitForSignal() {
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGTERM)
	<-c
}

type takeoverFixture struct {
	m      *Manager
	req    *MountRequest
	target string
	fake   *mount.FakeMounter
}

// newTakeoverFixture sets up a manager whose weed is the test binary in the
// given mode, and a target that the host's mount table shows as mounted if
// mounted is set. The statfs of the target answers statfs.
func newTakeoverFixture(t *testing.T, mode string, mounted bool, statfs error) *takeoverFixture {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeWeedModeEnv, mode)
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.MkdirAll(target, 0755); err != nil {
		t.Fatal(err)
	}
	var points []mount.MountPoint
	if mounted {
		points = append(points, mount.MountPoint{Device: "fuse", Path: target, Type: "fuse.seaweedfs"})
	}
	fake := mount.NewFakeMounter(points)
	restore := withFakeMounter(target, fake, func(string) error { return nil })
	t.Cleanup(restore)
	origStatfs := statfsFn
	statfsFn = func(string) error { return statfs }
	t.Cleanup(func() { statfsFn = origStatfs })

	socket := filepath.Join(dir, "vol.sock")
	return &takeoverFixture{
		m:      &Manager{weedBinary: exe, mounts: map[string]*mountEntry{}, volumeLocks: newKeyMutex(), targetLocks: newKeyMutex()},
		target: target,
		fake:   fake,
		req: &MountRequest{
			VolumeID: "vol", TargetPath: target, CacheDir: filepath.Join(dir, "cache"), LocalSocket: socket,
			MountArgs: []string{"mount", "-dir=" + target, "-localSocket=" + socket},
		},
	}
}

func (f *takeoverFixture) unmounts() int {
	n := 0
	for _, a := range f.fake.GetLog() {
		if a.Action == mount.FakeActionUnmount {
			n++
		}
	}
	return n
}

// stopTracked stops the process that the manager tracks at the target.
func (f *takeoverFixture) stopTracked(t *testing.T) {
	t.Helper()
	if entry := f.m.getMount(f.target); entry != nil {
		entry.process.stop(weedQuickStopTimeout)
	}
}

func withTakeoverTimeout(t *testing.T, d time.Duration) {
	orig := takeoverTimeout
	takeoverTimeout = d
	t.Cleanup(func() { takeoverTimeout = orig })
}

// A takeover succeeds once the child serves the handover socket. It leaves the
// live target mounted and tracks the process.
func TestTakeoverSucceedsWhenChildServesHandoverSocket(t *testing.T) {
	f := newTakeoverFixture(t, "bind", true, nil)
	defer f.stopTracked(t)

	resp, err := f.m.Takeover(f.req)
	if err != nil {
		t.Fatalf("takeover: %v", err)
	}
	if resp.LocalSocket != f.req.LocalSocket {
		t.Errorf("local socket %q, want %q", resp.LocalSocket, f.req.LocalSocket)
	}
	if n := f.unmounts(); n != 0 {
		t.Errorf("unmounted the target %d times", n)
	}
	entry := f.m.getMount(f.target)
	if entry == nil {
		t.Fatal("the process is not tracked")
	}
	if entry.process.takingOver.Load() {
		t.Error("the process is still marked as taking over after success")
	}
	if mounted, err := f.m.Mounted(&MountedRequest{VolumeID: "vol", TargetPath: f.target}); err != nil || !mounted.Mounted {
		t.Errorf("mounted = %+v, %v, want true", mounted, err)
	}
	// A second request finds the live mount, as Mount would.
	if _, err := f.m.Takeover(f.req); err != nil {
		t.Errorf("second takeover: %v", err)
	}
}

// Something else that answers on the handover socket, like the running weed,
// is not a success: the listener has to be the child.
func TestTakeoverNeedsTheChildToBeTheListener(t *testing.T) {
	withTakeoverTimeout(t, 400*time.Millisecond)
	f := newTakeoverFixture(t, "hang", true, nil)
	defer f.stopTracked(t)
	old, err := net.Listen("unix", HandoverSocketPath(f.req.LocalSocket))
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	go func() {
		for {
			c, err := old.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()

	if _, err := f.m.Takeover(f.req); err == nil {
		t.Fatal("takeover succeeded although the child does not serve the handover socket")
	}
}

// A child that exits first fails the takeover with its last output, and the
// mount the old weed serves is not unmounted.
func TestTakeoverFailsWhenChildExitsAndDoesNotUnmount(t *testing.T) {
	// The mount is live and the child exits non-zero: without the mark that
	// a takeover child never unmounts, the exit handling would unmount.
	f := newTakeoverFixture(t, "refuse", true, nil)

	_, err := f.m.Takeover(f.req)
	if err == nil {
		t.Fatal("takeover succeeded although the child refused")
	}
	if !strings.Contains(err.Error(), "takeover refused: the running mount has other options") {
		t.Errorf("the error does not carry the last output of the child: %v", err)
	}
	if n := f.unmounts(); n != 0 {
		t.Errorf("unmounted the target %d times after a refused takeover", n)
	}
	if f.m.getMount(f.target) != nil {
		t.Error("the exited process is still tracked")
	}
}

// A takeover child that exits while it is taking over never unmounts, even
// with status 0 and a target that no longer answers: the old weed may still
// serve it, and only the caller can tell.
func TestTakeoverChildExitingWithStatusZeroOnDeadTargetDoesNotUnmount(t *testing.T) {
	f := newTakeoverFixture(t, "exit0", true, syscall.ENOTCONN)

	if _, err := f.m.Takeover(f.req); err == nil {
		t.Fatal("takeover succeeded although the child exited")
	}
	if n := f.unmounts(); n != 0 {
		t.Errorf("unmounted the target %d times", n)
	}
}

func TestTakeoverRefusesTargetThatIsNotMounted(t *testing.T) {
	f := newTakeoverFixture(t, "bind", false, nil)

	_, err := f.m.Takeover(f.req)
	if err == nil || !strings.Contains(err.Error(), "needs a live mount") {
		t.Fatalf("takeover of an unmounted target: %v, want a refusal", err)
	}
	if f.m.getMount(f.target) != nil {
		t.Error("a process was started for a target that is not mounted")
	}
	if n := f.unmounts(); n != 0 {
		t.Errorf("unmounted %d times", n)
	}
}

// When the time is up the child keeps running and stays tracked: it may be
// past go, and killing it would cost the mount.
func TestTakeoverTimeoutLeavesChildRunningAndTracked(t *testing.T) {
	withTakeoverTimeout(t, 300*time.Millisecond)
	f := newTakeoverFixture(t, "hang", true, nil)
	defer f.stopTracked(t)

	_, err := f.m.Takeover(f.req)
	if err == nil || !strings.Contains(err.Error(), "keeps running") {
		t.Fatalf("takeover = %v, want a timeout", err)
	}
	entry := f.m.getMount(f.target)
	if entry == nil {
		t.Fatal("the process is not tracked after the timeout")
	}
	select {
	case <-entry.process.exited:
		t.Fatal("the child was killed on timeout")
	default:
	}
	if !entry.process.takingOver.Load() {
		t.Error("the timed out child is no longer marked as taking over")
	}
	// The child does not hold the mount yet: the old weed may still serve it.
	if resp, err := f.m.Mounted(&MountedRequest{VolumeID: "vol", TargetPath: f.target}); err != nil || resp.Mounted || !resp.TakingOver {
		t.Errorf("mounted = %+v, %v while the takeover is unfinished, want not mounted and taking over", resp, err)
	}
	for name, request := range map[string]func(*MountRequest) (*MountResponse, error){"takeover": f.m.Takeover, "mount": f.m.Mount} {
		if _, err := request(f.req); err == nil || !strings.Contains(err.Error(), "still in progress") {
			t.Errorf("a %s while the takeover is unfinished: %v, want it refused", name, err)
		}
	}
	if list, err := f.m.List(&ListRequest{}); err != nil || len(list.Mounts) != 1 {
		t.Errorf("list = %+v, %v; the unfinished takeover is the service's to finish", list, err)
	}
	if n := f.unmounts(); n != 0 {
		t.Errorf("unmounted %d times", n)
	}
}

func TestTakeoverValidatesLikeMount(t *testing.T) {
	f := newTakeoverFixture(t, "bind", true, nil)
	bad := *f.req
	bad.LocalSocket = ""
	if _, err := f.m.Takeover(&bad); err == nil {
		t.Error("takeover without a local socket succeeded")
	}
	if _, err := f.m.Takeover(nil); err == nil {
		t.Error("takeover of nil succeeded")
	}
}

// A takeover does not share the local socket of another live mount.
func TestTakeoverAppliesTheSocketConflictCheck(t *testing.T) {
	f := newTakeoverFixture(t, "bind", true, nil)
	other := filepath.Join(filepath.Dir(f.target), "other")
	f.m.mounts[other] = &mountEntry{volumeID: "other", localSocket: f.req.LocalSocket, cacheDir: "/x", process: &weedMountProcess{exited: make(chan struct{}), done: make(chan struct{})}}

	if _, err := f.m.Takeover(f.req); err == nil || !strings.Contains(err.Error(), "already uses local socket") {
		t.Fatalf("takeover = %v, want the socket conflict", err)
	}
}

// A weed mount that exits with status 0 while its target is a live mount has
// handed the mount over; one whose target is dead is unmounted as before.
func TestWeedMountExitStatusZeroOnLiveTargetDoesNotUnmount(t *testing.T) {
	for _, tc := range []struct {
		name        string
		statfs      error
		wantUnmount bool
	}{
		{name: "live", statfs: nil, wantUnmount: false},
		{name: "dead", statfs: syscall.ENOTCONN, wantUnmount: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTakeoverFixture(t, "exit0", true, tc.statfs)
			waitForWeedMountExit(t, f.target, 0)
			if got := f.unmounts() > 0; got != tc.wantUnmount {
				t.Fatalf("unmounted: %v, want %v", got, tc.wantUnmount)
			}
		})
	}
}

// A statfs that does not answer counts as live: the mount may just be busy.
func TestWeedMountExitWithHangingStatfsCountsAsLive(t *testing.T) {
	f := newTakeoverFixture(t, "exit0", true, nil)
	block := make(chan struct{})
	defer close(block)
	statfsFn = func(string) error { <-block; return nil }
	origTimeout := statfsTimeout
	statfsTimeout = 50 * time.Millisecond
	defer func() { statfsTimeout = origTimeout }()

	waitForWeedMountExit(t, f.target, 0)
	if n := f.unmounts(); n != 0 {
		t.Fatalf("unmounted %d times although statfs did not answer", n)
	}
}

// Another weed mount that answers on the handover socket after a process
// exited serves the mount now, whatever the exit status and even while the
// mount does not answer statfs yet: the mount is not unmounted.
func TestWeedMountExitWithAnotherHandoverListenerDoesNotUnmount(t *testing.T) {
	f := newTakeoverFixture(t, "exit0", true, syscall.ENOTCONN)
	other, err := net.Listen("unix", HandoverSocketPath(f.req.LocalSocket))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	go func() {
		for {
			c, err := other.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()

	p := newExitedWeedMount(t, f.target, 1)
	p.handoverSocket = HandoverSocketPath(f.req.LocalSocket)
	p.wait()
	if n := f.unmounts(); n != 0 {
		t.Fatalf("unmounted %d times although another weed mount answers on the handover socket", n)
	}

	// Without the listener the same exit unmounts, as before.
	other.Close()
	p = newExitedWeedMount(t, f.target, 1)
	p.handoverSocket = HandoverSocketPath(f.req.LocalSocket)
	p.wait()
	if n := f.unmounts(); n != 1 {
		t.Fatalf("unmounted %d times, want 1 once nobody answers", n)
	}
}

// A takeover that timed out and succeeds later loses its mark, so that its
// process is then handled like any process that serves a mount.
func TestTakeoverThatTimedOutAndSucceedsLaterLosesTheMark(t *testing.T) {
	withTakeoverTimeout(t, 200*time.Millisecond)
	origLate := lateTakeoverPollInterval
	lateTakeoverPollInterval = 50 * time.Millisecond
	t.Cleanup(func() { lateTakeoverPollInterval = origLate })
	f := newTakeoverFixture(t, "bindlate", true, nil)
	defer f.stopTracked(t)

	if _, err := f.m.Takeover(f.req); err == nil || !strings.Contains(err.Error(), "keeps running") {
		t.Fatalf("takeover = %v, want a timeout", err)
	}
	entry := f.m.getMount(f.target)
	if entry == nil {
		t.Fatal("the process is not tracked after the timeout")
	}
	deadline := time.Now().Add(10 * time.Second)
	for entry.process.takingOver.Load() {
		if time.Now().After(deadline) {
			t.Fatal("the process kept its takeover mark after it took the mount over")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if resp, err := f.m.Mounted(&MountedRequest{VolumeID: "vol", TargetPath: f.target}); err != nil || !resp.Mounted {
		t.Errorf("mounted = %+v, %v after the late takeover", resp, err)
	}
}

// List names the mounts of the live processes, and not those that exited.
func TestManagerListsTheMountsOfLiveProcesses(t *testing.T) {
	exited := &weedMountProcess{exited: make(chan struct{}), done: make(chan struct{})}
	close(exited.exited)
	m := &Manager{mounts: map[string]*mountEntry{
		"/b": {volumeID: "v2", process: &weedMountProcess{exited: make(chan struct{}), done: make(chan struct{})}},
		"/a": {volumeID: "v1", process: &weedMountProcess{exited: make(chan struct{}), done: make(chan struct{})}},
		"/c": {volumeID: "v3", process: exited},
	}}
	list, err := m.List(&ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	want := []ListedMount{{VolumeID: "v1", TargetPath: "/a"}, {VolumeID: "v2", TargetPath: "/b"}}
	if fmt.Sprint(list.Mounts) != fmt.Sprint(want) {
		t.Fatalf("list %v, want %v", list.Mounts, want)
	}
}
