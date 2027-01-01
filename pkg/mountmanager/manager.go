package mountmanager

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/glog"
	"k8s.io/mount-utils"
)

var kubeMounter = mount.New("")

var lazyUnmount = LazyUnmount

var startWeedMount = startWeedMountProcess

// statfsFn checks that the FUSE connection behind a path still answers.
var statfsFn = func(path string) error {
	var st syscall.Statfs_t
	return syscall.Statfs(path, &st)
}

// statfsTimeout bounds the statfs that tells a mount served by another weed
// mount process from a dead one when a weed mount process has exited.
var statfsTimeout = 2 * time.Second

var errStopping = errors.New("the mount service is stopping")

// Manager owns weed mount processes and exposes helpers to start and stop them.
//
// Mounts are keyed by target path, so a volume can be mounted at several
// targets at once, each by its own weed mount process. Operations on one
// volume are serialized, and so are operations on one target; the volume
// lock is always taken before the target lock. A mount can move to another
// weed binary in place; see replace.
type Manager struct {
	weedBinary string

	// mu guards mounts and the process and successor of every entry. Those
	// two change only while the volume lock and the target lock of the entry
	// are held as well, and mu is always taken after them.
	mu          sync.Mutex
	mounts      map[string]*mountEntry // keyed by the cleaned target path
	stopping    bool                   // set by StopAll, with mu held
	starting    sync.WaitGroup         // the starts that StopAll waits for; added to with mu held
	volumeLocks *keyMutex
	targetLocks *keyMutex

	replaceState
}

// Config configures a Manager instance.
type Config struct {
	WeedBinary string
}

// NewManager returns a Manager ready to accept mount requests.
func NewManager(cfg Config) *Manager {
	binary := cfg.WeedBinary
	if binary == "" {
		binary = DefaultWeedBinary
	}
	return &Manager{
		weedBinary:  binary,
		mounts:      make(map[string]*mountEntry),
		volumeLocks: newKeyMutex(),
		targetLocks: newKeyMutex(),
	}
}

// Mount starts a weed mount process using the provided request. Mounting a
// volume again at the target where it is mounted is a no-op. A volume can
// also be mounted at other targets, but each of its mounts needs its own
// local socket and cache directory.
func (m *Manager) Mount(req *MountRequest) (*MountResponse, error) {
	if req == nil {
		return nil, errors.New("mount request is nil")
	}
	if err := validateMountRequest(req); err != nil {
		return nil, err
	}
	target := filepath.Clean(req.TargetPath)

	volumeLock := m.volumeLocks.get(req.VolumeID)
	volumeLock.Lock()
	defer volumeLock.Unlock()
	targetLock := m.targetLocks.get(target)
	targetLock.Lock()
	defer targetLock.Unlock()

	if entry := m.getMount(target); entry != nil {
		// If the previous weed mount process has died, the entry is
		// stale and the FUSE mount is dead. Tear down the stale entry
		// so we can start a fresh process; otherwise we would falsely
		// report "already mounted" and a CSI-driver recovery would
		// silently bind-mount onto a dead path. See seaweedfs/seaweedfs-csi-driver#261.
		select {
		case <-entry.process.exited:
			// A live successor serves the mount, or is about to: the
			// entry is not stale, and a fresh mount would unmount it.
			if s := liveSuccessor(entry); s != nil {
				return nil, errTakeoverInProgress(target, s)
			}
			glog.Warningf("volume %s previous weed mount process at %s has exited; replacing stale entry with a fresh mount", entry.volumeID, target)
			// Wait for wait()'s post-exit cleanup (FUSE unmount) to finish
			// so ensureTargetClean below sees a quiescent path.
			<-entry.process.done
			m.removeMount(target, entry)
		default:
			if entry.volumeID != req.VolumeID {
				return nil, fmt.Errorf("target %s is already mounted by volume %s", target, entry.volumeID)
			}
			if entry.process.takingOver.Load() {
				return nil, errTakeoverInProgress(target, entry.process)
			}
			// A successor that exited during a move may have taken the mount
			// over first, and then nothing serves it until the exit of the old
			// weed settles the entry.
			if entry.successor != nil && liveSuccessor(entry) == nil {
				return nil, errTakeoverInProgress(target, entry.process)
			}
			glog.Infof("volume %s already mounted at %s", req.VolumeID, target)
			return &MountResponse{LocalSocket: entry.localSocket}, nil
		}
	}

	if err := m.reclaimResources(req); err != nil {
		return nil, err
	}

	var entry *mountEntry
	_, err := m.start(func() (_ *weedMountProcess, err error) {
		if entry, err = m.startMount(req, target); err != nil {
			return nil, err
		}
		return entry.process, nil
	}, func(*weedMountProcess) { m.mounts[target] = entry })
	if err != nil {
		return nil, err
	}

	// Proactively clear the entry once the weed mount process exits,
	// even if Unmount is never called. Without this, a process that
	// crashes on its own (e.g. backend errors) leaves a stale entry
	// that fools later Mount calls into reporting success without
	// starting a new process.
	go m.watchProcessExit(target, entry, entry.process)

	glog.Infof("started weed mount process for volume %s at %s", req.VolumeID, target)
	return &MountResponse{LocalSocket: entry.localSocket}, nil
}

