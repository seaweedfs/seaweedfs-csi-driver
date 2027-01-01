package mountmanager

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/glog"
)

// weedReplaceInterval is how often the service looks for a mount to move to
// the weed binary that --weedBinary names now. Each look moves at most one.
var weedReplaceInterval = 10 * time.Second

// weedReplaceBackoff is how long a mount whose replacement failed is left
// alone.
var weedReplaceBackoff = 10 * time.Minute

// predecessorExitTimeout bounds how long a move waits for the weed it took the
// mount from to finish exiting. weed exits as soon as it has handed the mount
// over.
var predecessorExitTimeout = 30 * time.Second

var (
	// errNoHandover is the answer for a mount whose weed does not answer on
	// its handover socket: it cannot be moved, and nothing is started for it.
	errNoHandover = errors.New("the running weed mount does not answer on its handover socket")
	// errNotReplaceable is the answer for a mount that is not to be replaced
	// now: it changed, it is gone, or its weed runs the current binary.
	errNotReplaceable = errors.New("the mount is not to be replaced")
)

// replaceKey names a process at a target, so that a new process at the target
// is not held back by the failure of an earlier one.
type replaceKey struct {
	target  string
	process *weedMountProcess
}

// handoverHelpTimeout bounds the run of `weed mount -h` that tells whether a
// weed binary has the handover.
var handoverHelpTimeout = 10 * time.Second

// replaceState is what the replacement loop remembers between its passes.
type replaceState struct {
	replaceMu      sync.Mutex
	backoff        map[replaceKey]time.Time
	noHandover     map[*weedMountProcess]bool
	lastResolveErr string
	// handoverOf is whether the last weed binary that was asked has the
	// handover.
	handoverOf   handoverAnswer
	lastProbeErr string
}

// handoverAnswer is whether the weed binary at path, as the file it was, has
// the handover.
type handoverAnswer struct {
	path string
	info os.FileInfo
	ok   bool
}

