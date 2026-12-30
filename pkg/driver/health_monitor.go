package driver

import (
	"errors"
	"os"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/glog"
	"k8s.io/mount-utils"
)

const (
	defaultHealthCheckInterval = 30 * time.Second
	// defaultHealthCheckTimeout bounds any single isHealthyFn call so a
	// frozen FUSE daemon (os.ReadDir blocked in the kernel) cannot stall
	// the health monitor goroutine indefinitely.
	defaultHealthCheckTimeout = 5 * time.Second
)

func (ns *NodeServer) startHealthMonitor(interval time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		glog.Infof("health monitor started with interval %v", interval)
		for {
			select {
			case <-ticker.C:
				ns.runHealthCheckTick()
			case <-ns.stopCh:
				glog.Infof("health monitor stopped")
				return
			}
		}
	}()
}

// runHealthCheckTick runs one health check pass with panic recovery so
// that an unexpected crash inside checkAndRecoverVolumes or recoverVolume
// does not silently disable self-healing for the lifetime of the pod.
func (ns *NodeServer) runHealthCheckTick() {
	defer func() {
		if r := recover(); r != nil {
			glog.Errorf("health monitor: recovered from panic: %v\n%s", r, debug.Stack())
		}
	}()
	ns.checkAndRecoverVolumes()
}

// checkHealth runs isHealthyFn with a timeout so a hung FUSE daemon
// cannot stall the monitor sweep. On timeout the path is considered
// unhealthy, which either triggers recovery (if it really is dead) or
// is harmlessly retried on the next tick (if it was just slow). The
// background goroutine is allowed to leak on timeout — it will exit
// whenever the underlying filesystem call eventually returns.
//
// The inner goroutine has its own panic recovery so a crashing
// isHealthyFn cannot take down the whole driver process.
func (ns *NodeServer) checkHealth(path string) bool {
	done := make(chan bool, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				glog.Errorf("health monitor: health check for %s panicked: %v\n%s", path, r, debug.Stack())
				// Treat a panic as unhealthy and unblock the caller
				// so it does not have to wait for the timeout. The
				// channel is buffered (size 1) and no prior send has
				// happened on this path, so this non-blocking send
				// is always safe.
				select {
				case done <- false:
				default:
				}
			}
		}()
		done <- ns.isHealthyFn(path)
	}()
	select {
	case result := <-done:
		return result
	case <-time.After(defaultHealthCheckTimeout):
		glog.Warningf("health monitor: health check for %s timed out after %v, treating as unhealthy", path, defaultHealthCheckTimeout)
		return false
	}
}

// checkAndRecoverVolumes iterates the volume map and launches one
// background goroutine per volume to perform its health check and any
// needed recovery work. The sweep loop itself only touches the
// in-flight set — it does not block on health checks, so a single hung
// FUSE can never stall inspection of other volumes.
//
// ns.activeRecoveries deduplicates in-flight work: if a recovery for a
// given volumeID is already running (e.g. because the previous sweep's
// goroutine is blocked on a slow unmount), the new sweep skips it
// instead of spawning a second goroutine that would just pile up on
// the same mutex. This prevents goroutine exhaustion when a volume is
// stuck.
func (ns *NodeServer) checkAndRecoverVolumes() {
	ns.volumes.Range(func(key, value interface{}) bool {
		volumeID := key.(string)
		vol := value.(*Volume)

		if vol.StagedPath == "" {
			return true
		}
		ns.launchVolumeHealthCheck(volumeID)
		return true
	})
}

// launchVolumeHealthCheck spawns the per-volume health check goroutine
// if one is not already running for this volumeID. The goroutine is the
// place where slow work (checkHealth, unmount, re-mount, re-bind) runs.
// Tests synchronize via ns.recoveryWg.
func (ns *NodeServer) launchVolumeHealthCheck(volumeID string) {
	if _, loaded := ns.activeRecoveries.LoadOrStore(volumeID, struct{}{}); loaded {
		glog.V(4).Infof("health monitor: health check already in progress for volume %s, skipping", volumeID)
		return
	}

	ns.recoveryWg.Add(1)
	go func() {
		defer ns.recoveryWg.Done()
		defer ns.activeRecoveries.Delete(volumeID)
		defer func() {
			if r := recover(); r != nil {
				glog.Errorf("health monitor: health check for volume %s panicked: %v\n%s", volumeID, r, debug.Stack())
			}
		}()
		ns.performVolumeHealthCheck(volumeID)
	}()
}

