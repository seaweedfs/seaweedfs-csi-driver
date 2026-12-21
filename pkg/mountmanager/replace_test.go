//go:build linux

package mountmanager

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

type replaceFixture struct {
	*takeoverFixture
	dir  string
	link string
}

// newReplaceFixture sets up a manager whose weed binary is a symlink to the
// first copy of the test binary, and a live mount at the target that a fake
// weed of the given mode serves.
func newReplaceFixture(t *testing.T, mode string) *replaceFixture {
	t.Helper()
	return newReplaceFixtureWithStatfs(t, mode, nil)
}

// newReplaceFixtureWithStatfs is newReplaceFixture with a target whose statfs
// answers statfs, which a weed mount that exits with status 0 is judged by.
func newReplaceFixtureWithStatfs(t *testing.T, mode string, statfs error) *replaceFixture {
	t.Helper()
	f := &replaceFixture{takeoverFixture: newTakeoverFixture(t, mode, true, statfs)}
	f.dir = filepath.Dir(f.target)
	f.link = filepath.Join(f.dir, "weed")
	pointLink(t, f.link, weedCopy(t, "a"))
	f.m.weedBinary = f.link
	origPoll := takeoverPollInterval
	takeoverPollInterval = 20 * time.Millisecond
	t.Cleanup(func() { takeoverPollInterval = origPoll })
	f.adopt(t, f.req)
	return f
}

// adopt starts the fake weed that the environment names for req, as the weed
// mount that serves the mount, and tracks it. It waits until the weed answers
// on its handover socket if it is to.
func (f *replaceFixture) adopt(t *testing.T, req *MountRequest) *mountEntry {
	t.Helper()
	target := filepath.Clean(req.TargetPath)
	p, err := spawnWeedMount(f.m.weedBinary, "", req.MountArgs, target, req.VolumeID, req.LocalSocket, false)
	if err != nil {
		t.Fatal(err)
	}
	entry := &mountEntry{volumeID: req.VolumeID, targetPath: target, cacheDir: req.CacheDir, localSocket: req.LocalSocket, args: req.MountArgs, process: p}
	f.m.mu.Lock()
	f.m.mounts[target] = entry
	f.m.mu.Unlock()
	go f.m.watchProcessExit(target, entry, p)
	t.Cleanup(func() {
		f.m.mu.Lock()
		e := f.m.mounts[target]
		if e == nil {
			e = entry
		}
		processes := []*weedMountProcess{e.successor, e.process, p}
		f.m.mu.Unlock()
		for _, q := range processes {
			if q != nil {
				q.stop(weedQuickStopTimeout)
			}
		}
	})
	if strings.HasPrefix(os.Getenv(fakeWeedModeEnv), "handover") {
		eventually(t, "the fake weed answers on its handover socket", func() bool { return answersHandover(p.handoverSocket) })
	}
	return entry
}

// adoptUnwatched is adopt without an exit watcher for the weed, for tests
// that play the part of that watcher.
func (f *replaceFixture) adoptUnwatched(t *testing.T, req *MountRequest) *mountEntry {
	t.Helper()
	target := filepath.Clean(req.TargetPath)
	p, err := spawnWeedMount(f.m.weedBinary, "", req.MountArgs, target, req.VolumeID, req.LocalSocket, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.stop(weedQuickStopTimeout) })
	entry := &mountEntry{volumeID: req.VolumeID, targetPath: target, cacheDir: req.CacheDir, localSocket: req.LocalSocket, args: req.MountArgs, process: p}
	f.m.mu.Lock()
	f.m.mounts[target] = entry
	f.m.mu.Unlock()
	if strings.HasPrefix(os.Getenv(fakeWeedModeEnv), "handover") {
		eventually(t, "the fake weed answers on its handover socket", func() bool { return answersHandover(p.handoverSocket) })
	}
	return entry
}

// state returns the process and successor of the entry at target.
func (f *replaceFixture) state(target string) (process, successor *weedMountProcess) {
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	e := f.m.mounts[target]
	if e == nil {
		return nil, nil
	}
	return e.process, e.successor
}