// sameBinary reports whether two file infos are of the same unchanged file:
// the file identity, the size and the modification time are compared, since a
// file that was removed can give its inode number to the next one.
func sameBinary(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// outdated reports whether the process runs another file than the one that a
// binary resolves to now: another path, or another or a changed file. A
// process without a recorded file is never outdated.
func (p *weedMountProcess) outdated(path string, info os.FileInfo) bool {
	if p.binaryInfo == nil {
		return false
	}
	return p.binary != path || !sameBinary(p.binaryInfo, info)
}

// binaryHasHandover reports whether the weed binary at path, the file that info
// describes, can take a live mount over. A weed without the handover, started
// on a live mount, mounts it anew instead: it unmounts the target and binds
// the local socket of the weed that serves it. Every weed with the handover
// names the handover socket in the help of its mount command, so that help is
// asked, once per file. A help that did not run to its end is asked again on
// the next pass. The caller holds replaceMu.
func (m *Manager) binaryHasHandover(path string, info os.FileInfo) bool {
	if a := m.handoverOf; a.path == path && a.info != nil && sameBinary(a.info, info) {
		return a.ok
	}
	ctx, cancel := context.WithTimeout(context.Background(), handoverHelpTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "mount", "-h")
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	// The help ends with a non-zero status. A run that timed out, did not
	// start or was killed by a signal tells nothing, whatever it printed.
	var exitErr *exec.ExitError
	exited := errors.As(err, &exitErr)
	if ctx.Err() != nil || (err != nil && !exited) || (exited && !exitErr.Exited()) {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		if msg := err.Error(); msg != m.lastProbeErr {
			m.lastProbeErr = msg
			glog.Warningf("asking the weed binary %s whether it has the mount handover failed: %v; asking again on the next pass", path, err)
		}
		return false
	}
	m.lastProbeErr = ""
	ok := bytes.Contains(out, []byte(".handover.sock"))
	if !ok {
		glog.Warningf("the weed binary %s has no mount handover (its mount help names no handover socket): running mounts keep their weed, new mounts start this one", path)
	}
	m.handoverOf = handoverAnswer{path: path, info: info, ok: ok}
	return ok
}

// replace moves the mount at target, which the process expected serves, to a
// new weed mount process of binary, the file that --weedBinary resolves to,
// as the caller found it with info. The caller has made sure that binary has
// the handover. The new process takes the mount over from the running one
// through the weed handover, like a process that Takeover starts, but the
// mount stays in the service's entry: the new process becomes its successor,
// and its process once it serves the mount. The locks of the mount are not
// held while the new process takes the mount over, which lasts as long as the
// old weed's flush: requests for the volume are answered meanwhile, and the
// entry's successor keeps fresh mounts and other moves of the target away.
// If the new process exits first, the old one keeps serving, and if the time
// is up the successor stays tracked, as a takeover that timed out does, and
// watchLateReplace settles it. If it exits after it took the mount over,
// before the move has settled, the move fails: nothing serves the mount.
//
// A mount whose weed does not answer on its handover socket is not asked;
// that is errNoHandover. A mount that is not to be replaced, because another
// process serves it now or it runs binary already, gives errNotReplaceable.
func (m *Manager) replace(target string, expected *weedMountProcess, binary string, info os.FileInfo) error {
	entry, successor, err := m.startSuccessor(target, expected, binary, info)
	if err != nil {
		return err
	}
	if err := waitForTakeover(successor, successor.handoverSocket); err != nil {
		select {
		case <-successor.exited:
			<-successor.done
			m.dropSuccessor(target, entry, successor)
		default:
			// Timed out. The successor stays tracked: it may be past go.
			go m.watchLateReplace(target, entry, expected, successor, lateTakeoverPollInterval, predecessorExitTimeout)
		}
		return fmt.Errorf("moving the mount of volume %s at %s to %s: %w", entry.volumeID, target, successor.binary, err)
	}
	awaitPredecessor(expected, predecessorExitTimeout)
	if err := m.settleServing(target, entry, successor); err != nil {
		return fmt.Errorf("moving the mount of volume %s at %s to %s: %w", entry.volumeID, target, successor.binary, err)
	}
	return nil
}

// awaitPredecessor waits until previous, the weed a move took the mount from,
// has finished exiting, and stops it if it has not within timeout of the
// successor serving the mount. A weed that has handed its mount over leaves it
// alone when it is stopped: its interrupt handlers skip the unmount then. The
// exit handling of previous unmounts the target if it finds nobody serving it.
// The successor becomes the entry's process only after that has run: an
// Unmount could then stop the successor and a Mount start a fresh weed at the
// target, which that handling would detach. The replacement loop, which moves
// one mount at a time, waits meanwhile.
func awaitPredecessor(previous *weedMountProcess, timeout time.Duration) {
	select {
	case <-previous.done:
		return
	case <-time.After(timeout):
	}
	glog.Warningf("weed mount (pid: %d) has not exited %v after its successor took the mount at %s over; stopping it", previous.cmd.Process.Pid, timeout, previous.target)
	if err := previous.stop(weedQuickStopTimeout); err != nil {
		glog.Warningf("stopping weed mount (pid: %d): %v", previous.cmd.Process.Pid, err)
	}
}

// startSuccessor starts the successor of the mount at target for replace,
// under the locks of the mount, once it has checked that the move is still
// wanted, and records it in the entry.
func (m *Manager) startSuccessor(target string, expected *weedMountProcess, binary string, info os.FileInfo) (*mountEntry, *weedMountProcess, error) {
	entry := m.getMount(target)
	if entry == nil {
		return nil, nil, fmt.Errorf("nothing is mounted at %s: %w", target, errNotReplaceable)
	}
	volumeLock := m.volumeLocks.get(entry.volumeID)
	volumeLock.Lock()
	defer volumeLock.Unlock()
	targetLock := m.targetLocks.get(target)
	targetLock.Lock()
	defer targetLock.Unlock()

	process := entry.process
	if m.getMount(target) != entry || process != expected {
		return nil, nil, fmt.Errorf("the mount at %s changed: %w", target, errNotReplaceable)
	}
	select {
	case <-process.exited:
		return nil, nil, fmt.Errorf("the weed mount at %s has exited: %w", target, errNotReplaceable)
	default:
	}
	if process.takingOver.Load() || liveSuccessor(entry) != nil {
		return nil, nil, fmt.Errorf("the mount at %s is being taken over: %w", target, errNotReplaceable)
	}
	if !process.outdated(binary, info) {
		return nil, nil, fmt.Errorf("the weed mount at %s runs %s: %w", target, process.binary, errNotReplaceable)
	}
	// The weed of the entry must be the one that answers. A weed that another
	// mount service started for a takeover listens on the socket once it has
	// taken the mount over, while the weed of the entry may still be exiting:
	// a successor would take the mount from that weed.
	listener, err := handoverListenerPid(process.handoverSocket)
	if err != nil {
		return nil, nil, fmt.Errorf("volume %s at %s: %w", entry.volumeID, target, errNoHandover)
	}
	if listener != process.cmd.Process.Pid {
		return nil, nil, fmt.Errorf("another process than the weed mount (pid: %d) answers on the handover socket of the mount at %s: %w", process.cmd.Process.Pid, target, errNoHandover)
	}

	// The file that was checked is the one that is started, even if the link
	// has moved on since. If another file has taken its path, that one is
	// checked on a later pass.
	if now, err := os.Stat(binary); err != nil || !sameBinary(now, info) {
		return nil, nil, fmt.Errorf("the weed binary %s changed since it was checked: %w", binary, errNotReplaceable)
	}
	successor, err := m.start(func() (*weedMountProcess, error) {
		return spawnWeedMount(m.weedBinary, binary, entry.args, target, entry.volumeID, entry.localSocket, true)
	}, func(successor *weedMountProcess) { entry.successor = successor })
	if err != nil {
		return nil, nil, err
	}
	return entry, successor, nil
}

// promote makes the successor of entry its process, now that it serves the
// mount. The caller holds the volume lock and the target lock of the entry,
// and m.mu.
func (m *Manager) promote(target string, entry *mountEntry, successor *weedMountProcess) {
	previous := entry.process
	entry.process, entry.successor = successor, nil
	successor.takingOver.Store(false)
	go m.watchProcessExit(target, entry, successor)
	glog.Infof("weed mount process (pid: %d, %s) took over the mount of volume %s at %s from pid %d (%s)",
		successor.cmd.Process.Pid, successor.binary, entry.volumeID, target, previous.cmd.Process.Pid, previous.binary)
}

// promoteServing makes successor the process of the entry, after the exit of
// previous, its process, once successor has been found listening on the
// handover socket. That was asked without m.mu: a successor that has exited
// since leaves nothing to serve the mount, and the entry ends. The caller holds
// the volume lock and the target lock of the entry, and not m.mu.
func (m *Manager) promoteServing(target string, entry *mountEntry, previous, successor *weedMountProcess) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mounts[target] != entry || entry.process != previous || entry.successor != successor {
		return
	}
	select {
	case <-successor.exited:
		entry.successor = nil
		delete(m.mounts, target)
		glog.Warningf("weed mount process (pid: %d) that took the mount of volume %s at %s over exited before it became its process; removed the mount entry",
			successor.cmd.Process.Pid, entry.volumeID, target)
	default:
		m.promote(target, entry, successor)
	}
}

