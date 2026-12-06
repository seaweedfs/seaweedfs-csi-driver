package mountmanager

import (
	"context"
	"errors"
	"fmt"
	"os"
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

// replaceState is what the replacement loop remembers between its passes.
type replaceState struct {
	replaceMu      sync.Mutex
	backoff        map[replaceKey]time.Time
	noHandover     map[*weedMountProcess]bool
	lastResolveErr string
}

// outdated reports whether the process runs another file than the one that a
// binary resolves to now. The path, the file identity, the size and the
// modification time are all compared: a file that was removed can give its
// inode number to the next one. A process without a recorded file is never
// outdated.
func (p *weedMountProcess) outdated(path string, info os.FileInfo) bool {
	if p.binaryInfo == nil {
		return false
	}
	return p.binary != path || !os.SameFile(p.binaryInfo, info) ||
		p.binaryInfo.Size() != info.Size() || !p.binaryInfo.ModTime().Equal(info.ModTime())
}

// replace moves the mount at target to a new weed mount process of the binary
// that --weedBinary names now. The new process takes the mount over from the
// running one through the weed handover, like a process that Takeover starts,
// but the mount stays in the service's entry: the new process becomes its
// successor, and its process once the takeover has succeeded. If the new
// process exits first, the old one keeps serving, and if the time is up the
// successor stays tracked, as a takeover that timed out does, and
// watchLateReplace settles it.
//
// A mount whose weed does not answer on its handover socket is not asked;
// that is errNoHandover. A mount that is not to be replaced, because it
// changed since the caller looked or runs the current binary, gives
// errNotReplaceable.
func (m *Manager) replace(target string) error {
	entry := m.getMount(target)
	if entry == nil {
		return fmt.Errorf("nothing is mounted at %s: %w", target, errNotReplaceable)
	}
	volumeLock := m.volumeLocks.get(entry.volumeID)
	volumeLock.Lock()
	defer volumeLock.Unlock()
	targetLock := m.targetLocks.get(target)
	targetLock.Lock()
	defer targetLock.Unlock()

	process := entry.process
	if m.getMount(target) != entry {
		return fmt.Errorf("the mount at %s changed: %w", target, errNotReplaceable)
	}
	select {
	case <-process.exited:
		return fmt.Errorf("the weed mount at %s has exited: %w", target, errNotReplaceable)
	default:
	}
	if process.takingOver.Load() || liveSuccessor(entry) != nil {
		return fmt.Errorf("the mount at %s is being taken over: %w", target, errNotReplaceable)
	}
	binary, info, err := resolveWeedBinary(m.weedBinary)
	if err != nil {
		return fmt.Errorf("resolving the weed binary: %w", err)
	}
	if !process.outdated(binary, info) {
		return fmt.Errorf("the weed mount at %s runs %s: %w", target, process.binary, errNotReplaceable)
	}
	if !answersHandover(process.handoverSocket) {
		return fmt.Errorf("volume %s at %s: %w", entry.volumeID, target, errNoHandover)
	}

	successor, err := spawnWeedMount(m.weedBinary, entry.args, target, entry.volumeID, entry.localSocket, true)
	if err != nil {
		return err
	}
	m.mu.Lock()
	entry.successor = successor
	m.mu.Unlock()

	handoverSocket := HandoverSocketPath(entry.localSocket)
	if err := waitForTakeover(successor, handoverSocket); err != nil {
		select {
		case <-successor.exited:
			<-successor.done
			m.mu.Lock()
			entry.successor = nil
			m.mu.Unlock()
		default:
			// Timed out. The successor stays tracked: it may be past go.
			go m.watchLateReplace(target, entry, successor, lateTakeoverPollInterval)
		}
		return fmt.Errorf("moving the mount of volume %s at %s to %s: %w", entry.volumeID, target, successor.binary, err)
	}
	m.mu.Lock()
	m.promote(target, entry, successor)
	m.mu.Unlock()
	return nil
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

// watchLateReplace settles a successor whose takeover timed out: it becomes
// the entry's process once it serves the handover socket, and it is dropped
// once it has exited. It stops when the entry no longer has it as successor.
// It gets the interval from its caller: it can outlive the request, and a test
// sets the package variable.
func (m *Manager) watchLateReplace(target string, entry *mountEntry, successor *weedMountProcess, interval time.Duration) {
	pid := successor.cmd.Process.Pid
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		var exited bool
		select {
		case <-successor.exited:
			exited = true
		case <-ticker.C:
		}
		if !exited {
			if listener, err := handoverListenerPid(successor.handoverSocket); err != nil || listener != pid {
				m.mu.Lock()
				wanted := m.mounts[target] == entry && entry.successor == successor
				m.mu.Unlock()
				if !wanted {
					return
				}
				continue
			}
		}
		volumeLock := m.volumeLocks.get(entry.volumeID)
		volumeLock.Lock()
		targetLock := m.targetLocks.get(target)
		targetLock.Lock()
		m.mu.Lock()
		if m.mounts[target] == entry && entry.successor == successor {
			if exited {
				entry.successor = nil
				glog.Warningf("weed mount process (pid: %d) exited before it took the mount at %s over", pid, target)
				// If the process has exited too, nothing serves the mount, and
				// the exit handling of the process left the entry to this one.
				select {
				case <-entry.process.done:
					delete(m.mounts, target)
				default:
				}
			} else {
				m.promote(target, entry, successor)
			}
		}
		m.mu.Unlock()
		targetLock.Unlock()
		volumeLock.Unlock()
		return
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
// on its handover socket. It returns the target it tried, and the error if
// that failed; the target is then left alone for weedReplaceBackoff. An
// unresolvable binary is logged once per message and gives an error without a
// target.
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

	for _, c := range candidates {
		key := replaceKey{c.target, c.process}
		if _, held := m.backoff[key]; held || !c.process.outdated(binary, info) {
			continue
		}
		if !answersHandover(c.process.handoverSocket) {
			m.logNoHandover(c.process)
			continue
		}
		err := m.replace(c.target)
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
		m.backoff[key] = now.Add(weedReplaceBackoff)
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
