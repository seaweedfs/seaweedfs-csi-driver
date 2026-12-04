package driver

import (
	"errors"
	"net"
	"sort"
	"time"

	"github.com/seaweedfs/seaweedfs-csi-driver/pkg/mountmanager"
	"github.com/seaweedfs/seaweedfs/weed/glog"
)

// takeoverBackoff is how long a volume is left alone after a takeover of one
// of its mounts failed. A refusal comes from the running weed (other options,
// a blocked lock request, a failing flush), and it can stall the mount for a
// while after the pause began, so the same attempt is not repeated at once.
var takeoverBackoff = 10 * time.Minute

// takeoverInterval is how often the background loop takes one mount over.
var takeoverInterval = 10 * time.Second

// handoverProbeTimeout bounds the probe of a handover socket.
const handoverProbeTimeout = time.Second

// errTakeoverSkipped is returned when no takeover was tried: they are off, the
// volume is not held by another mount service, it is in a backoff, or the
// weed that holds the mount does not answer on its handover socket.
var errTakeoverSkipped = errors.New("no takeover tried")

// probeHandover reports whether the weed mount that listens on localSocket
// answers on its handover socket. A connection that is closed before it sends
// anything is a probe, which weed does not log as an error. A weed without
// the handover has no such socket, and a new weed mount would then unmount
// the live mount before it mounts it again, so no takeover is asked for.
func probeHandover(localSocket string) error {
	conn, err := net.DialTimeout("unix", mountmanager.HandoverSocketPath(localSocket), handoverProbeTimeout)
	if err != nil {
		return err
	}
	return conn.Close()
}

// serviceHandsOver reports whether the mount service at endpoint, which holds
// a mount, leaves that mount alone after its weed has handed it over. An older
// service unmounts the target of every weed mount process that exits, so a
// takeover of its mount would end with the mount detached. The answer is kept
// per endpoint; a service that cannot be asked is asked again next time.
func (ns *NodeServer) serviceHandsOver(endpoint string) bool {
	if endpoint == "" {
		return false
	}
	if known, ok := ns.takeoverCapable.Load(endpoint); ok {
		return known.(bool)
	}
	client, err := mountmanager.NewClient(endpoint)
	if err != nil {
		return false
	}
	capable, err := client.SupportsTakeover()
	if err != nil {
		glog.V(1).Infof("cannot ask the mount service at %s whether it supports takeovers: %v", endpoint, err)
		return false
	}
	ns.takeoverCapable.Store(endpoint, capable)
	if !capable {
		glog.Warningf("the mount service at %s predates takeovers and would unmount a mount after its weed handed it over: its mounts are not taken over and end with their pods", endpoint)
	}
	return capable
}

func (ns *NodeServer) takeoverEnabled() bool {
	return ns.Driver.MountTakeover && !ns.takeoverUnsupported.Load()
}

func (ns *NodeServer) inTakeoverBackoff(volumeID string) bool {
	until, ok := ns.takeoverBackoffs.Load(volumeID)
	return ok && time.Now().Before(until.(time.Time))
}

// takeOver asks the current mount service to take over the mount at target
// from the weed mount process that serves it, with the arguments that
// build selects: a staging mount or a pod mount of the volume, whose weed
// listens on localSocket. A failure puts the volume in a backoff. The caller
// holds the volume lock and has checked that takeovers are on, that the
// volume is not in a backoff and that the old weed answers the probe.
func (ns *NodeServer) takeOver(vol *Volume, target, localSocket string, build func(takeoverMounter) (Unmounter, error), readOnly bool) (Unmounter, error) {
	if vol.volContext == nil {
		return nil, errTakeoverSkipped
	}
	mounter, _, capacity, hasCapacity, err := ns.prepareMount(vol.VolumeId, vol.volContext, readOnly)
	if err == nil {
		tm, ok := mounter.(takeoverMounter)
		if !ok {
			return nil, errTakeoverSkipped
		}
		var unmounter Unmounter
		if unmounter, err = build(tm); err == nil {
			// As after a stage. The mount is live and in use, so a quota
			// that cannot be set is not worth unmounting it for: the new
			// weed got the same capacity in -collectionQuotaMB.
			if hasCapacity {
				if qerr := setQuota(localSocket, capacity); qerr != nil {
					glog.Warningf("volume %s: the mount at %s was taken over, but its quota could not be set: %v", vol.VolumeId, target, qerr)
				}
			}
			return unmounter, nil
		}
	}
	if errors.Is(err, mountmanager.ErrTakeoverUnsupported) {
		if ns.takeoverUnsupported.CompareAndSwap(false, true) {
			glog.Warningf("the mount service at %s does not support takeovers; mounts of other mount services stay where they are until their pods end", ns.Driver.mountEndpoint)
		}
		return nil, err
	}
	ns.takeoverBackoffs.Store(vol.VolumeId, time.Now().Add(takeoverBackoff))
	glog.Warningf("volume %s: taking over the mount at %s failed, the mount service that holds it keeps it, and takeovers of the volume wait %v: %v", vol.VolumeId, target, takeoverBackoff, err)
	return nil, err
}