// settleServing makes the successor the entry's process now that it has taken
// the mount over, unless the exit of the old process has done that already. An
// old process that has not finished exiting is left to its exit handling
// (watchProcessExit), which promotes the successor once it has run. If the
// successor has exited since, nothing serves the mount and the move fails: the
// exit of the old process ends the entry, or this does if that has run
// already; until then Mount and Mounted answer that a takeover is in progress.
func (m *Manager) settleServing(target string, entry *mountEntry, successor *weedMountProcess) error {
	volumeLock := m.volumeLocks.get(entry.volumeID)
	volumeLock.Lock()
	defer volumeLock.Unlock()
	targetLock := m.targetLocks.get(target)
	targetLock.Lock()
	defer targetLock.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	current := m.mounts[target] == entry
	select {
	case <-successor.exited:
		if current && entry.successor == successor {
			select {
			case <-entry.process.done:
				entry.successor = nil
				delete(m.mounts, target)
			default:
			}
		}
		return fmt.Errorf("weed mount process (pid: %d) that took the mount at %s over has exited", successor.cmd.Process.Pid, target)
	default:
	}
	if current && entry.process == successor {
		return nil
	}
	if !current || entry.successor != successor {
		return fmt.Errorf("the mount at %s was unmounted or replaced while it moved", target)
	}
	select {
	case <-entry.process.done:
		m.promote(target, entry, successor)
	default:
		glog.Warningf("weed mount (pid: %d) that the mount at %s moved from has not exited; its successor (pid: %d) serves the mount and becomes its process when it does",
			entry.process.cmd.Process.Pid, target, successor.cmd.Process.Pid)
	}
	return nil
}

// dropSuccessor forgets a successor that exited before it took the mount
// over. If the old process has exited too, nothing serves the mount, and the
// exit handling of the old process left the entry to this.
func (m *Manager) dropSuccessor(target string, entry *mountEntry, successor *weedMountProcess) {
	volumeLock := m.volumeLocks.get(entry.volumeID)
	volumeLock.Lock()
	defer volumeLock.Unlock()
	targetLock := m.targetLocks.get(target)
	targetLock.Lock()
	defer targetLock.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mounts[target] != entry || entry.successor != successor {
		return
	}
	entry.successor = nil
	glog.Warningf("weed mount process (pid: %d) exited before it took the mount at %s over", successor.cmd.Process.Pid, target)
	select {
	case <-entry.process.done:
		delete(m.mounts, target)
	default:
	}
}