// performVolumeHealthCheck runs inside the per-volume goroutine. It
// does the potentially-slow health checks off the sweep thread and
// dispatches to full recovery or publish-retry as needed.
func (ns *NodeServer) performVolumeHealthCheck(volumeID string) {
	val, ok := ns.volumes.Load(volumeID)
	if !ok {
		return
	}
	vol := val.(*Volume)
	if vol.StagedPath == "" {
		return
	}

	if !ns.checkHealth(vol.StagedPath) {
		glog.Warningf("health monitor: detected unhealthy staging mount for volume %s at %s", volumeID, vol.StagedPath)
		ns.recoverVolume(volumeID)
		if vol.hasPodMounts() {
			ns.retryPublishPaths(volumeID)
		}
		return
	}

	// Staging is alive; check whether any publish bind mounts have
	// been dropped (e.g. from a previous partial recovery) and need
	// to be re-bound without tearing down the FUSE mount.
	if ns.hasUnhealthyPublishPath(vol) {
		glog.Warningf("health monitor: detected unhealthy publish mount for volume %s", volumeID)
		ns.retryPublishPaths(volumeID)
	} else if vol.mountStateStale.Load() {
		// Nothing is left to repair, but the last save of the mount state
		// failed.
		ns.saveStaleMountState(volumeID)
	}
}

// saveStaleMountState saves the mount state of a volume whose last save
// failed, so that a restart does not restore what the volume no longer
// tracks, such as the dead device of a repair that has finished since.
func (ns *NodeServer) saveStaleMountState(volumeID string) {
	volumeMutex := ns.getVolumeMutex(volumeID)
	volumeMutex.Lock()
	defer volumeMutex.Unlock()

	val, ok := ns.volumes.Load(volumeID)
	if !ok {
		return
	}
	vol := val.(*Volume)
	if !vol.mountStateStale.Load() {
		return
	}
	if err := ns.saveMountState(vol); err != nil {
		glog.Warningf("mount state: could not record volume %s: %v", volumeID, err)
	}
}

// isDeadMount reports whether path is a mount whose daemon is dead. The
// probe is bounded like checkHealth and deduplicated per path: a timeout
// is inconclusive — a live but hung mount — which must not be detached
// and removed underneath containers.
func isDeadMount(path string) bool {
	err, probed := probeStatfs(path)
	if !probed {
		glog.Warningf("health monitor: statfs probe for %s timed out, treating the mount as live", path)
		return false
	}
	return mount.IsCorruptedMnt(err)
}

// hasUnhealthyPublishPath returns true if any of the Volume's tracked
// publish paths is not currently a live, readable mount point. It uses
// the same isHealthyFn as staging so behavior stays consistent across
// both mount levels. This runs inside the per-volume goroutine so a
// slow check for one volume does not affect others.
func (ns *NodeServer) hasUnhealthyPublishPath(vol *Volume) bool {
	unhealthy := false
	vol.publishPaths.Range(func(k, _ interface{}) bool {
		if !ns.checkHealth(k.(string)) {
			unhealthy = true
			return false
		}
		return true
	})
	return unhealthy
}

// tearDownStalePublishBind unmounts a publish bind, falling back to
// mount.CleanupMountPoint if the regular unmount fails. Returns true
// only if the path is no longer a mount point — callers must skip
// re-publishing when false, since Volume.Publish short-circuits on
// any pre-existing mount and would falsely claim success against the
// dead FUSE.
func (ns *NodeServer) tearDownStalePublishBind(path, volumeID string) bool {
	if err := ns.unmountFn(path); err == nil {
		resetStatfsProbe(path)
		return true
	} else {
		glog.Warningf("health monitor: unmount publish path %s for volume %s failed: %v, trying force cleanup", path, volumeID, err)
	}
	if cleanupErr := mount.CleanupMountPoint(path, mountutil, true); cleanupErr != nil {
		glog.Errorf("health monitor: force cleanup of publish path %s for volume %s also failed: %v; skipping re-publish to avoid Publish() falsely satisfying the stale mount", path, volumeID, cleanupErr)
		return false
	}
	resetStatfsProbe(path)
	return true
}