// reclaimResources makes sure that no running mount of this service uses the
// local socket or the cache directory of req. A second weed mount would take
// the socket over from the first one, and unmounting either of them removes
// the shared cache directory. Entries whose process has already exited are
// dropped, as Mount does with a stale entry at its own target, unless a live
// successor of the process serves the mount. The caller
// holds the volume lock of req, so the check is atomic against the volume's
// own mounts; different volumes do not share these paths, because the node
// plugin derives both from the volume ID.
func (m *Manager) reclaimResources(req *MountRequest) error {
	socket := filepath.Clean(req.LocalSocket)
	cacheDir := filepath.Clean(req.CacheDir)

	type staleMount struct {
		target string
		entry  *mountEntry
	}
	var stale []staleMount

	m.mu.Lock()
	for target, entry := range m.mounts {
		var resource string
		switch {
		case filepath.Clean(entry.localSocket) == socket:
			resource = "local socket " + socket
		case filepath.Clean(entry.cacheDir) == cacheDir:
			resource = "cache dir " + cacheDir
		default:
			continue
		}
		select {
		case <-entry.process.exited:
			if liveSuccessor(entry) == nil {
				stale = append(stale, staleMount{target: target, entry: entry})
				continue
			}
			m.mu.Unlock()
			return fmt.Errorf("volume %s mounted at %s already uses %s; each mount needs its own local socket and cache dir", entry.volumeID, target, resource)
		default:
			m.mu.Unlock()
			return fmt.Errorf("volume %s mounted at %s already uses %s; each mount needs its own local socket and cache dir", entry.volumeID, target, resource)
		}
	}
	m.mu.Unlock()

	for _, s := range stale {
		glog.Warningf("volume %s previous weed mount process at %s has exited; dropping its entry to reuse its local socket and cache dir", s.entry.volumeID, s.target)
		<-s.entry.process.done
		m.removeMount(s.target, s.entry)
	}
	return nil
}

// watchProcessExit settles the entry at target once process, which was its
// process, has finished exiting. If the entry has a live successor, process
// handed the mount over, and the successor listens on the handover socket, the
// successor becomes the entry's process; without a live successor the entry
// is removed. It takes the locks that change an entry's process, so
// it acts on a consistent entry, and it is safe to run concurrently with
// Unmount: if Unmount has removed the entry, replaced it with a fresh mount, or
// a replacement has moved the mount to another process, the identity checks
// leave the new state alone.
func (m *Manager) watchProcessExit(target string, entry *mountEntry, process *weedMountProcess) {
	<-process.done
	volumeLock := m.volumeLocks.get(entry.volumeID)
	volumeLock.Lock()
	defer volumeLock.Unlock()
	targetLock := m.targetLocks.get(target)
	targetLock.Lock()
	defer targetLock.Unlock()

	m.mu.Lock()
	if m.mounts[target] != entry || entry.process != process {
		m.mu.Unlock()
		return
	}
	if s := liveSuccessor(entry); s != nil {
		m.mu.Unlock()
		// The successor becomes the process once it listens on the handover
		// socket: a process judged to have handed the mount over by a statfs
		// that timed out may not have. Otherwise the move settles it, or
		// dropSuccessor ends the entry once it exits. The socket is asked
		// without m.mu, which every request takes.
		if process.handedOver && servesHandover(s) {
			m.promoteServing(target, entry, process, s)
		}
		return
	}
	delete(m.mounts, target)
	m.mu.Unlock()
	glog.Infof("removed mount entry for volume %s at %s after weed mount process exited", entry.volumeID, target)
}