// takeOverStaging moves the staging mount of a volume that another mount
// service holds to the current one, through the weed handover. On success the
// current service holds the mount and the volume records it. The caller holds
// the volume lock. It returns errTakeoverSkipped when it did not try, and the
// reason when the takeover failed.
func (ns *NodeServer) takeOverStaging(vol *Volume) error {
	if !ns.takeoverEnabled() || vol.StagedPath == "" || !ns.stagedByOtherService(vol) {
		return errTakeoverSkipped
	}
	return ns.takeOverStagingOfOther(vol)
}

// takeOverStagingOfOther is takeOverStaging for a staging mount that the
// caller has found to be another service's.
func (ns *NodeServer) takeOverStagingOfOther(vol *Volume) error {
	if !ns.takeoverEnabled() || ns.inTakeoverBackoff(vol.VolumeId) || !ns.serviceHandsOver(vol.mountEndpoint) {
		return errTakeoverSkipped
	}
	socket := GetLocalSocket(ns.Driver.volumeSocketDir, vol.VolumeId)
	if err := probeHandover(socket); err != nil {
		return errTakeoverSkipped
	}
	from := vol.mountEndpoint
	unmounter, err := ns.takeOver(vol, vol.StagedPath, socket, func(m takeoverMounter) (Unmounter, error) {
		return m.Takeover(vol.StagedPath)
	}, vol.readOnly)
	if err != nil {
		return err
	}
	vol.unmounter, vol.adopted = unmounter, false
	vol.mountEndpoint = ns.Driver.mountEndpoint
	glog.Infof("volume %s: the mount service at %s took over the mount at %s from %q", vol.VolumeId, ns.Driver.mountEndpoint, vol.StagedPath, from)
	if err := ns.saveMountState(vol); err != nil {
		glog.Warningf("mount state: could not record the takeover of the staging mount of volume %s: %v", vol.VolumeId, err)
	}
	return nil
}

// takeOverPodMount is takeOverStaging for the pod mount at target, which the
// mount state records for another mount service.
func (ns *NodeServer) takeOverPodMount(vol *Volume, target string, pm *podMount) error {
	if !ns.takeoverEnabled() || pm.mountEndpoint == ns.Driver.mountEndpoint || ns.inTakeoverBackoff(vol.VolumeId) || !ns.serviceHandsOver(pm.mountEndpoint) {
		return errTakeoverSkipped
	}
	socket := GetLocalSocket(ns.Driver.volumeSocketDir, podMountName(vol.VolumeId, target))
	if err := probeHandover(socket); err != nil {
		return errTakeoverSkipped
	}
	// The arguments have to be those of the running mount, which are
	// read-only if the volume or the pod's publish is.
	readOnly := vol.readOnly
	if publishRO, ok := vol.publishPaths.Load(target); ok && publishRO.(bool) {
		readOnly = true
	}
	from := pm.mountEndpoint
	unmounter, err := ns.takeOver(vol, target, socket, func(m takeoverMounter) (Unmounter, error) {
		return m.TakeoverForPod(target)
	}, readOnly)
	if err != nil {
		return err
	}
	pm.unmounter = unmounter
	pm.mountEndpoint = ns.Driver.mountEndpoint
	glog.Infof("volume %s: the mount service at %s took over the pod mount at %s from %s", vol.VolumeId, ns.Driver.mountEndpoint, target, from)
	if err := ns.saveMountState(vol); err != nil {
		glog.Warningf("mount state: could not record the takeover of the pod mount of volume %s at %s: %v", vol.VolumeId, target, err)
	}
	return nil
}