// retryPublishPaths re-binds publish paths whose bind mount has gone
// missing while the underlying staging FUSE mount is still alive. This
// is the second-chance path for publish failures that happened during a
// previous recoverVolume sweep. A pod's own mount whose daemon has died
// is published again as well.
func (ns *NodeServer) retryPublishPaths(volumeID string) {
	volumeMutex := ns.getVolumeMutex(volumeID)
	volumeMutex.Lock()
	defer volumeMutex.Unlock()

	val, ok := ns.volumes.Load(volumeID)
	if !ok {
		return
	}
	vol := val.(*Volume)

	// If staging has died since the sweep, let the next tick's
	// full-recovery path handle the binds instead of fighting the race
	// here. A pod's own mount does not depend on staging.
	stagingHealthy := ns.checkHealth(vol.StagedPath)
	if !stagingHealthy && !vol.hasPodMounts() {
		glog.Infof("health monitor: staging for volume %s became unhealthy before publish retry; deferring to full recovery", volumeID)
		return
	}

	republished := false
	vol.publishPaths.Range(func(k, v interface{}) bool {
		path := k.(string)
		readOnly := v.(bool)
		pm, own := vol.podMounts.Load(path)
		if (!stagingHealthy && !own) || ns.checkHealth(path) {
			return true
		}
		glog.Warningf("health monitor: re-binding publish path %s for volume %s", path, volumeID)
		if own {
			// Only this pod uses the mount, and a failed probe is no
			// proof that its daemon is gone.
			if notMnt, err := isLikelyNotMountPointFn(path); err == nil && !notMnt && !isDeadMount(path) {
				glog.Errorf("health monitor: refusing to stop the mount of volume %s at %s — its daemon still answers", volumeID, path)
				return true
			} else if err != nil && !os.IsNotExist(err) && !mount.IsCorruptedMnt(err) {
				glog.Errorf("health monitor: refusing to stop the mount of volume %s at %s — the probe proves no dead daemon: %v", volumeID, path, err)
				return true
			}
		}
		// The pod's containers keep the mount they were given, and only its
		// device tells it apart there from the mounts of other volumes,
		// which may be dead as well. It is recorded before the path is
		// cleaned up and kept until the containers get the new mount.
		oldDevice := ns.containerDevice(vol, path, pm)
		if recordedDevice, ok := vol.deadMountDevices.Load(path); oldDevice != "" && (!ok || recordedDevice != oldDevice) {
			vol.deadMountDevices.Store(path, oldDevice)
			vol.mountStateStale.Store(true)
		}
		if own {
			if err := ns.unmountForPod(volumeID, path, pm.(*podMount)); err != nil {
				glog.Errorf("health monitor: failed to stop the dead mount at publish path %s: %v", path, err)
				return true
			}
			if stagingHealthy {
				vol.podMounts.Delete(path)
			}
			republished = true
		} else if !ns.tearDownStalePublishBind(path, volumeID) {
			// Volume.Publish short-circuits on any pre-existing mount; if we
			// cannot tear the stale bind down, calling it would falsely
			// claim success against the dead FUSE. Defer to the next sweep.
			return true
		}
		source := path
		var err error
		if stagingHealthy {
			source, err = ns.publish(vol, vol.StagedPath, path, readOnly)
		} else {
			err = ns.mountForPod(vol, path, readOnly)
		}
		if err != nil {
			glog.Errorf("health monitor: failed to re-bind publish path %s for volume %s: %v", path, volumeID, err)
			return true
		}
		glog.Infof("health monitor: successfully re-bound publish path %s for volume %s", path, volumeID)
		republished = true

		replaceDeadContainerMounts(path, source, oldDevice, readOnly)
		vol.deadMountDevices.Delete(path)
		return true
	})
	// A path can have changed between a bind and a mount of its own.
	if republished || vol.mountStateStale.Load() {
		if err := ns.saveMountState(vol); err != nil {
			glog.Warningf("mount state: could not record the publish paths of volume %s: %v", volumeID, err)
		}
	}
}