// Unmount terminates the weed mount process at the requested target. A
// request without a target, as older clients send, stops the volume's only
// mount and fails if the volume is mounted at several targets.
func (m *Manager) Unmount(req *UnmountRequest) (*UnmountResponse, error) {
	if req == nil {
		return nil, errors.New("unmount request is nil")
	}
	if req.VolumeID == "" {
		return nil, errors.New("volumeId is required")
	}

	volumeLock := m.volumeLocks.get(req.VolumeID)
	volumeLock.Lock()
	defer volumeLock.Unlock()

	target := req.TargetPath
	if target == "" {
		targets := m.targetsOf(req.VolumeID)
		switch len(targets) {
		case 0:
			glog.Infof("volume %s not mounted", req.VolumeID)
			return &UnmountResponse{}, nil
		case 1:
			target = targets[0]
		default:
			return nil, fmt.Errorf("volume %s is mounted at %s; the unmount request must name the targetPath", req.VolumeID, strings.Join(targets, ", "))
		}
	}
	target = filepath.Clean(target)

	targetLock := m.targetLocks.get(target)
	targetLock.Lock()
	defer targetLock.Unlock()

	// Use getMount first to check if mounted, only remove from state after cleanup succeeds
	entry := m.getMount(target)
	if entry == nil {
		glog.Infof("volume %s not mounted at %s", req.VolumeID, target)
		return &UnmountResponse{}, nil
	}
	if entry.volumeID != req.VolumeID {
		if req.TargetPath == "" {
			// The volume's only mount was at target and has been replaced
			// since targetsOf ran; nothing of the volume is left to stop.
			glog.Infof("volume %s not mounted", req.VolumeID)
			return &UnmountResponse{}, nil
		}
		return nil, fmt.Errorf("target %s is mounted by volume %s, not %s", target, entry.volumeID, req.VolumeID)
	}

	if err := stopWeeds(target, entry.process, entry.successor); err != nil {
		return nil, err
	}

	// Remove cache dir only after process has been successfully stopped
	if err := os.RemoveAll(entry.cacheDir); err != nil {
		glog.Warningf("failed to remove cache dir %s for volume %s: %v", entry.cacheDir, req.VolumeID, err)
	}

	// Only remove from state after all cleanup operations succeeded
	m.removeMount(target, entry)

	glog.Infof("stopped weed mount process for volume %s at %s", req.VolumeID, target)
	return &UnmountResponse{}, nil
}

// stopWeeds stops the process that serves the mount at target, and successor,
// the one that is taking the mount over from it, if there is one.
func stopWeeds(target string, process, successor *weedMountProcess) error {
	// A successor goes first. It is marked as taking the mount over, so it
	// stops without unmounting, even if the process has handed the mount over
	// to it by now.
	// If it does not stop, the process still gets its time to flush.
	var successorErr error
	if successor != nil {
		successorErr = successor.stop(weedStopTimeout)
	}

	// Note: We don't explicitly unmount here because weedMountProcess.wait()
	// handles the unmount when the process terminates (either gracefully or forcefully).
	// This centralizes unmount logic and avoids potential race conditions.
	if err := errors.Join(successorErr, process.stop(weedStopTimeout)); err != nil {
		return err
	}
	// A process that handed the mount over to its successor left the target
	// to it, and the successor left it alone. Unless a weed of another service
	// took the mount over and answers for it, nobody serves it now.
	if successor != nil && process.handedOver && !answersHandover(process.handoverSocket) {
		unmountAfterExit(target)
	}
	return nil
}

// start starts a weed mount process with spawn and records it with record, which
// runs with m.mu held. Once StopAll has begun nothing is started any more, and a
// process whose start was under way is stopped instead of recorded. StopAll
// waits for that: the process may have taken a mount over and hold writes.
func (m *Manager) start(spawn func() (*weedMountProcess, error), record func(*weedMountProcess)) (*weedMountProcess, error) {
	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return nil, errStopping
	}
	m.starting.Add(1)
	m.mu.Unlock()
	defer m.starting.Done()

	process, err := spawn()
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	stopping := m.stopping
	if !stopping {
		record(process)
	}
	m.mu.Unlock()
	if !stopping {
		return process, nil
	}
	if err := process.stop(weedStopTimeout); err != nil {
		glog.Warningf("stopping the weed mount (pid: %d) at %s: %v", process.cmd.Process.Pid, process.target, err)
	}
	return nil, errStopping
}

// StopAll stops every weed mount process of the service and returns once they
// have exited. The processes end with the service, and one that is killed loses
// what it has not uploaded yet. All of them are stopped at the same time: the
// volume locks are not taken, as they would let the mounts of one volume wait
// for each other, and all of them for a takeover. The cache directories stay for
// the service that comes next and mounts the volumes again.
func (m *Manager) StopAll() {
	var wg sync.WaitGroup
	m.mu.Lock()
	m.stopping = true
	for target, entry := range m.mounts {
		volumeID, process, successor := entry.volumeID, entry.process, entry.successor
		wg.Go(func() {
			if err := stopWeeds(target, process, successor); err != nil {
				glog.Errorf("stopping the mount of volume %s at %s: %v", volumeID, target, err)
			}
		})
	}
	m.mu.Unlock()
	wg.Wait()
	m.starting.Wait()
}