// watchLateReplace settles a successor whose takeover timed out: it becomes
// the entry's process once it serves the handover socket and previous has
// exited, and it is dropped once it has exited. It stops when the entry no
// longer has it as successor. It gets the interval and the exit timeout from
// its caller: it can outlive the request, and tests set the package variables.
func (m *Manager) watchLateReplace(target string, entry *mountEntry, previous, successor *weedMountProcess, interval, exitTimeout time.Duration) {
	pid := successor.cmd.Process.Pid
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-successor.exited:
			<-successor.done
			m.dropSuccessor(target, entry, successor)
			return
		case <-ticker.C:
		}
		if listener, err := handoverListenerPid(successor.handoverSocket); err == nil && listener == pid {
			awaitPredecessor(previous, exitTimeout)
			if err := m.settleServing(target, entry, successor); err != nil {
				glog.Warningf("moving the mount of volume %s at %s to %s: %v", entry.volumeID, target, successor.binary, err)
			}
			return
		}
		m.mu.Lock()
		wanted := m.mounts[target] == entry && entry.successor == successor
		m.mu.Unlock()
		if !wanted {
			return
		}
	}
}

// RunWeedReplacement moves the mounts of the service to the weed binary that
// --weedBinary names, as that file changes: every weedReplaceInterval it
// replaces one mount that runs another file, until ctx ends. With a binary
// that never changes it does nothing.
func (m *Manager) RunWeedReplacement(ctx context.Context) {
	ticker := time.NewTicker(weedReplaceInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if target, err := m.replaceOne(); err != nil && target != "" {
			glog.Warningf("moving the mount at %s to another weed binary failed: %v; trying again in %v", target, err, weedReplaceBackoff)
		}
	}
}

// replaceOne is one pass of RunWeedReplacement. It replaces at most one mount,
// the first by target path that runs another file than the one the weed binary
// resolves to now, is alive and not being taken over, and whose weed answers
// on its handover socket, and only if the file the weed binary resolves to has
// the handover. It returns the target it tried, and the error if that failed;
// the target is then left alone for weedReplaceBackoff. An unresolvable binary
// is logged once per message and gives an error without a target.
func (m *Manager) replaceOne() (string, error) {
	binary, info, err := resolveWeedBinary(m.weedBinary)
	m.replaceMu.Lock()
	defer m.replaceMu.Unlock()
	if err != nil {
		if msg := err.Error(); msg != m.lastResolveErr {
			m.lastResolveErr = msg
			glog.Warningf("the weed binary %s cannot be resolved, mounts keep their weed: %v", m.weedBinary, err)
		}
		return "", err
	}
	m.lastResolveErr = ""

	type candidate struct {
		target  string
		process *weedMountProcess
	}
	var candidates []candidate
	live := make(map[replaceKey]bool)
	m.mu.Lock()
	for target, entry := range m.mounts {
		live[replaceKey{target, entry.process}] = true
		if liveSuccessor(entry) != nil || entry.process.takingOver.Load() {
			continue
		}
		select {
		case <-entry.process.exited:
			continue
		default:
		}
		candidates = append(candidates, candidate{target, entry.process})
	}
	m.mu.Unlock()
	slices.SortFunc(candidates, func(a, b candidate) int { return strings.Compare(a.target, b.target) })

	// Forget what belongs to processes that are gone.
	now := time.Now()
	for key, until := range m.backoff {
		if !live[key] || now.After(until) {
			delete(m.backoff, key)
		}
	}
	for process := range m.noHandover {
		if !slices.ContainsFunc(candidates, func(c candidate) bool { return c.process == process }) {
			delete(m.noHandover, process)
		}
	}

	asked := false
	for _, c := range candidates {
		key := replaceKey{c.target, c.process}
		if _, held := m.backoff[key]; held || !c.process.outdated(binary, info) {
			continue
		}
		// The new weed is asked once a mount is to move to it.
		if !asked {
			asked = true
			if !m.binaryHasHandover(binary, info) {
				return "", nil
			}
		}
		if !answersHandover(c.process.handoverSocket) {
			m.logNoHandover(c.process)
			continue
		}
		err := m.replace(c.target, c.process, binary, info)
		switch {
		case err == nil:
			return c.target, nil
		case errors.Is(err, errNotReplaceable):
			continue
		case errors.Is(err, errNoHandover):
			m.logNoHandover(c.process)
			continue
		}
		if m.backoff == nil {
			m.backoff = make(map[replaceKey]time.Time)
		}
		// From the failure on: a takeover can take minutes to fail.
		m.backoff[key] = time.Now().Add(weedReplaceBackoff)
		return c.target, err
	}
	return "", nil
}

// logNoHandover logs once per process that a mount keeps its weed because the
// weed has no handover. The caller holds replaceMu.
func (m *Manager) logNoHandover(process *weedMountProcess) {
	if m.noHandover[process] {
		return
	}
	if m.noHandover == nil {
		m.noHandover = make(map[*weedMountProcess]bool)
	}
	m.noHandover[process] = true
	glog.Warningf("the weed mount at %s (%s) does not answer on its handover socket and keeps its weed", process.target, process.binary)
}