// remountInContainersFn replaces the dead mount of a device in the
// containers of a pod and returns how many it could not replace.
// Overridable in tests.
var remountInContainersFn = remountInContainers

// containerDevice returns the device of the mount that the containers of
// the pod at path were given: the dead mount recorded for a repair of the
// path that has not finished, else the mount at path if there still is
// one, else the pod's own mount as it was made. It returns "" if none of
// them is known.
func (ns *NodeServer) containerDevice(vol *Volume, path string, pm any) string {
	if device, ok := vol.deadMountDevices.Load(path); ok {
		return device.(string)
	}
	if device := ns.fuseMountDevice(path); device != "" {
		return device
	}
	if pm != nil {
		return pm.(*podMount).device
	}
	return ""
}

// replaceDeadContainerMounts gives the containers of the pod at path, which
// may still show the dead mount of oldDevice, the mount at source instead.
func replaceDeadContainerMounts(path, source, oldDevice string, readOnly bool) {
	if oldDevice == "" {
		glog.Warningf("health monitor: the device of the mount that the containers at %s were given is not known; if it is dead, they keep it until their pod restarts", path)
		return
	}
	if unreplaced := remountInContainersFn(path, source, oldDevice, readOnly); unreplaced > 0 {
		glog.Warningf("health monitor: %d container mount(s) of the pod at %s could not be replaced; the pod must be restarted", unreplaced, path)
	}
}

func (ns *NodeServer) recoverVolume(volumeID string) {
	volumeMutex := ns.getVolumeMutex(volumeID)
	volumeMutex.Lock()
	defer volumeMutex.Unlock()

	// Re-load from map after acquiring lock (another goroutine may have replaced it)
	val, ok := ns.volumes.Load(volumeID)
	if !ok {
		glog.Infof("health monitor: volume %s no longer exists, skipping recovery", volumeID)
		return
	}
	vol := val.(*Volume)

	// Re-check health after acquiring lock
	if ns.checkHealth(vol.StagedPath) {
		glog.Infof("health monitor: volume %s is now healthy, skipping recovery", volumeID)
		return
	}

	if vol.volContext == nil {
		glog.Warningf("health monitor: cannot recover volume %s - no volume context available (volume was rebuilt from existing mount after CSI driver restart)", volumeID)
		return
	}

	ns.replaceDeadStaging(volumeID, vol)
}