// Mounted reports whether this service runs a weed mount process for the
// volume at the target. With it a node plugin can tell the mounts of its
// mount service from those of another mount service on the node. Like Mount
// and Unmount it waits for a running operation on the volume.
func (m *Manager) Mounted(req *MountedRequest) (*MountedResponse, error) {
	if req == nil {
		return nil, errors.New("mounted request is nil")
	}
	if req.VolumeID == "" {
		return nil, errors.New("volumeId is required")
	}
	if req.TargetPath == "" {
		return nil, errors.New("targetPath is required")
	}

	volumeLock := m.volumeLocks.get(req.VolumeID)
	volumeLock.Lock()
	defer volumeLock.Unlock()

	entry := m.getMount(filepath.Clean(req.TargetPath))
	if entry == nil || entry.volumeID != req.VolumeID {
		return &MountedResponse{}, nil
	}
	select {
	case <-entry.process.exited:
		// A live successor is taking the mount over: once it serves the
		// mount, it becomes the entry's process.
		if liveSuccessor(entry) != nil {
			return &MountedResponse{TakingOver: true}, nil
		}
		return &MountedResponse{}, nil
	default:
		// A process that is still taking over does not serve the mount
		// yet: the process it takes it from may still do.
		if entry.process.takingOver.Load() {
			return &MountedResponse{TakingOver: true}, nil
		}
		// A successor that exited during a move may have taken the mount over
		// first; the exit of the old weed settles the entry.
		if entry.successor != nil && liveSuccessor(entry) == nil {
			return &MountedResponse{TakingOver: true}, nil
		}
		return &MountedResponse{Mounted: true}, nil
	}
}

// List returns the mounts the service holds: those of its weed mount processes
// that are alive, a process still taking a mount over included, since the
// service holds it either way once that ends, and those whose process has
// exited but whose successor is alive. It also names the weed binary
// each of them runs and the one a new mount would run.
func (m *Manager) List(*ListRequest) (*ListResponse, error) {
	resp := &ListResponse{Mounts: []ListedMount{}}
	if binary, _, err := resolveWeedBinary(m.weedBinary); err == nil {
		resp.WeedBinary = binary
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for target, entry := range m.mounts {
		listed := ListedMount{VolumeID: entry.volumeID, TargetPath: target, WeedBinary: entry.process.binary}
		// The successor is looked at after the process: one that exited
		// before the process did is not reported.
		select {
		case <-entry.process.exited:
			successor := liveSuccessor(entry)
			if successor == nil {
				continue
			}
			listed.WeedBinary, listed.Replacing = successor.binary, true
		default:
			listed.Replacing = liveSuccessor(entry) != nil
		}
		resp.Mounts = append(resp.Mounts, listed)
	}
	slices.SortFunc(resp.Mounts, func(a, b ListedMount) int { return strings.Compare(a.TargetPath, b.TargetPath) })
	return resp, nil
}

// errTakeoverInProgress is the answer to a request for a target that a
// process of the service is still taking over.
func errTakeoverInProgress(target string, process *weedMountProcess) error {
	return fmt.Errorf("a takeover of %s (weed mount pid %d) is still in progress", target, process.cmd.Process.Pid)
}

// liveSuccessor returns the successor of the entry if its process is alive.
// The caller holds the volume lock of the entry or mu: the successor changes
// only with both held.
func liveSuccessor(entry *mountEntry) *weedMountProcess {
	s := entry.successor
	if s == nil {
		return nil
	}
	select {
	case <-s.exited:
		return nil
	default:
		return s
	}
}

func (m *Manager) getMount(target string) *mountEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mounts[target]
}

// targetsOf returns the sorted targets at which volumeID is mounted.
func (m *Manager) targetsOf(volumeID string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var targets []string
	for target, entry := range m.mounts {
		if entry.volumeID == volumeID {
			targets = append(targets, target)
		}
	}
	slices.Sort(targets)
	return targets
}

// removeMount drops the entry at target if it is still the given entry, and
// reports whether it did.
func (m *Manager) removeMount(target string, entry *mountEntry) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mounts[target] != entry {
		return false
	}
	delete(m.mounts, target)
	// Intentionally do NOT delete the per-volume or per-target locks
	// here. If a caller is still holding a lock from m.volumeLocks.get or
	// m.targetLocks.get, deleting it would let a concurrent caller receive
	// a brand-new lock from the next get() and enter the critical section
	// in parallel — splitting Mount/Unmount serialization for the same
	// volume or target. The lock maps grow by one small entry per volume and
	// per target ever requested, which is negligible for the manager's
	// lifetime.
	return true
}

