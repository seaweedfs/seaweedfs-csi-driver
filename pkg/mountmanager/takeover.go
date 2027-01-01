package mountmanager

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/glog"
)

// takeoverTimeout bounds how long a takeover may take. A takeover that is
// past the go of the running weed cannot be told from a slow one, and
// stopping it would cost the mount, so the process is not killed when the
// time is up.
var takeoverTimeout = 5 * time.Minute

// takeoverPollInterval is how often a takeover looks at its process. Each look
// connects to the handover socket, which the running weed answers until go.
var takeoverPollInterval = 100 * time.Millisecond

// lateTakeoverPollInterval is how often a takeover that timed out is looked at
// until its process took the mount over or exited.
var lateTakeoverPollInterval = time.Second

// Takeover starts a weed mount process on a target that another weed mount
// process serves, and returns once the new process has taken the mount over.
// The running process must support the handover; if it does not, or refuses
// it, the new process exits and the running one keeps serving.
//
// Unlike Mount, it leaves a mount at the target alone: a weed mount that is
// started on a live mount whose weed answers takes it over, while one that is
// started on a mount that nothing answers unmounts it first. The caller
// checks, as it does before asking.
func (m *Manager) Takeover(req *MountRequest) (*MountResponse, error) {
	if req == nil {
		return nil, errors.New("takeover request is nil")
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
		select {
		case <-entry.process.exited:
			if s := liveSuccessor(entry); s != nil {
				return nil, errTakeoverInProgress(target, s)
			}
			glog.Warningf("volume %s previous weed mount process at %s has exited; replacing stale entry", entry.volumeID, target)
			<-entry.process.done
			m.removeMount(target, entry)
		default:
			if entry.volumeID != req.VolumeID {
				return nil, fmt.Errorf("target %s is already mounted by volume %s", target, entry.volumeID)
			}
			if entry.process.takingOver.Load() {
				return nil, errTakeoverInProgress(target, entry.process)
			}
			glog.Infof("volume %s already mounted at %s", req.VolumeID, target)
			return &MountResponse{LocalSocket: entry.localSocket}, nil
		}
	}

	notMnt, err := kubeMounter.IsLikelyNotMountPoint(target)
	if err != nil {
		return nil, fmt.Errorf("takeover of %s needs a live mount: %w", target, err)
	}
	if notMnt {
		return nil, fmt.Errorf("takeover of %s needs a live mount, but it is not a mount point", target)
	}

	if err := m.reclaimResources(req); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(req.CacheDir, 0755); err != nil {
		return nil, fmt.Errorf("creating cache dir: %w", err)
	}

	entry := &mountEntry{
		volumeID:    req.VolumeID,
		targetPath:  target,
		cacheDir:    req.CacheDir,
		localSocket: req.LocalSocket,
		args:        slices.Clone(req.MountArgs),
	}
	process, err := m.start(func() (*weedMountProcess, error) {
		return spawnWeedMount(m.weedBinary, "", req.MountArgs, target, req.VolumeID, req.LocalSocket, true)
	}, func(process *weedMountProcess) {
		entry.process = process
		m.mounts[target] = entry
	})
	if err != nil {
		return nil, err
	}
	go m.watchProcessExit(target, entry, process)

	if err := waitForTakeover(process, HandoverSocketPath(req.LocalSocket)); err != nil {
		select {
		case <-process.exited:
			<-process.done
			m.removeMount(target, entry)
		default:
			// Timed out. The process stays tracked: it may be past go, and
			// a later success is found through Mounted.
			go watchLateTakeover(process, HandoverSocketPath(req.LocalSocket), lateTakeoverPollInterval)
		}
		return nil, fmt.Errorf("taking over the mount of volume %s at %s: %w", req.VolumeID, target, err)
	}
	process.takingOver.Store(false)

	glog.Infof("weed mount process (pid: %d) took over the mount of volume %s at %s", process.cmd.Process.Pid, req.VolumeID, target)
	return &MountResponse{LocalSocket: entry.localSocket}, nil
}

// watchLateTakeover clears the mark of a takeover that timed out once its
// process has taken the mount over after all, so that its exit is then handled
// like that of any process that serves a mount. It gets the interval from its
// caller: it can outlive the request, and a test sets the package variable.
func watchLateTakeover(process *weedMountProcess, handoverSocket string, interval time.Duration) {
	pid := process.cmd.Process.Pid
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-process.exited:
			return
		case <-ticker.C:
		}
		if listener, err := handoverListenerPid(handoverSocket); err == nil && listener == pid {
			process.takingOver.Store(false)
			glog.Infof("weed mount process (pid: %d) took over the mount at %s after the takeover request had timed out", pid, process.target)
			return
		}
	}
}

// waitForTakeover waits until the process serves the handover socket, which a
// new weed mount does only once the running one has said go. It fails when
// the process exits first, with the last lines it wrote, and when
// takeoverTimeout has passed.
func waitForTakeover(process *weedMountProcess, handoverSocket string) error {
	pid := process.cmd.Process.Pid
	timeout := time.NewTimer(takeoverTimeout)
	defer timeout.Stop()
	ticker := time.NewTicker(takeoverPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-process.exited:
			// Wait has copied all of the output by now.
			msg := "weed mount exited before it took the mount over"
			if process.exitErr != nil {
				msg += ": " + process.exitErr.Error()
			}
			if tail := process.tail.String(); tail != "" {
				msg += "; its last output:\n" + tail
			}
			return errors.New(msg)
		case <-timeout.C:
			return fmt.Errorf("weed mount (pid %d) has not taken the mount over after %v; it keeps running", pid, takeoverTimeout)
		case <-ticker.C:
		}
		if listener, err := handoverListenerPid(handoverSocket); err == nil && listener == pid {
			return nil
		}
	}
}