// replaceDeadStaging replaces the unhealthy staging mount of vol with a fresh
// one and binds the volume's publish paths to it again. The caller holds the
// volume's mutex, has found the staging mount unhealthy, and vol has its
// volume context. It reports whether the volume has a fresh staging mount
// now, even if some publish paths are left for retryPublishPaths; when it
// does not, vol is left as it was for a later attempt.
func (ns *NodeServer) replaceDeadStaging(volumeID string, vol *Volume) bool {
	stagingPath := vol.StagedPath

	// Collect publish paths before recovery
	type publishInfo struct {
		path     string
		readOnly bool
	}
	var publishes []publishInfo
	vol.publishPaths.Range(func(k, v interface{}) bool {
		// A pod's own mount does not depend on the staging mount.
		if _, own := vol.podMounts.Load(k); !own {
			publishes = append(publishes, publishInfo{k.(string), v.(bool)})
		}
		return true
	})

	// Capture the old FUSE mount's device identifier before cleanup.
	// After recovery the staging path will have a new device, so this
	// is the only chance to learn which device the containers' stale
	// bind mounts still reference. If staging is already unmounted,
	// derive the device from any publish bind — they target the same
	// FUSE, except one that an earlier recovery could not bind again.
	// Device-keyed remount avoids replacing a different volume's mount
	// when a pod has multiple CSI volumes.
	mounts, err := ns.listFuseMounts()
	if err != nil {
		glog.Warningf("health monitor: cannot list the mounts to find the device of the dead mount of volume %s: %v", volumeID, err)
	}
	oldDevice := mounts[stagingPath]
	for _, p := range publishes {
		if oldDevice != "" {
			break
		}
		if _, pending := vol.deadMountDevices.Load(p.path); !pending {
			oldDevice = mounts[p.path]
		}
	}
	// The containers of a path that an earlier recovery could not bind
	// again still show the mount that was dead then.
	containerDevice := func(path string) string {
		if device, ok := vol.deadMountDevices.Load(path); ok {
			return device.(string)
		}
		return oldDevice
	}

	glog.Infof("health monitor: recovering volume %s (%d publish paths)", volumeID, len(publishes))

	// Re-stage before touching publish binds: if re-stage fails, the
	// (broken) binds stay in place rather than leaving kubelet seeing
	// empty publish paths.

	// Step 1: Manager-level unmount. cleanupStagingFn only does a host
	// unmount + RemoveAll, leaving the manager thinking the volume is
	// still mounted, so the follow-up Mount would no-op onto a dead path.
	// It ends the weed mount for every pod that uses the volume, so not
	// while the weed mount may only be slow. Of a daemon that does not
	// answer, the mount table says whether it still has the path: before
	// Linux 4.20 a stat of the root of a mount can wait for the daemon.
	_, listed := mounts[stagingPath]
	listed = listed || err != nil
	daemon := probeDaemon(stagingPath)
	mayServe := daemon == daemonSlow && listed
	if daemon == daemonAnswers {
		// With an error that says neither that the path is gone nor that the
		// mount is dead, there may be one that serves.
		notMnt, err := isLikelyNotMountPointFn(stagingPath)
		mayServe = err == nil && !notMnt || err != nil && !os.IsNotExist(err) && !mount.IsCorruptedMnt(err)
	}
	if mayServe {
		glog.Errorf("health monitor: refusing to stop the mount of volume %s at %s — its daemon still answers or may only be slow; aborting recovery", volumeID, stagingPath)
		return false
	}
	hung := daemon == daemonHung && listed
	if vol.unmounter != nil {
		if err := vol.unmounter.Unmount(); err != nil {
			// Aborting is safer than continuing: RemoveAll on a path the
			// manager still considers mounted risks deleting user data
			// through a live FUSE.
			glog.Errorf("health monitor: unmount via mount manager failed for volume %s, aborting recovery: %v", volumeID, err)
			return false
		}
		// The mount was detached; an in-flight probe's result describes
		// the old mount and must not be reused for its replacement. A hung
		// one may still be there, and a new probe would start its wait again.
		if !hung {
			resetStatfsProbe(stagingPath)
		}
	}

	// RemoveAll on a still-mounted FUSE would delete remote data via
	// gRPC. FUSE can still be alive here if vol.unmounter was nil
	// (rebuilt volume) or wait()'s kubeMounter.Unmount silently failed.
	if hung {
		// A mount service that does not know the mount leaves it, without
		// an error. If it did unmount, nothing is mounted there any more.
		// The containers still have the mount: it must fail there, or they
		// are not given the new one.
		if err := forceUnmount(stagingPath); err == nil {
			glog.Warningf("health monitor: detached the hung staging mount for volume %s at %s", volumeID, stagingPath)
		} else if !errors.Is(err, syscall.EINVAL) && !os.IsNotExist(err) {
			glog.Errorf("health monitor: detaching hung staging mount %s for volume %s failed: %v; aborting recovery", stagingPath, volumeID, err)
			return false
		}
		resetStatfsProbe(stagingPath)
	} else if notMnt, err := isLikelyNotMountPointFn(stagingPath); err == nil && !notMnt {
		// A dead FUSE still looks mounted: the kernel keeps the entry and
		// serves statx from cached inode attributes, so only a probe that
		// reaches the daemon tells them apart. A dead mount serves no
		// I/O, so detaching it before cleanup cannot delete remote data.
		if !isDeadMount(stagingPath) {
			glog.Errorf("health monitor: refusing to clean up staging path %s for volume %s — still a mount point; aborting recovery to avoid data deletion", stagingPath, volumeID)
			return false
		}
		glog.Warningf("health monitor: staging mount for volume %s at %s is dead; detaching it before cleanup", volumeID, stagingPath)
		if err := lazyUnmount(stagingPath); err != nil {
			glog.Errorf("health monitor: detaching dead staging mount %s for volume %s failed: %v; aborting recovery", stagingPath, volumeID, err)
			return false
		}
		resetStatfsProbe(stagingPath)
	}

	// Step 2: Clean up stale staging path
	if err := ns.cleanupStagingFn(stagingPath); err != nil {
		glog.Errorf("health monitor: failed to cleanup stale staging for volume %s: %v", volumeID, err)
		return false
	}
	// Someone else may have detached the old mount, with a probe still in it.
	resetStatfsProbe(stagingPath)

	// Step 3: Re-stage with a fresh FUSE mount.
	newVol, err := ns.stageNewVolume(volumeID, stagingPath, vol.volContext, vol.readOnly)
	if err != nil {
		glog.Errorf("health monitor: failed to re-stage volume %s: %v", volumeID, err)
		return false
	}

	// Step 4: Tear down stale publish binds. Volume.Publish short-circuits
	// on any pre-existing mount, so track which were actually unmounted —
	// re-publishing onto a stale bind would falsely claim success against
	// the dead FUSE.
	unmounted := make(map[string]bool, len(publishes))
	for _, p := range publishes {
		glog.Infof("health monitor: unmounting stale publish path %s for volume %s", p.path, volumeID)
		unmounted[p.path] = ns.tearDownStalePublishBind(p.path, volumeID)
	}

	// Step 5: Re-bind publish paths. Track failures and successes
	// separately so container-side mounts still get fixed for paths
	// that did recover.
	var failed, recovered []publishInfo
	for _, p := range publishes {
		newVol.AddPublishPath(p.path, p.readOnly)
		if !unmounted[p.path] {
			failed = append(failed, p)
			continue
		}
		glog.Infof("health monitor: re-publishing %s for volume %s", p.path, volumeID)
		if err := newVol.Publish(stagingPath, p.path, p.readOnly); err != nil {
			glog.Errorf("health monitor: failed to re-publish %s for volume %s: %v", p.path, volumeID, err)
			failed = append(failed, p)
		} else {
			recovered = append(recovered, p)
		}
	}

	// Step 6: Replace the volume in the map
	newVol.takePodMounts(vol)
	// retryPublishPaths binds the failed paths later, and then needs the
	// device that their containers still show.
	for _, p := range failed {
		if device := containerDevice(p.path); device != "" {
			newVol.deadMountDevices.Store(p.path, device)
		}
	}
	ns.volumes.Store(volumeID, newVol)
	// The new mount belongs to the current mount service. Record that, so
	// a restart does not look for it at the service of the old mount.
	if err := ns.saveMountState(newVol); err != nil {
		glog.Warningf("mount state: could not record the recovered mount of volume %s: %v", volumeID, err)
	}

	// Step 7: Replace stale FUSE mounts inside pod containers (rprivate
	// propagation blocks host-side changes from reaching them).
	// Device-keyed so we never touch another volume's mount in the
	// same pod. Without oldDevice there is no safe identifier and no
	// automatic retry: hasUnhealthyPublishPath only sees the (now
	// healthy) host bind, so containers stay broken until pod restart.
	unknownDevice := false
	unreplaced := 0
	for _, p := range recovered {
		device := containerDevice(p.path)
		if device == "" {
			unknownDevice = true
			continue
		}
		unreplaced += remountInContainersFn(p.path, stagingPath, device, p.readOnly)
	}
	if unknownDevice {
		glog.Errorf("health monitor: container-side remount for volume %s could not run — no device captured for the old FUSE mount; affected pods will need to be restarted manually because hasUnhealthyPublishPath only sees the (now healthy) host bind", volumeID)
	}
	// Nothing retries these either: the host binds are healthy again.
	if unreplaced > 0 {
		glog.Warningf("health monitor: volume %s recovered on the node, but %d container mount(s) could not be replaced; their pods must be restarted", volumeID, unreplaced)
	}

	if len(failed) > 0 {
		glog.Warningf("health monitor: volume %s recovered with %d publish path failure(s); retryPublishPaths will retry on the next sweep", volumeID, len(failed))
		return true
	}
	if unknownDevice || unreplaced > 0 {
		return true
	}

	glog.Infof("health monitor: volume %s successfully recovered", volumeID)
	return true
}