func (m *Manager) startMount(req *MountRequest, target string) (*mountEntry, error) {
	if err := ensureTargetClean(target); err != nil {
		return nil, err
	}

	cacheDir := req.CacheDir
	if cacheDir == "" {
		return nil, errors.New("cacheDir is required")
	}
	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		return nil, fmt.Errorf("creating cache dir: %w", err)
	}

	localSocket := req.LocalSocket
	if localSocket == "" {
		return nil, errors.New("localSocket is required")
	}

	args := req.MountArgs
	if len(args) == 0 {
		return nil, errors.New("mountArgs is required")
	}

	process, err := startWeedMount(m.weedBinary, args, target, req.VolumeID, req.LocalSocket)
	if err != nil {
		return nil, err
	}

	return &mountEntry{
		volumeID:    req.VolumeID,
		targetPath:  target,
		cacheDir:    cacheDir,
		localSocket: localSocket,
		args:        slices.Clone(args),
		process:     process,
	}, nil
}

func ensureTargetClean(targetPath string) error {
	// Use IsLikelyNotMountPoint instead of deprecated IsMountPoint
	notMnt, err := kubeMounter.IsLikelyNotMountPoint(targetPath)
	if err != nil {
		if os.IsNotExist(err) {
			// Path does not exist, which is a clean state. Directory will be created below.
		} else if mount.IsCorruptedMnt(err) {
			glog.Warningf("Target path %s is a corrupted mount, attempting to unmount", targetPath)
			if unmountErr := kubeMounter.Unmount(targetPath); unmountErr != nil {
				glog.Warningf("unmount corrupted mount %s failed: %v; trying lazy unmount", targetPath, unmountErr)
				if lazyErr := lazyUnmount(targetPath); lazyErr != nil {
					return fmt.Errorf("failed to unmount corrupted mount %s: regular unmount: %v; lazy unmount: %w", targetPath, unmountErr, lazyErr)
				}
			}
		} else {
			return err
		}
	} else if !notMnt {
		glog.Infof("Target path %s is an existing mount, attempting to unmount", targetPath)
		if unmountErr := kubeMounter.Unmount(targetPath); unmountErr != nil {
			return fmt.Errorf("failed to unmount existing mount %s: %w", targetPath, unmountErr)
		}
	}

	// Ensure the path exists and is a directory.
	return os.MkdirAll(targetPath, 0755)
}

func validateMountRequest(req *MountRequest) error {
	if req.VolumeID == "" {
		return errors.New("volumeId is required")
	}
	if req.TargetPath == "" {
		return errors.New("targetPath is required")
	}
	if req.CacheDir == "" {
		return errors.New("cacheDir is required")
	}
	if req.LocalSocket == "" {
		return errors.New("localSocket is required")
	}
	if len(req.MountArgs) == 0 {
		return errors.New("mountArgs is required")
	}
	return nil
}

type mountEntry struct {
	volumeID    string
	targetPath  string
	cacheDir    string
	localSocket string
	// args are the arguments of the weed mount, so that the service can start
	// the same mount again.
	args []string
	// process serves the mount. successor is a process that is taking the
	// mount over from it, for a move to another weed binary. Both change only
	// with the volume lock, the target lock and Manager.mu held.
	process   *weedMountProcess
	successor *weedMountProcess
}

type weedMountProcess struct {
	cmd    *exec.Cmd
	target string
	// output forwards the process's stdout and stderr to the log.
	output []*logForwarder
	// exited is closed as soon as cmd.Wait() returns, so callers can
	// detect that the weed mount process is gone without waiting for
	// the post-exit FUSE unmount step.
	exited chan struct{}
	// exitErr is what cmd.Wait() returned. Read it only after exited is
	// closed.
	exitErr error
	// done is closed after wait() finishes its full cleanup (including
	// the kubeMounter.Unmount of the target).
	done chan struct{}
	// takingOver is set while the process is taking over a mount that
	// another weed mount process still serves. Such a process never
	// unmounts the target when it exits: the old process keeps serving it.
	takingOver atomic.Bool
	// handedOver is set before done is closed if another weed mount process
	// served the target when this one exited. Read it only after done is
	// closed.
	handedOver bool
	// handoverSocket is the socket on which a weed mount with this local
	// socket answers a successor. Empty when the local socket is unknown.
	handoverSocket string
	// statfs and statfsWait are statfsFn and statfsTimeout as they were when
	// the process started: wait() runs until the process exits, which can be
	// after a test has set them for the next one. Unset, the current ones.
	statfs     func(string) error
	statfsWait time.Duration
	// tail keeps the last lines the process wrote. It can be nil.
	tail *outputTail
	// binary is the file the process was started from, with symlinks
	// resolved, and binaryInfo its file info, for os.SameFile. They are
	// those of the file that was executed, even if a symlink was changed
	// while the process started.
	binary     string
	binaryInfo os.FileInfo
}