// second returns a request for another volume under the same directory, whose
// target sorts after that of the fixture.
func (f *replaceFixture) second() *MountRequest {
	target := f.target + "2"
	os.MkdirAll(target, 0o755)
	socket := filepath.Join(f.dir, "vol2.sock")
	return &MountRequest{
		VolumeID: "vol2", TargetPath: target, CacheDir: filepath.Join(f.dir, "cache2"), LocalSocket: socket,
		MountArgs: []string{"mount", "-dir=" + target, "-localSocket=" + socket},
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func isDone(p *weedMountProcess) bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func watchers() int {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	return strings.Count(string(buf), "(*Manager).watchProcessExit(")
}

func withPredecessorExitTimeout(t *testing.T, d time.Duration) {
	orig := predecessorExitTimeout
	predecessorExitTimeout = d
	t.Cleanup(func() { predecessorExitTimeout = orig })
}

func withLateReplacePoll(t *testing.T, d time.Duration) {
	orig := lateTakeoverPollInterval
	lateTakeoverPollInterval = d
	t.Cleanup(func() { lateTakeoverPollInterval = orig })
}

// A file is outdated when its path, identity, size or modification time is
// not the recorded one: a removed file can give its inode number to the next,
// so the identity alone cannot tell. The cases below keep the inode and change
// one other thing, except for the rename, which changes the inode.
func TestOutdatedComparesPathIdentitySizeAndModTime(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "weed")
	t0 := time.Unix(1_700_000_000, 0)
	if err := os.WriteFile(path, []byte("one"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(path, t0, t0)
	recorded := func() *weedMountProcess {
		b, i, err := resolveWeedBinary(path)
		if err != nil {
			t.Fatal(err)
		}
		return &weedMountProcess{binary: b, binaryInfo: i}
	}
	outdated := func(p *weedMountProcess, at string) bool {
		b, i, err := resolveWeedBinary(at)
		if err != nil {
			t.Fatal(err)
		}
		return p.outdated(b, i)
	}

	p := recorded()
	if outdated(p, path) {
		t.Error("an unchanged file is outdated")
	}
	link := filepath.Join(dir, "weed-link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if outdated(p, link) {
		t.Error("the same file through a symlink is outdated")
	}
	// The same inode under another path.
	hard := filepath.Join(dir, "weed-hard")
	if err := os.Link(path, hard); err != nil {
		t.Fatal(err)
	}
	if !outdated(p, hard) {
		t.Error("the same file under another path is not outdated")
	}
	// The same inode and path with another modification time.
	other := t0.Add(time.Hour)
	os.Chtimes(path, other, other)
	if !outdated(p, path) {
		t.Error("a file with another modification time is not outdated")
	}
	os.Chtimes(path, t0, t0)
	if outdated(p, path) {
		t.Error("a file with its modification time back is outdated")
	}
	// The same inode, path and modification time with another size.
	if err := os.WriteFile(path, []byte("three"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(path, t0, t0)
	if !outdated(p, path) {
		t.Error("a file of another size is not outdated")
	}
	// A new file under the same path, as a rename gives it, of the same size
	// and modification time: only the file identity tells it apart.
	p = recorded()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte("three"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmp, t0, t0); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	if !outdated(p, path) {
		t.Error("a file renamed over the path is not outdated")
	}
	if (&weedMountProcess{}).outdated(p.binary, p.binaryInfo) {
		t.Error("a process without a recorded file is outdated")
	}
}

// (a) A binary that did not change moves nothing.
func TestReplaceOneLeavesMountsOfTheCurrentBinaryAlone(t *testing.T) {
	f := newReplaceFixture(t, "handover")
	before, _ := f.state(f.target)
	// A pass that started a process would see this one refuse.
	t.Setenv(fakeWeedModeEnv, "refuse")

	target, err := f.m.replaceOne()
	if target != "" || err != nil {
		t.Fatalf("pass = %q, %v; want nothing", target, err)
	}
	if after, succ := f.state(f.target); after != before || succ != nil {
		t.Error("the entry changed")
	}
}

// (b) A binary that cannot be resolved leaves every mount alone.
func TestReplaceOneWithADanglingBinaryLeavesMountsAlone(t *testing.T) {
	f := newReplaceFixture(t, "handover")
	before, _ := f.state(f.target)
	pointLink(t, f.link, filepath.Join(f.dir, "gone"))

	for range 2 {
		target, err := f.m.replaceOne()
		if target != "" || err == nil {
			t.Fatalf("pass = %q, %v; want a resolve error and no target", target, err)
		}
	}
	if f.m.lastResolveErr == "" {
		t.Error("the resolve error is not remembered, so it would be logged every pass")
	}
	if after, succ := f.state(f.target); after != before || succ != nil || !running(&mountEntry{process: after}) {
		t.Error("the mount was touched")
	}
	if n := f.unmounts(); n != 0 {
		t.Errorf("unmounted %d times", n)
	}
}

// (c) An outdated mount whose weed has no handover is not asked, and noted once.
func TestReplaceOneSkipsMountsWithoutHandover(t *testing.T) {
	f := newReplaceFixture(t, "hang")
	before, _ := f.state(f.target)
	pointLink(t, f.link, weedCopy(t, "b"))
	// A process that was started would take the handover socket.
	t.Setenv(fakeWeedModeEnv, "handover")

	for range 2 {
		if target, err := f.m.replaceOne(); target != "" || err != nil {
			t.Fatalf("pass = %q, %v; want nothing", target, err)
		}
	}
	if after, succ := f.state(f.target); after != before || succ != nil {
		t.Error("the entry changed")
	}
	if answersHandover(before.handoverSocket) {
		t.Error("a process was started for a mount without handover")
	}
	f.m.replaceMu.Lock()
	defer f.m.replaceMu.Unlock()
	if len(f.m.noHandover) != 1 || !f.m.noHandover[before] {
		t.Errorf("noHandover = %v, want the process", f.m.noHandover)
	}
	if f.m.backoff != nil && len(f.m.backoff) != 0 {
		t.Error("a mount without handover was put into backoff")
	}
}

// (d) A successor that exits first changes nothing, and the mount is left
// alone for the backoff.
func TestReplaceOneSuccessorExitsFirst(t *testing.T) {
	f := newReplaceFixture(t, "handover")
	before, _ := f.state(f.target)
	pointLink(t, f.link, weedCopy(t, "b"))
	t.Setenv(fakeWeedModeEnv, "refuse")

	target, err := f.m.replaceOne()
	if target != f.target || err == nil || !strings.Contains(err.Error(), "takeover refused") {
		t.Fatalf("pass = %q, %v; want the refusal of %s", target, err, f.target)
	}
	if after, succ := f.state(f.target); after != before || succ != nil {
		t.Error("the entry changed")
	}
	if !running(&mountEntry{process: before}) || !answersHandover(before.handoverSocket) {
		t.Error("the running weed does not serve")
	}
	time.Sleep(300 * time.Millisecond) // the successor's exit handling
	if n := f.unmounts(); n != 0 {
		t.Errorf("unmounted %d times", n)
	}
	// The next pass leaves it alone: a process that was started would succeed.
	t.Setenv(fakeWeedModeEnv, "handover")
	if target, err := f.m.replaceOne(); target != "" || err != nil {
		t.Fatalf("pass in backoff = %q, %v; want nothing", target, err)
	}
	if after, _ := f.state(f.target); after != before {
		t.Error("the mount was replaced in backoff")
	}
}

// (e) A successful replacement makes the successor the entry's process. The
// exit of the predecessor neither removes the entry nor unmounts.
func TestReplaceOneSuccess(t *testing.T) {
	f := newReplaceFixture(t, "handover")
	old, _ := f.state(f.target)
	copyB := weedCopy(t, "b")
	pointLink(t, f.link, copyB)

	target, err := f.m.replaceOne()
	if target != f.target || err != nil {
		t.Fatalf("pass = %q, %v", target, err)
	}
	now, succ := f.state(f.target)
	if now == old || succ != nil || now.binary != copyB || now.takingOver.Load() {
		t.Fatalf("process %p (old %p), successor %v, binary %q", now, old, succ, now.binary)
	}
	eventually(t, "the predecessor has exited", func() bool { return isDone(old) })
	time.Sleep(500 * time.Millisecond) // its watcher runs after done
	if again, _ := f.state(f.target); again != now {
		t.Fatal("the entry was removed or changed after the predecessor exited")
	}
	if n := f.unmounts(); n != 0 {
		t.Errorf("unmounted %d times", n)
	}
	if resp, err := f.m.Mounted(&MountedRequest{VolumeID: "vol", TargetPath: f.target}); err != nil || !resp.Mounted {
		t.Errorf("mounted = %+v, %v", resp, err)
	}
	list, _ := f.m.List(&ListRequest{})
	if len(list.Mounts) != 1 || list.Mounts[0].WeedBinary != copyB || list.Mounts[0].Replacing || list.WeedBinary != copyB {
		t.Errorf("list = %+v", list)
	}
	if target, err := f.m.replaceOne(); target != "" || err != nil {
		t.Errorf("a second pass = %q, %v; want nothing", target, err)
	}
}

// The successor becomes the process only once the predecessor has finished
// exiting. Its exit handling unmounts a target it finds served by nobody, so
// an Unmount and a fresh Mount at the target must not get in before it. The
// predecessor here takes 500 ms to exit after the handover.
func TestReplaceSettlesOnceThePredecessorHasExited(t *testing.T) {
	f := newReplaceFixture(t, "handoverslow")
	old, _ := f.state(f.target)
	pointLink(t, f.link, weedCopy(t, "b"))
	t.Setenv(fakeWeedModeEnv, "handover")

	if target, err := f.m.replaceOne(); target != f.target || err != nil {
		t.Fatalf("pass = %q, %v", target, err)
	}
	if !isDone(old) {
		t.Fatal("the successor became the process before the predecessor had finished exiting")
	}
	if now, succ := f.state(f.target); now == old || succ != nil {
		t.Fatalf("not promoted: process %p (old %p), successor %v", now, old, succ)
	}
}

// A predecessor that does not exit after it handed the mount over is stopped
// once predecessorExitTimeout has passed, and the successor becomes the process.
func TestReplaceStopsAPredecessorThatDoesNotExit(t *testing.T) {
	withPredecessorExitTimeout(t, 300*time.Millisecond)
	f := newReplaceFixture(t, "handoverstay")
	old, _ := f.state(f.target)
	pointLink(t, f.link, weedCopy(t, "b"))
	t.Setenv(fakeWeedModeEnv, "handover")

	if target, err := f.m.replaceOne(); target != f.target || err != nil {
		t.Fatalf("pass = %q, %v", target, err)
	}
	if !isDone(old) {
		t.Fatal("the predecessor still runs after the move")
	}
	if now, succ := f.state(f.target); now == old || succ != nil {
		t.Fatalf("not promoted: process %p (old %p), successor %v", now, old, succ)
	}
	if n := f.unmounts(); n != 0 {
		t.Errorf("unmounted %d times", n)
	}
}

// A late move, whose successor serves only after the takeover timed out, also
// stops a predecessor that does not exit after the handover, and then settles.
func TestReplaceLateSuccessStopsAPredecessorThatDoesNotExit(t *testing.T) {
	withTakeoverTimeout(t, 200*time.Millisecond)
	withLateReplacePoll(t, 50*time.Millisecond)
	withPredecessorExitTimeout(t, 300*time.Millisecond)
	f := newReplaceFixture(t, "handoverstay")
	old, _ := f.state(f.target)
	pointLink(t, f.link, weedCopy(t, "b"))
	t.Setenv(fakeWeedModeEnv, "handoverlate")

	if _, err := f.m.replaceOne(); err == nil {
		t.Fatal("no timeout")
	}
	eventually(t, "promotion", func() bool { p, s := f.state(f.target); return p != old && p != nil && s == nil })
	if !isDone(old) {
		t.Fatal("the predecessor still runs after the late move settled")
	}
	if n := f.unmounts(); n != 0 {
		t.Errorf("unmounted %d times", n)
	}
}

// While a move waits for the old weed to exit, a successor that took the mount
// over and then exited leaves the mount without a server: Mount and Mounted do
// not report it as mounted until the exit of the old weed settles the entry.
// The entry is put in that state directly: the old weed does not exit after
// the handover, and the successor is killed once it serves.
func TestMountDoesNotReportAMountWhoseSuccessorDiedDuringTheWait(t *testing.T) {
	f := newReplaceFixture(t, "handoverstay")
	old, _ := f.state(f.target)
	pointLink(t, f.link, weedCopy(t, "b"))
	binary, info, err := resolveWeedBinary(f.m.weedBinary)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeWeedModeEnv, "handover")
	_, successor, err := f.m.startSuccessor(f.target, old, binary, info)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the successor serves the mount", func() bool { return servesHandover(successor) })
	successor.cmd.Process.Kill()
	<-successor.done

	if _, err := f.m.Mount(f.req); err == nil {
		t.Error("Mount answered that the volume is mounted while nothing serves the mount")
	}
	if resp, err := f.m.Mounted(&MountedRequest{VolumeID: "vol", TargetPath: f.target}); err != nil || resp.Mounted {
		t.Errorf("mounted = %+v, %v", resp, err)
	}
	old.stop(weedQuickStopTimeout)
	eventually(t, "the exit of the old weed settles the entry", func() bool { p, _ := f.state(f.target); return p == nil })
}

// A successor that exits after it took the mount over, before the move has
// settled, does not become the entry's process, and the move fails: nothing
// serves the mount. While the old weed runs, the entry stays as it is, so that
// Mounted answers that the volume is not mounted, and the exit of the old weed
// ends it. If that exit has ended the entry already, the move fails all the
// same. If the exit handling of the old weed ran while the successor was alive
// and left the entry to the move, the move ends it.
func TestSettleFailsWhenTheSuccessorExitedAfterTheHandover(t *testing.T) {
	// killedSuccessor starts a successor for the mount at target that old
	// serves, waits until it serves the mount, and kills it.
	killedSuccessor := func(t *testing.T, f *replaceFixture, target string, old *weedMountProcess) (*mountEntry, *weedMountProcess) {
		t.Helper()
		pointLink(t, f.link, weedCopy(t, "b"))
		binary, info, err := resolveWeedBinary(f.m.weedBinary)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv(fakeWeedModeEnv, "handover")
		entry, successor, err := f.m.startSuccessor(target, old, binary, info)
		if err != nil {
			t.Fatal(err)
		}
		eventually(t, "the successor serves the mount", func() bool { return servesHandover(successor) })
		successor.cmd.Process.Kill()
		<-successor.done
		return entry, successor
	}

	t.Run("old weed runs", func(t *testing.T) {
		f := newReplaceFixture(t, "handoverstay")
		old, _ := f.state(f.target)
		entry, successor := killedSuccessor(t, f, f.target, old)

		if err := f.m.settleServing(f.target, entry, successor); err == nil {
			t.Error("the move settled on a successor that has exited")
		}
		if now, succ := f.state(f.target); now != old || succ != successor {
			t.Errorf("process %p (old %p), successor %p (exited %p): the entry changed while the old weed runs", now, old, succ, successor)
		}
		if resp, err := f.m.Mounted(&MountedRequest{VolumeID: "vol", TargetPath: f.target}); err != nil || resp.Mounted {
			t.Errorf("mounted = %+v, %v", resp, err)
		}
		old.stop(weedQuickStopTimeout)
		eventually(t, "the exit of the old weed ends the entry", func() bool { p, _ := f.state(f.target); return p == nil })
	})

	t.Run("old weed's exit ended the entry", func(t *testing.T) {
		f := newReplaceFixture(t, "handoverstay")
		old, _ := f.state(f.target)
		entry, successor := killedSuccessor(t, f, f.target, old)
		old.stop(weedQuickStopTimeout)
		eventually(t, "the exit of the old weed ends the entry", func() bool { p, _ := f.state(f.target); return p == nil })

		if err := f.m.settleServing(f.target, entry, successor); err == nil {
			t.Error("the move settled on a successor that has exited")
		}
		if p, _ := f.state(f.target); p != nil {
			t.Errorf("the entry came back with process %p", p)
		}
	})

	t.Run("old weed's exit left the entry to the move", func(t *testing.T) {
		f := newReplaceFixture(t, "handoverstay")
		// An entry without an exit watcher stands for one whose old weed's
		// exit handling has run while the successor was alive, and has left
		// the entry to the move.
		entry := f.adoptUnwatched(t, f.second())
		target, old := entry.targetPath, entry.process
		_, successor := killedSuccessor(t, f, target, old)
		old.stop(weedQuickStopTimeout)

		if err := f.m.settleServing(target, entry, successor); err == nil {
			t.Error("the move settled on a successor that has exited")
		}
		if p, _ := f.state(target); p != nil {
			t.Errorf("the entry of a mount that nothing serves was kept, with process %p", p)
		}
	})
}

// A mount whose handover socket another process answers is not moved. A weed
// that another mount service started for a takeover listens there once it has
// taken the mount over, while the weed of the entry may still be exiting, and
// a successor would take the mount from that weed.
func TestReplaceOneLeavesAMountWhoseHandoverSocketAnotherProcessAnswers(t *testing.T) {
	withPredecessorExitTimeout(t, time.Second)
	f := newReplaceFixture(t, "handoverstay")
	old, _ := f.state(f.target)
	// The test takes the socket over as a weed does; the old weed runs on.
	os.Remove(old.handoverSocket)
	l, err := net.Listen("unix", old.handoverSocket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	own, err := os.Stat(old.handoverSocket)
	if err != nil {
		t.Fatal(err)
	}
	pointLink(t, f.link, weedCopy(t, "b"))

	if target, err := f.m.replaceOne(); target != "" || err != nil {
		t.Errorf("pass = %q, %v; want the mount left alone", target, err)
	}
	if now, succ := f.state(f.target); now != old || succ != nil {
		t.Errorf("process %p (old %p), successor %p: a successor was started", now, old, succ)
	}
	if cur, err := os.Stat(old.handoverSocket); err != nil || !os.SameFile(own, cur) {
		t.Error("the handover socket was taken from the process that answers on it")
	}
	if !f.m.noHandover[old] {
		t.Error("it was not logged that the mount keeps its weed")
	}
}

// A predecessor judged to have handed the mount over because its mount still
// answered statfs, while the successor does not listen on the handover socket,
// does not make the successor the process: it has not taken the mount over.
func TestPredecessorExitDoesNotPromoteASuccessorThatDoesNotServe(t *testing.T) {
	// The watchers are counted across the test binary.
	eventually(t, "the exit watchers of earlier tests have ended", func() bool { return watchers() == 0 })
	f := newReplaceFixtureWithStatfs(t, "bind", nil)
	old, _ := f.state(f.target)
	eventually(t, "the fake weed answers on its handover socket", func() bool { return answersHandover(old.handoverSocket) })
	pointLink(t, f.link, weedCopy(t, "b"))
	binary, info, err := resolveWeedBinary(f.m.weedBinary)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeWeedModeEnv, "hang")
	_, successor, err := f.m.startSuccessor(f.target, old, binary, info)
	if err != nil {
		t.Fatal(err)
	}

	old.stop(weedQuickStopTimeout)
	if !old.handedOver {
		t.Fatal("the predecessor was not judged to have handed the mount over; the test does not cover the case")
	}
	// Its watcher ends after done; a promotion would start one for the
	// successor.
	eventually(t, "the predecessor's watcher has ended without starting another", func() bool { return watchers() == 0 })
	if now, succ := f.state(f.target); now != old || succ != successor {
		t.Fatalf("process %p (old %p), successor %p (started %p): a successor that does not serve the mount was promoted", now, old, succ, successor)
	}
}

// A successor that the exit watcher of the predecessor found listening on the
// handover socket, and that exits before the watcher takes m.mu again, is not
// promoted: nothing serves the mount, and the entry ends.
func TestPredecessorExitDoesNotPromoteASuccessorThatExitedSince(t *testing.T) {
	f := newReplaceFixture(t, "handoverstay")
	// The test plays the part of the exit watcher of the old weed.
	entry := f.adoptUnwatched(t, f.second())
	target, old := entry.targetPath, entry.process
	pointLink(t, f.link, weedCopy(t, "b"))
	binary, info, err := resolveWeedBinary(f.m.weedBinary)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeWeedModeEnv, "handover")
	_, successor, err := f.m.startSuccessor(target, old, binary, info)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the successor serves the mount", func() bool { return servesHandover(successor) })
	old.stop(weedQuickStopTimeout)
	if !old.handedOver {
		t.Fatal("the old weed was not judged to have handed the mount over; the test does not cover the case")
	}
	// The watcher finds the successor listening, and the successor exits
	// before the watcher takes m.mu again.
	if !servesHandover(successor) {
		t.Fatal("the successor does not listen on the handover socket")
	}
	successor.cmd.Process.Kill()
	<-successor.done

	volumeLock := f.m.volumeLocks.get(entry.volumeID)
	volumeLock.Lock()
	defer volumeLock.Unlock()
	targetLock := f.m.targetLocks.get(target)
	targetLock.Lock()
	defer targetLock.Unlock()
	f.m.promoteServing(target, entry, old, successor)
	if p, _ := f.state(target); p != nil {
		t.Errorf("process %p (the successor that exited: %p): the entry of a mount that nothing serves was kept", p, successor)
	}
}

// (f) A predecessor that exits having handed the mount over before replace
// notices the success: the successor is promoted once, with one watcher.
func TestReplacePredecessorExitsBeforeSuccessIsNoticed(t *testing.T) {
	// The watchers are counted across the test binary.
	eventually(t, "the exit watchers of earlier tests have ended", func() bool { return watchers() == 0 })
	f := newReplaceFixture(t, "handover")
	old, _ := f.state(f.target)
	pointLink(t, f.link, weedCopy(t, "b"))
	takeoverPollInterval = 2 * time.Second
	base := watchers()

	if target, err := f.m.replaceOne(); target != f.target || err != nil {
		t.Fatalf("pass = %q, %v", target, err)
	}
	if !isDone(old) {
		t.Fatal("the predecessor had not exited when replace noticed the success; the test does not cover the case")
	}
	now, succ := f.state(f.target)
	if now == old || succ != nil {
		t.Fatal("the successor was not promoted")
	}
	eventually(t, "the watcher of the predecessor is gone", func() bool { return watchers() <= base })
	time.Sleep(200 * time.Millisecond)
	if n := watchers(); n != base {
		t.Errorf("%d watchers, want %d: the predecessor's watcher is replaced by the successor's", n, base)
	}
	if n := f.unmounts(); n != 0 {
		t.Errorf("unmounted %d times", n)
	}
}

// (g) A successor that is late stays tracked. While the mount is theirs to
// settle, Mount refuses and does not unmount; once the successor serves, the
// watcher promotes it.
func TestReplaceTimeoutKeepsSuccessorAndPromotesLate(t *testing.T) {
	withTakeoverTimeout(t, 200*time.Millisecond)
	withLateReplacePoll(t, 50*time.Millisecond)
	// A predecessor that dies without handing the mount over: its mount does
	// not answer.
	f := newReplaceFixtureWithStatfs(t, "handover", syscall.ENOTCONN)
	old, _ := f.state(f.target)
	copyB := weedCopy(t, "b")
	pointLink(t, f.link, copyB)
	t.Setenv(fakeWeedModeEnv, "handoverlate")

	start := time.Now()
	target, err := f.m.replaceOne()
	if target != f.target || err == nil || !strings.Contains(err.Error(), "keeps running") {
		t.Fatalf("pass = %q, %v; want a timeout", target, err)
	}
	// The backoff counts from the failure, not from the start of the pass.
	if until := f.m.backoff[replaceKey{f.target, old}]; until.Before(start.Add(takeoverTimeout + weedReplaceBackoff)) {
		t.Errorf("backoff until %v, want at least %v after the pass began", until.Sub(start), takeoverTimeout+weedReplaceBackoff)
	}
	if _, succ := f.state(f.target); succ == nil {
		t.Fatal("the successor is not tracked after the timeout")
	}
	// The predecessor dies; its entry has a live successor and is not stale.
	old.stop(weedQuickStopTimeout)
	time.Sleep(200 * time.Millisecond)
	if now, succ := f.state(f.target); now != old || succ == nil {
		t.Fatalf("the entry changed after the predecessor exited: process %p, successor %v", now, succ)
	}
	unmounts := f.unmounts()
	if _, err := f.m.Mount(f.req); err == nil || !strings.Contains(err.Error(), "still in progress") {
		t.Errorf("mount = %v, want it refused as in progress", err)
	}
	if _, err := f.m.Takeover(f.req); err == nil || !strings.Contains(err.Error(), "still in progress") {
		t.Errorf("takeover = %v, want it refused as in progress", err)
	}
	if n := f.unmounts(); n != unmounts {
		t.Errorf("a request unmounted the target of the successor (%d unmounts, %d before)", n, unmounts)
	}
	if resp, _ := f.m.Mounted(&MountedRequest{VolumeID: "vol", TargetPath: f.target}); !resp.TakingOver || resp.Mounted {
		t.Errorf("mounted = %+v while the successor takes over", resp)
	}
	if list, _ := f.m.List(&ListRequest{}); len(list.Mounts) != 1 || !list.Mounts[0].Replacing || list.Mounts[0].WeedBinary != copyB {
		t.Errorf("list = %+v, want the entry with its successor", list)
	}

	eventually(t, "the successor is promoted", func() bool { p, s := f.state(f.target); return p != old && s == nil })
	now, _ := f.state(f.target)
	if now.takingOver.Load() || now.binary != copyB {
		t.Errorf("promoted process: takingOver %v, binary %q", now.takingOver.Load(), now.binary)
	}
	if resp, _ := f.m.Mounted(&MountedRequest{VolumeID: "vol", TargetPath: f.target}); !resp.Mounted {
		t.Errorf("mounted = %+v after the promotion", resp)
	}
}

// A late successor that is promoted while the predecessor lives, and one that
// exits late, leave the entry in order.
func TestReplaceTimeoutLateOutcomes(t *testing.T) {
	withTakeoverTimeout(t, 200*time.Millisecond)
	withLateReplacePoll(t, 50*time.Millisecond)

	t.Run("late success", func(t *testing.T) {
		f := newReplaceFixture(t, "handover")
		old, _ := f.state(f.target)
		pointLink(t, f.link, weedCopy(t, "b"))
		t.Setenv(fakeWeedModeEnv, "handoverlate")
		if _, err := f.m.replaceOne(); err == nil {
			t.Fatal("no timeout")
		}
		eventually(t, "promotion", func() bool { p, s := f.state(f.target); return p != old && s == nil })
		time.Sleep(400 * time.Millisecond)
		if p, _ := f.state(f.target); p == old || p == nil {
			t.Error("the entry is gone or the old process is back")
		}
		if n := f.unmounts(); n != 0 {
			t.Errorf("unmounted %d times", n)
		}
	})

	t.Run("late exit", func(t *testing.T) {
		f := newReplaceFixture(t, "handover")
		old, _ := f.state(f.target)
		pointLink(t, f.link, weedCopy(t, "b"))
		t.Setenv(fakeWeedModeEnv, "exitlate")
		if _, err := f.m.replaceOne(); err == nil {
			t.Fatal("no timeout")
		}
		eventually(t, "the successor is cleared", func() bool { _, s := f.state(f.target); return s == nil })
		time.Sleep(300 * time.Millisecond)
		if p, _ := f.state(f.target); p != old || !answersHandover(old.handoverSocket) {
			t.Error("the predecessor does not serve the mount any more")
		}
		if n := f.unmounts(); n != 0 {
			t.Errorf("unmounted %d times", n)
		}
	})
}

// A predecessor that died without handing the mount over leaves its entry to
// the successor; when the successor exits too, the entry goes.
func TestReplaceEntryGoesWhenPredecessorAndSuccessorBothDie(t *testing.T) {
	withTakeoverTimeout(t, 200*time.Millisecond)
	withLateReplacePoll(t, 50*time.Millisecond)
	f := newReplaceFixtureWithStatfs(t, "handover", syscall.ENOTCONN)
	old, _ := f.state(f.target)
	pointLink(t, f.link, weedCopy(t, "b"))
	t.Setenv(fakeWeedModeEnv, "exitlate")
	if _, err := f.m.replaceOne(); err == nil {
		t.Fatal("no timeout")
	}
	old.stop(weedQuickStopTimeout)
	eventually(t, "the entry is removed", func() bool { p, _ := f.state(f.target); return p == nil })
}

// (h) Unmount while a successor is pending stops both processes.
func TestUnmountStopsAPendingSuccessor(t *testing.T) {
	withTakeoverTimeout(t, 200*time.Millisecond)
	withLateReplacePoll(t, 50*time.Millisecond)
	f := newReplaceFixture(t, "handover")
	old, _ := f.state(f.target)
	pointLink(t, f.link, weedCopy(t, "b"))
	t.Setenv(fakeWeedModeEnv, "hang")
	if _, err := f.m.replaceOne(); err == nil {
		t.Fatal("no timeout")
	}
	_, succ := f.state(f.target)
	if succ == nil {
		t.Fatal("no successor")
	}

	if _, err := f.m.Unmount(&UnmountRequest{VolumeID: "vol", TargetPath: f.target}); err != nil {
		t.Fatal(err)
	}
	if !isDone(old) || !isDone(succ) {
		t.Errorf("after the unmount the predecessor is done: %v, the successor: %v", isDone(old), isDone(succ))
	}
	if p, _ := f.state(f.target); p != nil {
		t.Error("the entry is still there")
	}
}

// (i) A mount whose process is still taking it over, for a takeover from
// another service, is not replaced.
func TestReplaceOneSkipsAMountThatIsTakingOver(t *testing.T) {
	f := newReplaceFixture(t, "handover")
	old, _ := f.state(f.target)
	old.takingOver.Store(true)
	pointLink(t, f.link, weedCopy(t, "b"))
	t.Setenv(fakeWeedModeEnv, "refuse") // a process that was started would fail the pass

	if target, err := f.m.replaceOne(); target != "" || err != nil {
		t.Fatalf("pass = %q, %v; want nothing", target, err)
	}
	binary, info, err := resolveWeedBinary(f.link)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.m.replace(f.target, old, binary, info); err == nil {
		t.Error("replace of a mount that is taking over succeeded")
	}
	if p, s := f.state(f.target); p != old || s != nil {
		t.Error("the entry changed")
	}
	old.takingOver.Store(false)
}

// (j) A pass replaces one mount at most.
func TestReplaceOneReplacesOneMountPerPass(t *testing.T) {
	f := newReplaceFixture(t, "handover")
	req2 := f.second()
	f.adopt(t, req2)
	target2 := filepath.Clean(req2.TargetPath)
	old1, _ := f.state(f.target)
	old2, _ := f.state(target2)
	pointLink(t, f.link, weedCopy(t, "b"))

	if target, err := f.m.replaceOne(); target != f.target || err != nil {
		t.Fatalf("first pass = %q, %v", target, err)
	}
	if p, _ := f.state(f.target); p == old1 {
		t.Error("the first mount was not replaced")
	}
	if p, s := f.state(target2); p != old2 || s != nil {
		t.Error("the second mount was touched in the first pass")
	}
	if target, err := f.m.replaceOne(); target != target2 || err != nil {
		t.Fatalf("second pass = %q, %v", target, err)
	}
	if target, err := f.m.replaceOne(); target != "" || err != nil {
		t.Fatalf("third pass = %q, %v; want nothing", target, err)
	}
}

// (k) A weed binary without the handover is never started on a live mount: it
// would mount the target anew, unmounting the live mount and taking the local
// socket of the weed that serves it. The answer belongs to the file, so the
// next file is asked again.
func TestReplaceOneLeavesMountsAloneForABinaryWithoutHandover(t *testing.T) {
	f := newReplaceFixture(t, "handover")
	old, _ := f.state(f.target)
	pointLink(t, f.link, weedCopy(t, "b"))
	t.Setenv(fakeWeedModeEnv, "nohandover")

	for i := 0; i < 2; i++ {
		if target, err := f.m.replaceOne(); target != "" || err != nil {
			t.Fatalf("pass %d = %q, %v; want nothing", i, target, err)
		}
	}
	if p, s := f.state(f.target); p != old || s != nil {
		t.Fatal("the entry changed")
	}
	if !answersHandover(old.handoverSocket) {
		t.Error("the running weed does not serve")
	}
	if n := f.unmounts(); n != 0 {
		t.Errorf("unmounted %d times", n)
	}

	t.Setenv(fakeWeedModeEnv, "handover")
	copyC := weedCopy(t, "c")
	pointLink(t, f.link, copyC)
	if target, err := f.m.replaceOne(); target != f.target || err != nil {
		t.Fatalf("pass to a weed with the handover = %q, %v", target, err)
	}
	if p, _ := f.state(f.target); p == old || p.binary != copyC {
		t.Errorf("the mount runs %s, want %s", p.binary, copyC)
	}
}

// (l) A pass moves only the process it chose: another process that has taken
// its place at the target meanwhile is left alone.
func TestReplaceLeavesAProcessOtherThanTheChosenOne(t *testing.T) {
	f := newReplaceFixture(t, "handover")
	old, _ := f.state(f.target)
	pointLink(t, f.link, weedCopy(t, "b"))
	binary, info, err := resolveWeedBinary(f.link)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.m.replace(f.target, &weedMountProcess{}, binary, info); !errors.Is(err, errNotReplaceable) {
		t.Fatalf("replace = %v, want %v", err, errNotReplaceable)
	}
	if p, s := f.state(f.target); p != old || s != nil {
		t.Error("the entry changed")
	}
}

// (m) An Unmount that finds the mount handed over to a successor that is not
// the entry's process yet stops both and unmounts the target, which neither of
// them unmounts: the successor stops as one that is taking the mount over.
func TestUnmountUnmountsAMountHandedOverToAPendingSuccessor(t *testing.T) {
	f := newTakeoverFixture(t, "handover", true, nil)
	req := f.req
	old, err := spawnWeedMount(f.m.weedBinary, "", req.MountArgs, f.target, req.VolumeID, req.LocalSocket, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { old.stop(weedQuickStopTimeout) })
	eventually(t, "the old weed answers on its handover socket", func() bool { return answersHandover(old.handoverSocket) })
	successor, err := spawnWeedMount(f.m.weedBinary, "", req.MountArgs, f.target, req.VolumeID, req.LocalSocket, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { successor.stop(weedQuickStopTimeout) })
	eventually(t, "the old weed has handed the mount over", func() bool { return isDone(old) })
	if !old.handedOver {
		t.Fatal("the old weed exited without handing the mount over")
	}
	// No watcher runs: the entry stays as a takeover that timed out left it.
	f.m.mounts[f.target] = &mountEntry{volumeID: req.VolumeID, targetPath: f.target, cacheDir: req.CacheDir,
		localSocket: req.LocalSocket, args: req.MountArgs, process: old, successor: successor}

	if _, err := f.m.Unmount(&UnmountRequest{VolumeID: req.VolumeID, TargetPath: f.target}); err != nil {
		t.Fatal(err)
	}
	if !isDone(successor) {
		t.Error("the successor still runs")
	}
	if n := f.unmounts(); n != 1 {
		t.Errorf("unmounted %d times, want 1", n)
	}
	if f.m.getMount(f.target) != nil {
		t.Error("the entry is still there")
	}
}

// (n) A help that did not run to its end says nothing about the handover: the
// file is asked again on the next pass.
func TestReplaceOneAsksAgainAfterAHelpThatTimedOut(t *testing.T) {
	f := newReplaceFixture(t, "handover")
	old, _ := f.state(f.target)
	pointLink(t, f.link, weedCopy(t, "b"))
	orig := handoverHelpTimeout
	handoverHelpTimeout = 200 * time.Millisecond
	t.Cleanup(func() { handoverHelpTimeout = orig })

	for _, mode := range []string{"slowhelp", "hanghelp", "killhelp"} {
		t.Setenv(fakeWeedModeEnv, mode)
		if target, err := f.m.replaceOne(); target != "" || err != nil {
			t.Fatalf("pass with a help that times out (%s) = %q, %v; want nothing", mode, target, err)
		}
		if p, s := f.state(f.target); p != old || s != nil {
			t.Fatalf("the entry changed (%s)", mode)
		}
	}
	t.Setenv(fakeWeedModeEnv, "handover")
	if target, err := f.m.replaceOne(); target != f.target || err != nil {
		t.Fatalf("next pass = %q, %v; want the move", target, err)
	}
}

// (o) A file that changed after it was checked is not started: another file
// may have taken its path. A later pass checks that one.
func TestReplaceLeavesAMountAloneWhenTheCheckedFileChanged(t *testing.T) {
	f := newReplaceFixture(t, "handover")
	old, _ := f.state(f.target)
	pointLink(t, f.link, weedCopy(t, "touched"))
	binary, info, err := resolveWeedBinary(f.link)
	if err != nil {
		t.Fatal(err)
	}
	later := info.ModTime().Add(time.Second)
	if err := os.Chtimes(binary, later, later); err != nil {
		t.Fatal(err)
	}
	if err := f.m.replace(f.target, old, binary, info); !errors.Is(err, errNotReplaceable) {
		t.Fatalf("replace = %v, want %v", err, errNotReplaceable)
	}
	if p, s := f.state(f.target); p != old || s != nil {
		t.Error("the entry changed")
	}
}

// (p) A move holds no lock of the mount while the new weed takes it over:
// requests for the volume are answered meanwhile, and an Unmount ends the move.
func TestRequestsDoNotWaitForAMove(t *testing.T) {
	withTakeoverTimeout(t, 30*time.Second)
	f := newReplaceFixture(t, "handover")
	old, _ := f.state(f.target)
	pointLink(t, f.link, weedCopy(t, "b"))
	t.Setenv(fakeWeedModeEnv, "hang") // the new weed never takes the mount over

	result := make(chan error, 1)
	go func() {
		_, err := f.m.replaceOne()
		result <- err
	}()
	eventually(t, "the successor is tracked", func() bool { _, s := f.state(f.target); return s != nil })

	start := time.Now()
	resp, err := f.m.Mounted(&MountedRequest{VolumeID: "vol", TargetPath: f.target})
	if err != nil || !resp.Mounted {
		t.Errorf("mounted = %+v, %v; want the old weed's mount", resp, err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("Mounted waited %v for the move", d)
	}
	if _, err := f.m.Unmount(&UnmountRequest{VolumeID: "vol", TargetPath: f.target}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err == nil {
			t.Error("the move succeeded after the unmount")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the move did not end after the unmount")
	}
	if p, _ := f.state(f.target); p != nil {
		t.Error("the entry is still there")
	}
	if !isDone(old) {
		t.Error("the old weed still runs")
	}
}