// startTakeoverLoop moves the mounts that the previous mount service still
// holds to the current one, one at a time, every interval until stopCh
// closes. It does nothing unless takeovers are on and a previous mount
// service is named.
func (ns *NodeServer) startTakeoverLoop(interval time.Duration) {
	previous := ns.Driver.PreviousMountEndpoint
	if !ns.Driver.MountTakeover || previous == "" || previous == ns.Driver.mountEndpoint {
		return
	}
	ns.takeoverWg.Add(1)
	go func() {
		defer ns.takeoverWg.Done()
		glog.Infof("mount takeover started: moving the mounts of the previous mount service %s to %s, one every %v", previous, ns.Driver.mountEndpoint, interval)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		idle := false
		for {
			select {
			case <-ticker.C:
				idle = ns.takeoverStep(idle)
			case <-ns.stopCh:
				return
			}
		}
	}()
}

// takeoverStep runs one tick of the loop and returns whether the previous
// mount service holds nothing now. The line that says so is logged when that
// becomes true, not at every tick; wasIdle is the result of the tick before.
func (ns *NodeServer) takeoverStep(wasIdle bool) (idle bool) {
	held := ns.runTakeoverTick()
	// Asked at every tick, also while mounts are held: it logs the mounts
	// the previous service holds without a record, which nothing moves.
	previousEmpty := ns.previousServiceHoldsNothing()
	idle = !held && previousEmpty
	if idle && !wasIdle {
		logf := ns.takeoverLogf
		if logf == nil {
			logf = glog.Infof
		}
		logf("the previous mount service %s holds no mounts on this node", ns.Driver.PreviousMountEndpoint)
	}
	return idle
}

// previousServiceHoldsNothing asks the previous mount service which mounts it
// holds. Only its answer can say that it holds none, since the node plugin
// knows only the mounts it has records for, and a failed question says
// nothing. A mount that the service holds and the node plugin has no record
// of is logged once: nothing moves it, and the service has to stay until it
// ends.
func (ns *NodeServer) previousServiceHoldsNothing() bool {
	previous := ns.Driver.PreviousMountEndpoint
	list := ns.listMountsFn
	if list == nil {
		list = func(endpoint string) ([]mountmanager.ListedMount, error) {
			client, err := mountmanager.NewClient(endpoint)
			if err != nil {
				return nil, err
			}
			return client.List()
		}
	}
	mounts, err := list(previous)
	if err != nil {
		glog.V(1).Infof("cannot ask the previous mount service %s for its mounts: %v", previous, err)
		return false
	}
	for _, m := range mounts {
		if ns.tracksMount(m.VolumeID, m.TargetPath) {
			continue
		}
		if _, logged := ns.untrackedLogged.LoadOrStore(m.TargetPath, true); !logged {
			glog.Warningf("the previous mount service %s holds the mount of volume %s at %s, which this node plugin has no record of: it is not taken over, and that service has to stay until the mount ends", previous, m.VolumeID, m.TargetPath)
		}
	}
	return len(mounts) == 0
}

// tracksMount reports whether the node plugin has a record of the mount of the
// volume at target: its staging mount or one of its pod mounts.
func (ns *NodeServer) tracksMount(volumeID, target string) bool {
	tracked, ok := ns.volumes.Load(volumeID)
	if !ok {
		return false
	}
	vol := tracked.(*Volume)
	if vol.StagedPath == target {
		return true
	}
	_, ok = vol.podMounts.Load(target)
	return ok
}

// runTakeoverTick wraps takeoverTick with panic recovery, as the other
// background loops do. A tick that panicked counts as one with mounts left.
func (ns *NodeServer) runTakeoverTick() (held bool) {
	defer func() {
		if r := recover(); r != nil {
			glog.Errorf("mount takeover: recovered from panic: %v", r)
			held = true
		}
	}()
	return ns.takeoverTick()
}