// weedOutputWaitDelay bounds how long Wait keeps reading the output pipes
// after the weed mount process has exited, in case something it started
// still holds them open.
const weedOutputWaitDelay = 3 * time.Second

// newWeedCommand returns the weed mount command with its stdout and stderr
// logged line by line. Wait returns only after the output is copied to EOF,
// so the last lines of a dying weed are logged before its exit status.
func newWeedCommand(command string, args []string, volumeID string) (*exec.Cmd, []*logForwarder) {
	cmd := exec.Command(command, args...)
	stdout := newLogForwarder(volumeID, "stdout")
	stderr := newLogForwarder(volumeID, "stderr")
	tail := &outputTail{}
	stdout.outTail, stderr.outTail = tail, tail
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = weedOutputWaitDelay
	return cmd, []*logForwarder{stdout, stderr}
}

func startWeedMountProcess(command string, args []string, target string, volumeID string, localSocket string) (*weedMountProcess, error) {
	process, err := spawnWeedMount(command, "", args, target, volumeID, localSocket, false)
	if err != nil {
		return nil, err
	}

	if err := waitForMount(target, 10*time.Second, process); err != nil {
		if stopErr := process.stop(weedQuickStopTimeout); stopErr != nil {
			glog.Warningf("[%s] failed to stop mount process after mount wait failure: %v", volumeID, stopErr)
		}
		return nil, err
	}

	return process, nil
}

// resolveWeedBinary returns the file that command names, as an absolute path:
// a name without a slash is looked up in PATH, and symlinks are resolved.
func resolveWeedBinary(command string) (string, os.FileInfo, error) {
	path, err := exec.LookPath(command)
	if err != nil {
		return "", nil, err
	}
	if path, err = filepath.EvalSymlinks(path); err != nil {
		return "", nil, err
	}
	// EvalSymlinks turns ./weed into weed, which exec would look up in PATH.
	if path, err = filepath.Abs(path); err != nil {
		return "", nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", nil, err
	}
	return path, info, nil
}

// spawnWeedMount starts a weed mount process and the goroutine that waits for
// it. The process runs binary, the file that command resolves to, which is
// resolved now if binary is empty, and keeps command as its name. takingOver
// is set before the process runs, so that no exit of it can be taken for the
// exit of the process that serves the mount.
func spawnWeedMount(command, binary string, args []string, target string, volumeID string, localSocket string, takingOver bool) (*weedMountProcess, error) {
	var info os.FileInfo
	var err error
	if binary == "" {
		binary, info, err = resolveWeedBinary(command)
	} else {
		info, err = os.Stat(binary)
	}
	if err != nil {
		return nil, fmt.Errorf("starting weed mount: %w", err)
	}
	// The file is executed by its path: another PATH lookup of command could
	// find another file, or none.
	cmd, output := newWeedCommand(binary, args, volumeID)
	cmd.Args[0] = command

	glog.V(0).Infof("[%s] Starting weed mount: %s (%s) %s", volumeID, command, binary, strings.Join(args, " "))

	process := &weedMountProcess{
		cmd:    cmd,
		target: target,
		output: output,
		exited: make(chan struct{}),
		done:   make(chan struct{}),
		tail:   output[0].outTail,

		binary:     binary,
		binaryInfo: info,
	}
	if localSocket != "" {
		process.handoverSocket = HandoverSocketPath(localSocket)
	}
	process.statfs, process.statfsWait = statfsFn, statfsTimeout
	process.takingOver.Store(takingOver)

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting weed mount: %w", err)
	}

	go process.wait()
	return process, nil
}

func (p *weedMountProcess) wait() {
	err := p.cmd.Wait()
	p.exitErr = err
	// Wait has copied all of the output; log a last line that had no newline.
	for _, f := range p.output {
		f.flush()
	}
	if err != nil {
		glog.Errorf("weed mount exit (pid: %d, target: %s): %v", p.cmd.Process.Pid, p.target, err)
	} else {
		glog.Infof("weed mount exit (pid: %d, target: %s)", p.cmd.Process.Pid, p.target)
	}

	// Signal exit immediately so Manager.Mount can detect a dead
	// process without waiting for the post-exit unmount step.
	close(p.exited)

	// Brief delay to allow FUSE cleanup and pending I/O to complete before unmounting
	time.Sleep(100 * time.Millisecond)
	p.handedOver = p.servedByAnother(err)
	switch {
	case p.handedOver:
		glog.Infof("weed mount (pid: %d) exited and another weed mount process serves %s now: not unmounting it", p.cmd.Process.Pid, p.target)
	case p.takingOver.Load():
		// Nobody serves the mount that this process was to take over:
		// the process it was to take it from died too. The node plugin's
		// health checks deal with that mount.
		glog.Warningf("weed mount (pid: %d) exited while taking over %s; leaving the mount alone", p.cmd.Process.Pid, p.target)
	default:
		unmountAfterExit(p.target)
	}

	close(p.done)
}

// servedByAnother reports whether another weed mount process serves the
// target of this one, which has exited: one answers on its handover socket,
// or this one exited with status 0 and left a mount that still answers. A
// mount served by nobody is dead once its process has exited, since the
// kernel aborts a FUSE connection whose last server is gone. Either way the
// mount was handed over, or this process was taking it over and did not,
// and unmounting it would cost the process that serves it its mount.
func (p *weedMountProcess) servedByAnother(exitErr error) bool {
	if p.handoverSocket != "" && answersHandover(p.handoverSocket) {
		return true
	}
	statfs, wait := p.statfs, p.statfsWait
	if statfs == nil {
		statfs, wait = statfsFn, statfsTimeout
	}
	return exitErr == nil && liveMount(p.target, statfs, wait)
}

// servesHandover reports whether process listens on its handover socket.
func servesHandover(process *weedMountProcess) bool {
	listener, err := handoverListenerPid(process.handoverSocket)
	return err == nil && listener == process.cmd.Process.Pid
}

// answersHandover reports whether a weed mount listens on the handover socket.
// The connection is closed without a word, which weed takes for a probe.
func answersHandover(socket string) bool {
	conn, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// liveMount reports whether target is a mount whose FUSE connection answers.
// A statfs that does not answer in time counts as live: the mount may be
// busy, and the node plugin's health checks deal with one that is dead.
func liveMount(target string, statfs func(string) error, wait time.Duration) bool {
	notMnt, err := kubeMounter.IsLikelyNotMountPoint(target)
	if err != nil || notMnt {
		return false
	}
	result := make(chan error, 1)
	go func() { result <- statfs(target) }()
	select {
	case err := <-result:
		return err == nil
	case <-time.After(wait):
		return true
	}
}

// unmountAfterExit unmounts the target of a weed mount that has exited. A
// weed mount that stops normally unmounts its target itself; umount of a path
// that is no longer a mount point only fails with EINVAL, so such a target is
// left alone. A target that is still mounted, or whose FUSE connection died
// with the process, is unmounted, lazily if a regular unmount fails.
func unmountAfterExit(target string) {
	notMnt, err := kubeMounter.IsLikelyNotMountPoint(target)
	if err == nil && notMnt {
		return
	}
	if err != nil && os.IsNotExist(err) {
		return
	}
	if err := kubeMounter.Unmount(target); err != nil {
		glog.Warningf("umount %s after weed mount exit failed: %v; trying lazy unmount", target, err)
		if lazyErr := lazyUnmount(target); lazyErr != nil {
			glog.Warningf("lazy unmount %s after weed mount exit failed: %v", target, lazyErr)
		}
	}
}

// weedFlushBudget is how long weed mount waits on SIGTERM for the flushes of
// its open files, its asynchronous uploads (-writebackCache) and its pending
// directory times, as its interrupt hook in weed/mount/weedfs.go does. Past it,
// weed gives up on what is left and goes on with its exit, so waiting longer
// for the flushes gains nothing.
const weedFlushBudget = 30 * time.Second

// weedStopTimeout is how long an unmount waits for a weed mount to exit after
// SIGTERM before it kills the process: the flush budget of weed and a margin,
// a judgement rather than a sum, for what weed does after the flushes, such as
// ending the metadata follow (up to 5 s) and closing and removing its caches.
// A kill before the flushes end loses the uploads of files the application
// has closed already, and leaves the caches as a crash does.
var weedStopTimeout = weedFlushBudget + 10*time.Second

// weedQuickStopTimeout is how long a stop waits for a weed mount that has
// nothing left to flush: one whose mount never came up, or a predecessor that
// handed its mount over and has had predecessorExitTimeout to exit by itself.
const weedQuickStopTimeout = 5 * time.Second

// stop sends SIGTERM to the weed mount process and waits up to wait for it to
// exit, then kills it.
func (p *weedMountProcess) stop(wait time.Duration) error {
	select {
	case <-p.exited:
		// Nothing left to signal; wait() finishes the cleanup.
	default:
		if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			glog.Warningf("sending SIGTERM to weed mount failed: %v", err)
		}
	}

	select {
	case <-p.done:
		return nil
	case <-time.After(wait):
	}

	if err := p.cmd.Process.Kill(); err != nil {
		glog.Warningf("killing weed mount failed: %v", err)
	}

	select {
	case <-p.done:
		return nil
	case <-time.After(weedOutputWaitDelay + time.Second):
		return errors.New("timed out waiting for weed mount to stop")
	}
}