// takeoverTick takes over at most one mount that another mount service holds,
// and reports whether any such mount is left or may be left: one that was
// just moved, one in a backoff or without an answering old weed, and a volume
// that is busy with another request.
func (ns *NodeServer) takeoverTick() (held bool) {
	var ids []string
	ns.volumes.Range(func(id, _ any) bool {
		ids = append(ids, id.(string))
		return true
	})
	sort.Strings(ids)
	for _, id := range ids {
		mutex := ns.getVolumeMutex(id)
		if !mutex.TryLock() {
			// A request on the volume is running; look again next tick.
			held = true
			continue
		}
		volumeHeld, moved := func() (bool, bool) {
			// A panic in there is recovered by runTakeoverTick: the
			// volume lock must not stay taken.
			defer mutex.Unlock()
			return ns.takeoverVolume(id)
		}()
		held = held || volumeHeld
		if moved {
			return true
		}
	}
	return held
}

// takeoverVolume takes over the first mount of the volume that another mount
// service holds. The caller holds the volume lock.
func (ns *NodeServer) takeoverVolume(id string) (held, moved bool) {
	tracked, ok := ns.volumes.Load(id)
	if !ok {
		return false, false
	}
	vol := tracked.(*Volume)
	if vol.StagedPath != "" && vol.mountEndpoint != ns.Driver.mountEndpoint {
		// One question, whose answer decides: who holds the mount is unknown
		// until the current service answers, and then it counts as held.
		if mounted, err := ns.mountedByCurrentService(id, vol.StagedPath); err != nil {
			held = true
		} else {
			before := vol.mountEndpoint
			if ns.settleStagingOwner(vol, mounted) {
				held = true
				if ns.takeOverStagingOfOther(vol) == nil {
					return true, true
				}
			} else if vol.mountEndpoint != before {
				// The current service holds the mount already, as after a
				// restart in the middle of a takeover.
				if err := ns.saveMountState(vol); err != nil {
					glog.Warningf("mount state: could not record the staging mount of volume %s: %v", id, err)
				}
			}
		}
	}
	var targets []string
	vol.podMounts.Range(func(target, pm any) bool {
		if pm.(*podMount).mountEndpoint != ns.Driver.mountEndpoint {
			targets = append(targets, target.(string))
		}
		return true
	})
	sort.Strings(targets)
	for _, target := range targets {
		tracked, ok := vol.podMounts.Load(target)
		if !ok {
			continue
		}
		pm := tracked.(*podMount)
		// The current service may hold the mount already, as after a restart
		// in the middle of a takeover: then the record follows it. Until the
		// current service answers, the mount counts as held.
		current, err := ns.mountedByCurrentService(id, target)
		if err == nil && current {
			if unmounter, uerr := ns.existingMountUnmounter(id, target, ns.Driver.mountEndpoint); uerr == nil {
				pm.unmounter, pm.mountEndpoint = unmounter, ns.Driver.mountEndpoint
				glog.Infof("volume %s: the current mount service holds the pod mount at %s already", id, target)
				if serr := ns.saveMountState(vol); serr != nil {
					glog.Warningf("mount state: could not record the pod mount of volume %s at %s: %v", id, target, serr)
				}
				continue
			}
		}
		held = true
		if err != nil {
			continue
		}
		if ns.takeOverPodMount(vol, target, pm) == nil {
			return true, true
		}
	}
	return held, false
}

// currentStagingState asks the current mount service, with one question,
// whether it holds the mount of the volume at target and whether it is still
// taking it over.
func (ns *NodeServer) currentStagingState(volumeID, target string) (held, pending bool, err error) {
	if ns.mountedFn != nil || ns.takeoverPendingFn != nil {
		if ns.mountedFn != nil {
			if held, err = ns.mountedFn(volumeID, target); err != nil {
				return false, false, err
			}
		}
		if ns.takeoverPendingFn != nil {
			pending, err = ns.takeoverPendingFn(volumeID, target)
		}
		return held, pending, err
	}
	client, err := mountmanager.NewClient(ns.Driver.mountEndpoint)
	if err != nil {
		return false, false, err
	}
	resp, err := client.Mounted(&mountmanager.MountedRequest{VolumeID: volumeID, TargetPath: target})
	if err != nil {
		return false, false, err
	}
	return resp.Mounted, resp.TakingOver, nil
}