// waitForMount waits until path is a mount point. It gives up when the
// weed mount process exits first, as nothing would mount path then.
func waitForMount(path string, timeout time.Duration, process *weedMountProcess) error {
	var elapsed time.Duration
	interval := 10 * time.Millisecond

	for {
		notMount, err := kubeMounter.IsLikelyNotMountPoint(path)
		if err != nil {
			return err
		}
		if !notMount {
			return nil
		}

		select {
		case <-process.exited:
			if process.exitErr != nil {
				return fmt.Errorf("weed mount exited before %s was mounted: %w", path, process.exitErr)
			}
			return fmt.Errorf("weed mount exited before %s was mounted", path)
		case <-time.After(interval):
		}
		elapsed += interval
		if elapsed >= timeout {
			return errors.New("timeout waiting for mount")
		}
	}
}

// A forwarded line longer than logLineHead+logLineTail bytes keeps its first
// logLineHead and last logLineTail bytes (glog puts a fatal error after the
// message, at the end of the line).
const (
	logLineHead = 60 << 10
	logLineTail = 4 << 10
)

// logForwarder logs what a weed mount process writes to its stdout or stderr,
// one log line per output line, prefixed with the volume ID. Write always takes
// everything it is given, so weed never blocks on a full pipe.
type logForwarder struct {
	volumeID string
	stream   string
	logf     func(format string, args ...interface{})

	// outTail, if set, also keeps the last lines.
	outTail *outputTail

	mu      sync.Mutex
	head    []byte // the current line, up to logLineHead bytes
	tail    []byte // its last logLineTail bytes after head is full
	dropped int    // bytes of the current line between head and tail
}

func newLogForwarder(volumeID, stream string) *logForwarder {
	return &logForwarder{volumeID: volumeID, stream: stream, logf: glog.Infof}
}

func (f *logForwarder) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			f.add(p)
			break
		}
		f.add(p[:i])
		f.emit()
		p = p[i+1:]
	}
	return n, nil
}

// add appends b to the current line, keeping only its head and tail.
func (f *logForwarder) add(b []byte) {
	if room := logLineHead - len(f.head); room > 0 {
		if len(b) <= room {
			f.head = append(f.head, b...)
			return
		}
		f.head = append(f.head, b[:room]...)
		b = b[room:]
	}
	if len(b) >= logLineTail {
		f.dropped += len(f.tail) + len(b) - logLineTail
		f.tail = append(f.tail[:0], b[len(b)-logLineTail:]...)
		return
	}
	f.tail = append(f.tail, b...)
	if extra := len(f.tail) - logLineTail; extra > 0 {
		f.dropped += extra
		f.tail = f.tail[:copy(f.tail, f.tail[extra:])]
	}
}

// emit logs the current line and starts a new one.
func (f *logForwarder) emit() {
	head, tail := f.head, f.tail
	// like bufio.ScanLines, drop the \r of a \r\n line end
	if len(tail) > 0 {
		tail = bytes.TrimSuffix(tail, []byte{'\r'})
	} else {
		head = bytes.TrimSuffix(head, []byte{'\r'})
	}
	if f.dropped > 0 {
		f.logf("[%s] %s: %s ...[%d bytes not logged]... %s", f.volumeID, f.stream, head, f.dropped, tail)
	} else {
		f.logf("[%s] %s: %s%s", f.volumeID, f.stream, head, tail)
	}
	if f.outTail != nil {
		f.outTail.add(fmt.Sprintf("%s%s", head, tail))
	}
	f.head, f.tail, f.dropped = f.head[:0], f.tail[:0], 0
}

// flush logs a last line that did not end with a newline.
func (f *logForwarder) flush() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.head) > 0 || len(f.tail) > 0 || f.dropped > 0 {
		f.emit()
	}
}

// outputTailLines is how many of the last lines of a weed mount process an
// error can quote.
const outputTailLines = 10

// outputTail keeps the last lines that a weed mount process wrote to stdout
// and stderr, in the order they were logged.
type outputTail struct {
	mu    sync.Mutex
	lines []string
}

func (t *outputTail) add(line string) {
	const maxLine = 2 << 10
	if len(line) > maxLine {
		line = line[:maxLine/2] + " ... " + line[len(line)-maxLine/2:]
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lines = append(t.lines, line)
	if len(t.lines) > outputTailLines {
		t.lines = t.lines[len(t.lines)-outputTailLines:]
	}
}

// String returns the kept lines, one per line.
func (t *outputTail) String() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.Join(t.lines, "\n")
}
