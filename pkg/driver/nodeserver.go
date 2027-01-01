package driver

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/seaweedfs/seaweedfs-csi-driver/pkg/mountmanager"
	"github.com/seaweedfs/seaweedfs/weed/glog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/mount-utils"
)

// MounterFactory creates a Mounter for a volume. It is a field on NodeServer
// so tests can substitute a fake that does not touch the real mount service.
type MounterFactory func(volumeID string, readOnly bool, driver *SeaweedFsDriver, volContext map[string]string) (Mounter, error)

// CapacityFn resolves the desired capacity (bytes) for a volume from the
// orchestrator. Tests can replace this to avoid real Kubernetes API calls.
type CapacityFn func(volumeID string) (int64, error)

// BindMountFn performs a bind mount of source onto target, optionally
// read-only. Used by Volume.Publish and overridden in tests.
type BindMountFn func(source, target string, readOnly bool) error

// HealthCheckFn reports whether a staging path has a live, responsive FUSE
// mount. Overridden in tests to simulate a crashed mount.
type HealthCheckFn func(stagingPath string) bool

// NodeLabelsFn returns the labels of the node the driver runs on. Tests can
// replace this to avoid real Kubernetes API calls.
type NodeLabelsFn func(nodeName string) (map[string]string, error)

type NodeServer struct {
	csi.UnimplementedNodeServer

	Driver *SeaweedFsDriver

	// information about the managed volumes
	volumes       sync.Map
	volumeMutexes *KeyMutex
	activeStats   sync.Map

	// stagingPathMutexes keep the orphan sweep off a staging path while a
	// stage mounts it and before the volume is tracked.
	stagingPathMutexes KeyMutex

	// stopCh signals the health monitor goroutine to stop. Guarded by
	// stopOnce so NodeCleanup is safe to call from multiple shutdown paths.
	stopCh   chan struct{}
	stopOnce sync.Once

	// recoveryWg tracks in-flight per-volume recovery goroutines spawned
	// by checkAndRecoverVolumes. Tests can wait on it after driving a
	// sweep to synchronize on the recovery work.
	recoveryWg sync.WaitGroup

	// sweeperWg lets NodeCleanup wait for the orphan sweeper to exit.
	sweeperWg sync.WaitGroup

	// activeRecoveries holds the volumeIDs that currently have a
	// recovery goroutine in flight, used to prevent successive sweeps
	// from piling up new recovery goroutines on top of a hung one.
	activeRecoveries sync.Map // map[string]struct{}

	// Injectable factories / operations (overridden in tests).
	mounterFactory    MounterFactory
	capacityFn        CapacityFn
	isHealthyFn       HealthCheckFn
	cleanupStagingFn  func(stagingPath string) error
	unmountFn         func(path string) error
	bindMountFn       BindMountFn
	nodeLabelsFn      NodeLabelsFn
	readVolumeUsageFn func(path string) (*volumeUsage, error)

	// vacLoader reads the persisted VolumeAttributesClass parameters for a
	// volume. Nil means the default filer-backed store.
	vacLoader func(ctx context.Context, volumeID string) (map[string]string, error)

	// isMountPointFn reports whether a path is a mount point (injectable for tests).
	isMountPointFn func(path string) (bool, error)

	// takeoverPendingFn asks the current mount service whether a takeover of
	// the mount at a target is still in progress (injectable for tests; nil
	// asks the service).
	takeoverPendingFn func(volumeID, targetPath string) (bool, error)
	// mountedFn asks the current mount service whether it holds a mount of
	// a volume at a target (injectable for tests).
	mountedFn func(volumeID, targetPath string) (bool, error)

	// fuseMountsFn lists the FUSE mounts that the node plugin sees, mount
	// point to device (injectable for tests).
	fuseMountsFn func() (map[string]string, error)

	mountPointProbes sync.Map // map[string]*mountPointProbe

	// takeoverBackoffs holds, per volume ID, until when a failed takeover
	// leaves the volume alone (time.Time).
	takeoverBackoffs sync.Map
	// takeoverUnsupported is set once the current mount service answered a
	// takeover request with 404: takeovers are then off for the process.
	takeoverUnsupported atomic.Bool
	// takeoverCapable holds, per mount service endpoint, whether that service
	// leaves a mount alone after its weed handed it over (bool).
	takeoverCapable sync.Map
	// takeoverLogf logs the line of the takeover loop that says the previous
	// mount service holds nothing (injectable for tests; nil logs it).
	takeoverLogf func(format string, args ...any)
	// takeoverWg lets NodeCleanup wait for the takeover loop to exit.
	takeoverWg sync.WaitGroup
	// listMountsFn asks a mount service for the mounts it holds
	// (injectable for tests; nil asks the service).
	listMountsFn func(endpoint string) ([]mountmanager.ListedMount, error)
	// untrackedLogged holds the targets of mounts of the previous service
	// that the node plugin has no record of, once each is logged.
	untrackedLogged sync.Map
}

func (ns *NodeServer) loadPersistedVolumeAttributes(ctx context.Context, volumeID string) (map[string]string, error) {
	if ns.vacLoader != nil {
		return ns.vacLoader(ctx, volumeID)
	}
	store, err := newFilerVacStore(ns.Driver.filers)
	if err != nil {
		return nil, err
	}
	return store.Read(ctx, volumeID)
}

var _ = csi.NodeServer(&NodeServer{})

func (ns *NodeServer) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	// mount the fs here
	stagingTargetPath := req.GetStagingTargetPath()

	glog.Infof("node stage volume %s to %s", volumeID, stagingTargetPath)

	// Check arguments
	if req.GetVolumeCapability() == nil {
		return nil, status.Error(codes.InvalidArgument, "Volume capability missing in request")
	}
	if err := refuseRawBlock(req.GetVolumeCapability()); err != nil {
		return nil, err
	}
	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}
	if stagingTargetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "Target path missing in request")
	}

	stagingTargetPath = filepath.Clean(stagingTargetPath)

	volumeMutex := ns.getVolumeMutex(volumeID)
	volumeMutex.Lock()
	defer volumeMutex.Unlock()
	stagingMutex := ns.getStagingPathMutex(stagingTargetPath)
	stagingMutex.Lock()
	defer stagingMutex.Unlock()

	// The volume has been staged and is in memory cache.
	if volume, ok := ns.volumes.Load(volumeID); ok {
		// The record can outlive its staging mount: an unstage whose weed
		// mount did not stop in time keeps it, and so does a weed mount that
		// died. Answering "staged" then lets kubelet publish the bare staging
		// directory, and the pod starts on an empty volume before the health
		// monitor repairs it. Replace the mount first, as the monitor would;
		// until that works, fail the stage so kubelet retries it.
		if vol := volume.(*Volume); vol.StagedPath != "" && filepath.Clean(vol.StagedPath) == stagingTargetPath && !ns.checkHealth(stagingTargetPath) {
			glog.Warningf("volume %s is recorded as staged at %s, but its staging mount is not healthy; replacing it", volumeID, stagingTargetPath)
			if vol.volContext == nil {
				// rebuilt from an existing mount after a restart
				vol.volContext = cloneVolumeContext(req.GetVolumeContext())
				vol.readOnly = isVolumeReadOnly(req)
			}
			if !ns.replaceDeadStaging(volumeID, vol) {
				return nil, status.Errorf(codes.Internal, "volume %s is recorded as staged at %s, but its staging mount is not healthy and could not be replaced yet", volumeID, stagingTargetPath)
			}
			volume, _ = ns.volumes.Load(volumeID)
		}
		if err := ns.saveMountState(volume.(*Volume)); err != nil {
			return nil, status.Errorf(codes.Internal, "saving mount state: %v", err)
		}
		glog.Infof("volume %s has been already staged", volumeID)
		return &csi.NodeStageVolumeResponse{}, nil
	}

	// Phase 2 Enhancement: Check if staging path exists but is stale/corrupted
	// This handles cases where:
	// 1. The CSI driver restarted and lost its in-memory state
	// 2. The FUSE process died leaving a stale mount
	if isStagingPathHealthy(stagingTargetPath) {
		// The staging path is healthy - rebuild the cache from the existing mount
		// This preserves the existing FUSE mount and avoids disrupting any published volumes
		glog.Infof("volume %s has existing healthy mount at %s, rebuilding cache", volumeID, stagingTargetPath)
		volume, err := ns.rebuildVolumeFromStaging(volumeID, stagingTargetPath, "")
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		volume.volContext = cloneVolumeContext(req.GetVolumeContext())
		volume.readOnly = isVolumeReadOnly(req)
		ns.volumes.Store(volumeID, volume)
		if err := ns.saveMountState(volume); err != nil {
			return nil, status.Errorf(codes.Internal, "saving mount state: %v", err)
		}
		glog.Infof("volume %s cache rebuilt from existing staging at %s", volumeID, stagingTargetPath)
		return &csi.NodeStageVolumeResponse{}, nil
	}

	// Check if there's a stale/corrupted mount that needs cleanup
	if _, err := os.Stat(stagingTargetPath); err == nil || mount.IsCorruptedMnt(err) {
		glog.Infof("volume %s has stale staging path at %s, cleaning up", volumeID, stagingTargetPath)
		if err := cleanupStaleStagingPath(stagingTargetPath); err != nil {
			ns.removeVolumeMutex(volumeID)
			return nil, status.Errorf(codes.Internal, "failed to cleanup stale staging path %s: %v", stagingTargetPath, err)
		}
	}

	volContext := req.GetVolumeContext()
	readOnly := isVolumeReadOnly(req)

	volume, err := ns.stageNewVolume(volumeID, stagingTargetPath, volContext, readOnly)
	if err != nil {
		// node stage is unsuccessful
		ns.removeVolumeMutex(volumeID)

		if os.IsPermission(err) {
			return nil, status.Error(codes.PermissionDenied, err.Error())
		}
		if strings.Contains(err.Error(), "invalid argument") {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		return nil, status.Error(codes.Internal, err.Error())
	}

	ns.volumes.Store(volumeID, volume)
	if err := ns.saveMountState(volume); err != nil {
		return nil, status.Errorf(codes.Internal, "saving mount state: %v", err)
	}
	glog.Infof("volume %s successfully staged to %s", volumeID, stagingTargetPath)

	return &csi.NodeStageVolumeResponse{}, nil
}

func (ns *NodeServer) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	targetPath := req.GetTargetPath()
	stagingTargetPath := req.GetStagingTargetPath()

	glog.Infof("node publish volume %s to %s", volumeID, targetPath)

	// Check arguments
	if req.GetVolumeCapability() == nil {
		return nil, status.Error(codes.InvalidArgument, "Volume capability missing in request")
	}
	if err := refuseRawBlock(req.GetVolumeCapability()); err != nil {
		return nil, err
	}
	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}
	if targetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "Target path missing in request")
	}
	if stagingTargetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "Staging target path missing in request")
	}

	stagingTargetPath = filepath.Clean(stagingTargetPath)
	targetPath = filepath.Clean(targetPath)

	volumeMutex := ns.getVolumeMutex(volumeID)
	volumeMutex.Lock()
	defer volumeMutex.Unlock()

	volume, ok := ns.volumes.Load(volumeID)
	if !ok {
		// Phase 1: Self-healing for missing volume cache
		// This handles the case where the CSI driver restarted and lost its in-memory state,
		// but kubelet thinks the volume is already staged and directly calls NodePublishVolume.
		glog.Infof("volume %s not found in cache, attempting self-healing", volumeID)
		stagingMutex := ns.getStagingPathMutex(stagingTargetPath)
		stagingMutex.Lock()
		defer stagingMutex.Unlock()

		if isStagingPathHealthy(stagingTargetPath) {
			// The staging path is healthy - rebuild volume cache from existing mount
			glog.Infof("volume %s has healthy staging at %s, rebuilding cache", volumeID, stagingTargetPath)
			rebuiltVol, err := ns.rebuildVolumeFromStaging(volumeID, stagingTargetPath, "")
			if err != nil {
				return nil, status.Error(codes.Internal, err.Error())
			}
			rebuiltVol.volContext = cloneVolumeContext(req.GetVolumeContext())
			rebuiltVol.readOnly = isPublishVolumeReadOnly(req)
			volume = rebuiltVol
			ns.volumes.Store(volumeID, volume)
		} else {
			// The staging path is not healthy - we need to re-stage the volume
			// This requires volume context which we have from the request
			glog.Infof("volume %s staging path %s is not healthy, re-staging", volumeID, stagingTargetPath)

			// Clean up stale staging path if it exists
			if err := cleanupStaleStagingPath(stagingTargetPath); err != nil {
				ns.removeVolumeMutex(volumeID)
				return nil, status.Errorf(codes.Internal, "failed to cleanup stale staging path %s: %v", stagingTargetPath, err)
			}

			// Re-stage the volume using the shared helper
			volContext := req.GetVolumeContext()
			readOnly := isPublishVolumeReadOnly(req)

			newVolume, err := ns.stageNewVolume(volumeID, stagingTargetPath, volContext, readOnly)
			if err != nil {
				ns.removeVolumeMutex(volumeID)
				return nil, status.Errorf(codes.Internal, "failed to re-stage volume: %v", err)
			}

			ns.volumes.Store(volumeID, newVolume)
			volume = newVolume
			glog.Infof("volume %s successfully re-staged to %s", volumeID, stagingTargetPath)
		}
	}

	// When pod uses a volume in read-only mode, k8s will automatically
	// mount the volume as a read-only file system. The mountOptions of the
	// PersistentVolume arrive as mount flags.
	readOnly := req.GetReadonly()
	if !readOnly && slices.Contains(req.GetVolumeCapability().GetMount().GetMountFlags(), "ro") {
		// A pod keeps the writable mount of a driver that did not read the flags.
		writable, err := isMountedWritableFn(targetPath)
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		readOnly = !writable
	}
	vol := volume.(*Volume)
	if _, own := vol.podMounts.Load(targetPath); vol.stagingLost && !own {
		return nil, status.Errorf(codes.Unavailable, "volume %s is not staged at %s until recovery mounts it again", volumeID, stagingTargetPath)
	}
	if recorded, ok := vol.publishPaths.Load(targetPath); ok && recorded.(bool) != readOnly && recorded.(bool) != req.GetReadonly() {
		return nil, status.Errorf(codes.AlreadyExists, "volume %s is published at %s with readonly=%v", volumeID, targetPath, recorded)
	}
	source, err := ns.publish(vol, stagingTargetPath, targetPath, readOnly)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	// A repair that had not finished left the pod's containers with the dead
	// mount it recorded. They get this mount now: the monitor would not, as
	// the path is healthy again.
	if device, pending := vol.deadMountDevices.Load(targetPath); pending {
		replaceDeadContainerMounts(targetPath, source, device.(string), readOnly)
		vol.deadMountDevices.Delete(targetPath)
	}
	vol.AddPublishPath(targetPath, readOnly)
	if err := ns.saveMountState(vol); err != nil {
		return nil, status.Errorf(codes.Internal, "saving mount state: %v", err)
	}

	glog.Infof("volume %s successfully published to %s", volumeID, targetPath)
	return &csi.NodePublishVolumeResponse{}, nil
}

// rebuildVolumeFromStaging tracks an existing mount after the node plugin
// restarts. The mount service may still own the weed mount process.
// mountEndpoint names the mount service that started the mount, which can
// differ from the one the node plugin now mounts through. If it is empty,
// the owner is not known and the current mount service is asked.
func (ns *NodeServer) rebuildVolumeFromStaging(volumeID string, stagingPath string, mountEndpoint string) (*Volume, error) {
	unmounter, err := ns.existingMountUnmounter(volumeID, stagingPath, mountEndpoint)
	if err != nil {
		return nil, err
	}
	return &Volume{
		VolumeId:      volumeID,
		StagedPath:    stagingPath,
		driver:        ns.Driver,
		mountEndpoint: mountEndpoint,
		localSocket:   mountmanager.LocalSocketPath(ns.Driver.volumeSocketDir, volumeID),
		bindMountFn:   ns.bindMountFn,
		unmounter:     unmounter,
	}, nil
}

// existingMountUnmounter returns the unmounter of a mount that this node
// plugin process did not start. The request goes to mountEndpoint, the mount
// service that started the mount, or to the current one if that is not known.
func (ns *NodeServer) existingMountUnmounter(volumeID, targetPath, mountEndpoint string) (Unmounter, error) {
	unmountEndpoint := ns.Driver.mountEndpoint
	if mountEndpoint != "" {
		unmountEndpoint = mountEndpoint
	}
	client, err := mountmanager.NewClient(unmountEndpoint)
	if err != nil {
		return nil, fmt.Errorf("creating mount service client: %w", err)
	}
	return &mountServiceUnmounter{
		client:     client,
		volumeID:   volumeID,
		targetPath: targetPath,
		retired:    unmountEndpoint != ns.Driver.mountEndpoint,
	}, nil
}

// stagedByOtherService reports whether the staging mount of the volume
// belongs to a mount service other than the one the node plugin mounts
// through now. Unless the node plugin made the mount through the current
// service itself, that service is asked: it knows its own mounts, whatever
// the mount state says or lacks. A mount service that cannot be asked, such
// as one without the request, leaves the question open, and the staging
// mount is then used as before. A mount of another service that the mount
// state names no service for is taken to be the previous mount service's,
// if the operator has named one. The caller holds the volume lock.
func (ns *NodeServer) stagedByOtherService(vol *Volume) bool {
	if vol.mountEndpoint == ns.Driver.mountEndpoint {
		return false
	}
	mounted, err := ns.mountedByCurrentService(vol.VolumeId, vol.StagedPath)
	if err != nil {
		glog.Infof("volume %s: cannot ask the mount service whether it holds the mount at %s, using that mount: %v", vol.VolumeId, vol.StagedPath, err)
		return false
	}
	return ns.settleStagingOwner(vol, mounted)
}

// settleStagingOwner records which mount service holds the staging mount of
// the volume, given whether the current service holds it, and reports
// whether another one does. The caller holds the volume lock.
func (ns *NodeServer) settleStagingOwner(vol *Volume, mounted bool) bool {
	if !mounted {
		if previous := ns.Driver.PreviousMountEndpoint; vol.mountEndpoint == "" && previous != "" && previous != ns.Driver.mountEndpoint {
			if unmounter, err := ns.existingMountUnmounter(vol.VolumeId, vol.StagedPath, previous); err == nil {
				glog.Infof("volume %s: no mount service is recorded for the mount at %s, taking it to be the previous one's at %s", vol.VolumeId, vol.StagedPath, previous)
				vol.unmounter = unmounter
				vol.mountEndpoint = previous
			}
		}
		return true
	}
	if unmounter, err := ns.existingMountUnmounter(vol.VolumeId, vol.StagedPath, ns.Driver.mountEndpoint); err == nil {
		vol.unmounter = unmounter
		vol.mountEndpoint = ns.Driver.mountEndpoint
	}
	return false
}

func (ns *NodeServer) mountedByCurrentService(volumeID, targetPath string) (bool, error) {
	if ns.mountedFn != nil {
		return ns.mountedFn(volumeID, targetPath)
	}
	client, err := mountmanager.NewClient(ns.Driver.mountEndpoint)
	if err != nil {
		return false, err
	}
	resp, err := client.Mounted(&mountmanager.MountedRequest{VolumeID: volumeID, TargetPath: targetPath})
	if err != nil {
		return false, err
	}
	return resp.Mounted, nil
}

// publish makes the volume available at the target of a pod and returns the
// path that the target shows: the staging mount for a bind of it, or the
// target itself when the pod gets a mount of its own. A staging mount that
// the current mount service does not hold gets no new pods, so that it can
// end with the pods it has. Once it has none, the volume is staged through
// the current service instead. The caller holds the volume lock.
func (ns *NodeServer) publish(vol *Volume, stagingPath, targetPath string, readOnly bool) (string, error) {
	if _, own := vol.podMounts.Load(targetPath); own {
		return targetPath, ns.mountForPod(vol, targetPath, readOnly)
	}
	if ns.stagedByOtherService(vol) {
		if ns.takeOverStaging(vol) == nil {
			// The current service holds the staging mount now, and the
			// pod binds it like any other.
			return stagingPath, vol.Publish(stagingPath, targetPath, readOnly)
		}
		if !ns.canRestage(vol) {
			if vol.mountEndpoint == ns.Driver.mountEndpoint {
				// Found to be the current service's after all.
				if err := ns.saveMountState(vol); err != nil {
					glog.Warningf("mount state: could not record the staging mount of volume %s: %v", vol.VolumeId, err)
				}
				return stagingPath, vol.Publish(stagingPath, targetPath, readOnly)
			}
			return targetPath, ns.mountForPod(vol, targetPath, readOnly)
		}
		if err := ns.restageVolume(vol); err != nil {
			return "", err
		}
	}
	return stagingPath, vol.Publish(stagingPath, targetPath, readOnly)
}

// canRestage reports whether the staging mount of another mount service can
// make way for one of the current service. No pod may use it, and its mount
// service has to be known and to answer. A mount service unmounts the target
// of a weed mount process after that process has exited. Only the service
// itself can be waited for to finish that; an unmount that comes later would
// detach the mount that has replaced the old one at the staging path. A
// mount whose service is gone is dead, and recovery stages the volume again.
func (ns *NodeServer) canRestage(vol *Volume) bool {
	if vol.mountEndpoint == "" || ns.stagingMountInUse(vol) {
		return false
	}
	// A takeover of the staging mount that the current service has not
	// finished would refuse the new mount, after the old one was stopped.
	// The current service may hold the mount by now, a takeover that timed
	// out having finished since, or still be taking it over: a restage
	// would stop the mount it serves, or be refused after the old one was
	// stopped. One question answers both; without an answer there is no
	// restage. A service that predates the second part answers the first.
	held, pending, err := ns.currentStagingState(vol.VolumeId, vol.StagedPath)
	if err != nil {
		glog.Infof("volume %s: cannot ask the current mount service about the mount at %s, leaving it: %v", vol.VolumeId, vol.StagedPath, err)
		return false
	}
	if held {
		ns.settleStagingOwner(vol, true)
		return false
	}
	if pending {
		glog.Infof("volume %s: the current mount service is still taking over the mount at %s, leaving it", vol.VolumeId, vol.StagedPath)
		return false
	}
	client, err := mountmanager.NewClient(vol.mountEndpoint)
	if err == nil {
		err = client.Ping()
	}
	if err != nil {
		glog.Infof("volume %s: the mount service of the mount at %s does not answer, leaving the mount: %v", vol.VolumeId, vol.StagedPath, err)
	}
	return err == nil
}

// stagingMountInUse reports whether a pod may still use the staging mount:
// a publish path is tracked as a bind of it, or another mount on the node
// shows the same filesystem, which is the test kubelet applies before it
// unstages a volume. That also finds binds this node plugin does not track
// and the subPath binds kubelet makes. If the mounts cannot be listed or
// the staging mount is not among them, the mount counts as in use.
func (ns *NodeServer) stagingMountInUse(vol *Volume) bool {
	bound := false
	vol.publishPaths.Range(func(path, _ any) bool {
		_, own := vol.podMounts.Load(path)
		bound = !own
		return !bound
	})
	if bound {
		return true
	}

	mounts, err := ns.listFuseMounts()
	if err != nil {
		glog.Warningf("volume %s: cannot list the mounts that use %s: %v", vol.VolumeId, vol.StagedPath, err)
		return true
	}
	device := mounts[vol.StagedPath]
	if device == "" {
		return true
	}
	for path, pathDevice := range mounts {
		if pathDevice == device && path != vol.StagedPath {
			return true
		}
	}
	return false
}

// listFuseMounts lists the FUSE mounts that the node plugin sees, mount
// point to device.
func (ns *NodeServer) listFuseMounts() (map[string]string, error) {
	if ns.fuseMountsFn != nil {
		return ns.fuseMountsFn()
	}
	return currentFuseMounts()
}

// fuseMountDevice returns the device of the FUSE mount at path, or "" if
// there is none or the mounts cannot be listed.
func (ns *NodeServer) fuseMountDevice(path string) string {
	mounts, err := ns.listFuseMounts()
	if err != nil {
		glog.Warningf("cannot list the mounts to find the one at %s: %v", path, err)
		return ""
	}
	return mounts[path]
}

// restageVolume moves the staging mount of the volume to the current mount
// service: the mount that another service holds is stopped through that
// service, and the volume is staged again at the same path. The caller holds
// the volume lock and has checked canRestage.
func (ns *NodeServer) restageVolume(vol *Volume) error {
	stagingPath := vol.StagedPath
	glog.Infof("volume %s: no pod uses the mount of another mount service at %s, staging through the current one", vol.VolumeId, stagingPath)
	if err := vol.Unstage(stagingPath); err != nil {
		return err
	}
	fresh, err := ns.stageNewVolume(vol.VolumeId, stagingPath, vol.volContext, vol.readOnly)
	if err != nil {
		// Nothing is mounted at the staging path until recovery stages
		// the volume again, so nothing can be bound from it.
		vol.stagingLost = true
		return fmt.Errorf("staging volume %s through the current mount service: %w", vol.VolumeId, err)
	}
	vol.takeStagingMount(fresh)
	glog.Infof("volume %s: staged again at %s through the current mount service", vol.VolumeId, stagingPath)
	if err := ns.saveMountState(vol); err != nil {
		glog.Warningf("mount state: could not record the new staging mount of volume %s: %v", vol.VolumeId, err)
	}
	return nil
}

// mountForPod publishes the volume to one pod with a mount of its own, at
// the pod's target and through the current mount service. The caller holds
// the volume lock.
func (ns *NodeServer) mountForPod(vol *Volume, targetPath string, readOnly bool) error {
	isMnt, err := checkMount(targetPath)
	if err != nil {
		return err
	}
	var pm *podMount
	tracked, wasTracked := vol.podMounts.Load(targetPath)
	if wasTracked {
		pm = tracked.(*podMount)
	}
	if isMnt && (pm == nil || !pm.quotaFailed) {
		// maybe already mounted?
		return nil
	}

	mounter, _, capacity, hasCapacity, err := ns.prepareMount(vol.VolumeId, vol.volContext, vol.readOnly || readOnly)
	if err != nil {
		return err
	}
	if isMnt && !hasCapacity {
		return fmt.Errorf("volume %s at %s: no capacity to set the quota that failed before", vol.VolumeId, targetPath)
	}
	if !isMnt {
		unmounter, err := mounter.MountForPod(targetPath)
		if err != nil {
			return err
		}
		pm = &podMount{
			unmounter:     unmounter,
			mountEndpoint: ns.Driver.mountEndpoint,
			localSocket:   GetLocalSocket(ns.Driver.volumeSocketDir, podMountName(vol.VolumeId, targetPath)),
			device:        ns.fuseMountDevice(targetPath),
		}
	}
	if hasCapacity {
		if err := setQuota(pm.localSocket, capacity); err != nil {
			glog.Warningf("failed to apply quota for volume %s at %s: %v", vol.VolumeId, targetPath, err)
			unmountErr := ns.unmountForPod(vol.VolumeId, targetPath, pm)
			if unmountErr != nil {
				glog.Errorf("failed to unmount volume %s from %s after quota failure: %v", vol.VolumeId, targetPath, unmountErr)
			}
			// A path that was a pod's mount stays one, so that a repair
			// while staging is unhealthy is retried.
			pm.quotaFailed = unmountErr != nil
			if pm.quotaFailed || wasTracked {
				vol.podMounts.Store(targetPath, pm)
			}
			if pm.quotaFailed {
				if saveErr := ns.saveMountState(vol); saveErr != nil {
					glog.Warningf("mount state: could not record the mount of volume %s at %s that has no quota: %v", vol.VolumeId, targetPath, saveErr)
				}
			}
			return err
		}
	}
	pm.quotaFailed = false
	vol.podMounts.Store(targetPath, pm)
	glog.Infof("volume %s is mounted for the pod at %s: the mount at %s belongs to another mount service", vol.VolumeId, targetPath, vol.StagedPath)
	return nil
}

// unmountForPod stops a pod's own mount through its mount service, checks
// that the target is detached, and removes the mount's local socket and
// cache dir.
func (ns *NodeServer) unmountForPod(volumeID, targetPath string, pm *podMount) error {
	if err := pm.unmounter.Unmount(); err != nil {
		return fmt.Errorf("unmounting volume %s from %s: %w", volumeID, targetPath, err)
	}
	// A restarted mount service can acknowledge Unmount without knowing
	// about the mount. Verify that the target is detached.
	if err := mount.CleanupMountPoint(targetPath, mountutil, true); err != nil {
		return fmt.Errorf("cleaning up %s for volume %s: %w", targetPath, volumeID, err)
	}
	resetStatfsProbe(targetPath)
	CleanupVolumeResources(ns.Driver, podMountName(volumeID, targetPath))
	return nil
}

// isPublishVolumeReadOnly reports whether the staging mount a publish adopts or
// re-stages is read-only. The access mode decides: a read-only publish makes
// only its own bind read-only, and other pods may still write.
func isPublishVolumeReadOnly(req *csi.NodePublishVolumeRequest) bool {
	cap := req.GetVolumeCapability()
	if cap == nil || cap.GetAccessMode() == nil {
		return false
	}
	return isReadOnlyAccessMode(cap.GetAccessMode().Mode)
}

func (ns *NodeServer) NodeUnpublishVolume(ctx context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	targetPath := req.GetTargetPath()
	glog.Infof("node unpublish volume %s from %s", volumeID, targetPath)

	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}

	if targetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "Target path missing in request")
	}

	targetPath = filepath.Clean(targetPath)

	volumeMutex := ns.getVolumeMutex(volumeID)
	volumeMutex.Lock()
	defer volumeMutex.Unlock()

	volume, ok := ns.volumes.Load(volumeID)
	if !ok {
		glog.Warningf("volume %s hasn't been published", volumeID)

		// make sure there is no any garbage
		if err := cleanupPublishPath(targetPath); err != nil {
			glog.Warningf("cleaning up %s for volume %s: %v", targetPath, volumeID, err)
		}

		return &csi.NodeUnpublishVolumeResponse{}, nil
	}

	vol := volume.(*Volume)
	if pm, ok := vol.podMounts.Load(targetPath); ok {
		if err := ns.unmountForPod(volumeID, targetPath, pm.(*podMount)); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		vol.podMounts.Delete(targetPath)
	} else if err := vol.Unpublish(targetPath); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	vol.RemovePublishPath(targetPath)
	if vol.hasPodMounts() && ns.stagedByOtherService(vol) && ns.canRestage(vol) {
		// Pods with mounts of their own still use the volume, so kubelet
		// will not unstage it. Later pods share one mount again.
		if err := ns.restageVolume(vol); err != nil {
			glog.Warningf("volume %s stays without a staging mount until recovery: %v", volumeID, err)
		}
	}
	if err := ns.saveMountState(vol); err != nil {
		// Restore skips detached publish targets. Allow kubelet to unstage
		// the volume even if the journal cannot be rewritten.
		glog.Warningf("mount state: could not record unpublish of %s from %s: %v", volumeID, targetPath, err)
	}

	glog.Infof("volume %s successfully unpublished from %s", volumeID, targetPath)

	return &csi.NodeUnpublishVolumeResponse{}, nil
}

func (ns *NodeServer) NodeGetInfo(ctx context.Context, req *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	glog.V(3).Infof("node get info, node id: %s", ns.Driver.nodeID)

	resp := &csi.NodeGetInfoResponse{
		NodeId: ns.Driver.nodeID,
	}

	segments, err := ns.nodeTopologySegments()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if len(segments) > 0 {
		glog.Infof("node %s accessible topology: %v", ns.Driver.nodeID, segments)
		resp.AccessibleTopology = &csi.Topology{Segments: segments}
	}

	return resp, nil
}

// nodeTopologySegments resolves the configured topology keys to the values
// they have on this node, so the orchestrator only places volumes on nodes
// where the driver actually runs.
func (ns *NodeServer) nodeTopologySegments() (map[string]string, error) {
	if len(ns.Driver.TopologyKeys) == 0 {
		return nil, nil
	}

	labels, err := ns.nodeLabelsFn(ns.Driver.nodeID)
	if err != nil {
		return nil, err
	}

	segments := make(map[string]string, len(ns.Driver.TopologyKeys))
	for _, key := range ns.Driver.TopologyKeys {
		value, found := labels[key]
		if !found {
			glog.Warningf("node %s has no label %s, skipping it in accessible topology", ns.Driver.nodeID, key)
			continue
		}
		segments[key] = value
	}

	return segments, nil
}

func (ns *NodeServer) NodeGetCapabilities(ctx context.Context, req *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	glog.V(3).Infof("node get capabilities")

	return &csi.NodeGetCapabilitiesResponse{
		Capabilities: []*csi.NodeServiceCapability{
			{
				Type: &csi.NodeServiceCapability_Rpc{
					Rpc: &csi.NodeServiceCapability_RPC{
						Type: csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
					},
				},
			},
			{
				Type: &csi.NodeServiceCapability_Rpc{
					Rpc: &csi.NodeServiceCapability_RPC{
						Type: csi.NodeServiceCapability_RPC_EXPAND_VOLUME,
					},
				},
			},
			{
				Type: &csi.NodeServiceCapability_Rpc{
					Rpc: &csi.NodeServiceCapability_RPC{
						Type: csi.NodeServiceCapability_RPC_GET_VOLUME_STATS,
					},
				},
			},
		},
	}, nil
}

// NodeGetVolumeStats reports filesystem usage for a staged or published volume.
func (ns *NodeServer) NodeGetVolumeStats(ctx context.Context, req *csi.NodeGetVolumeStatsRequest) (*csi.NodeGetVolumeStatsResponse, error) {
	volumeID := req.GetVolumeId()
	volumePath := req.GetVolumePath()

	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}
	if volumePath == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume path missing in request")
	}
	if err := volumeStatsSupported(); err != nil {
		return nil, err
	}

	statsCtx, cancel := context.WithTimeout(ctx, defaultHealthCheckTimeout)
	defer cancel()

	unlock, err := ns.lockVolumeStats(statsCtx, volumeID)
	if err != nil {
		return nil, err
	}
	defer unlock()

	if err := ns.validateVolumeStatsPath(volumeID, volumePath); err != nil {
		return nil, err
	}

	usage, err := ns.readVolumeUsageWithTimeout(statsCtx, volumeID, volumePath)
	if err != nil {
		return nil, err
	}

	respUsage := []*csi.VolumeUsage{
		{
			Unit:      csi.VolumeUsage_BYTES,
			Total:     usage.capacityBytes,
			Used:      usage.usedBytes,
			Available: usage.availableBytes,
		},
	}
	if usage.inodes > 0 && usage.inodes != math.MaxInt64 {
		respUsage = append(respUsage, &csi.VolumeUsage{
			Unit:      csi.VolumeUsage_INODES,
			Total:     usage.inodes,
			Used:      usage.inodesUsed,
			Available: usage.inodesFree,
		})
	}

	return &csi.NodeGetVolumeStatsResponse{
		Usage: respUsage,
	}, nil
}

func (ns *NodeServer) NodeUnstageVolume(ctx context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	stagingTargetPath := req.GetStagingTargetPath()

	glog.Infof("node unstage volume %s from %s", volumeID, stagingTargetPath)

	// Check arguments
	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}
	if stagingTargetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "Target path missing in request")
	}

	stagingTargetPath = filepath.Clean(stagingTargetPath)

	volumeMutex := ns.getVolumeMutex(volumeID)
	volumeMutex.Lock()
	defer volumeMutex.Unlock()

	volume, ok := ns.volumes.Load(volumeID)
	if !ok {
		glog.Warningf("volume %s hasn't been staged", volumeID)

		if err := ns.stopUntrackedMount(volumeID, stagingTargetPath); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		if err := mount.CleanupMountPoint(stagingTargetPath, mountutil, true); err != nil {
			return nil, status.Errorf(codes.Internal, "cleaning up staging path %s for volume %s: %v", stagingTargetPath, volumeID, err)
		}
		resetStatfsProbe(stagingTargetPath)

		// Also clean up cache directory and socket if they exist
		CleanupVolumeResources(ns.Driver, volumeID)
	} else {
		vol := volume.(*Volume)
		if vol.mountEndpoint == "" {
			// Nothing recorded which mount service has to stop the mount.
			ns.stagedByOtherService(vol)
		}
		if err := vol.Unstage(stagingTargetPath); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		} else {
			ns.volumes.Delete(volumeID)
		}
	}

	if err := ns.removeMountState(volumeID); err != nil {
		glog.Warningf("mount state: could not remove record for unstaged volume %s: %v", volumeID, err)
	}

	// remove mutex on successfull unstage
	ns.volumeMutexes.RemoveMutex(volumeID)

	glog.Infof("volume %s successfully unstaged from %s", volumeID, stagingTargetPath)

	return &csi.NodeUnstageVolumeResponse{}, nil
}

// stopUntrackedMount asks every mount service that may run a weed mount
// process for the volume at target to stop it: the current one and the
// previous one if the operator has named it. The node plugin does not track
// the volume, so it cannot know which, if any, does. A service that runs
// such a process stops it and answers once the process has exited and the
// target is unmounted; the others answer at once. The caller cleans up the
// target only after that: a service unmounts the target of its weed mount
// process after the process has exited, and an unmount that came after the
// cleanup would detach a mount staged there in the meantime. A service that
// predates the target in the request stops the volume's mount, the only one
// it can hold. A service that does not listen runs no weed mount process:
// they end with it.
func (ns *NodeServer) stopUntrackedMount(volumeID, target string) error {
	endpoints := []string{ns.Driver.mountEndpoint}
	if previous := ns.Driver.PreviousMountEndpoint; previous != "" && previous != ns.Driver.mountEndpoint {
		endpoints = append(endpoints, previous)
	}
	for _, endpoint := range endpoints {
		client, err := mountmanager.NewClient(endpoint)
		if err != nil {
			return fmt.Errorf("creating the client of the mount service at %s: %w", endpoint, err)
		}
		_, err = client.Unmount(&mountmanager.UnmountRequest{VolumeID: volumeID, TargetPath: target})
		client.CloseIdleConnections()
		if err != nil && !isNotListening(err) {
			return fmt.Errorf("stopping the mount of volume %s at %s through the mount service at %s: %w", volumeID, target, endpoint, err)
		}
	}
	return nil
}

func (ns *NodeServer) NodeExpandVolume(ctx context.Context, req *csi.NodeExpandVolumeRequest) (*csi.NodeExpandVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	volumePath := req.GetVolumePath()
	requiredBytes := req.GetCapacityRange().GetRequiredBytes()

	glog.Infof("node expand volume %s to %d bytes", req.GetVolumeId(), requiredBytes)

	if len(volumeID) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}

	if len(volumePath) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume path missing in request")
	}

	// TODO Check if node exists

	volumeMutex := ns.getVolumeMutex(volumeID)
	volumeMutex.Lock()
	defer volumeMutex.Unlock()

	if volume, ok := ns.volumes.Load(volumeID); ok {
		if err := volume.(*Volume).Quota(requiredBytes); err != nil {
			return nil, err
		}
		return &csi.NodeExpandVolumeResponse{}, nil
	}

	// A restarted node plugin may not track the volume, but its weed mounts
	// still listen on their local sockets: the staging one, and one of the
	// pod at volumePath if it has a mount of its own.
	found := false
	var err error
	for _, name := range []string{volumeID, podMountName(volumeID, volumePath)} {
		localSocket := GetLocalSocket(ns.Driver.volumeSocketDir, name)
		if _, statErr := os.Stat(localSocket); os.IsNotExist(statErr) {
			continue
		}
		found = true
		err = errors.Join(err, setQuota(localSocket, requiredBytes))
	}
	if !found {
		return nil, status.Errorf(codes.NotFound, "volume %s has no mount on this node", volumeID)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "setting the quota of volume %s: %v", volumeID, err)
	}

	return &csi.NodeExpandVolumeResponse{}, nil
}

func (ns *NodeServer) NodeCleanup() {
	ns.stopOnce.Do(func() {
		close(ns.stopCh)
		// Wait for any in-flight recovery goroutines to finish so the
		// driver does not shut down mid-recovery, which could leave a
		// volume in a half-staged state.
		ns.recoveryWg.Wait()
		ns.sweeperWg.Wait()
		ns.takeoverWg.Wait()
		glog.Infof("node cleanup: health monitor stopped, mount service retains mounts across restarts")
	})
}

func (ns *NodeServer) getVolumeMutex(volumeID string) *sync.Mutex {
	return ns.volumeMutexes.GetMutex(volumeID)
}

func (ns *NodeServer) getStagingPathMutex(stagingPath string) *sync.Mutex {
	return ns.stagingPathMutexes.GetMutex(filepath.Clean(stagingPath))
}

func (ns *NodeServer) removeVolumeMutex(volumeID string) {
	ns.volumeMutexes.RemoveMutex(volumeID)
}

// stageNewVolume creates and stages a new volume with the given parameters.
// This is a helper method used by both NodeStageVolume and NodePublishVolume (for re-staging).
// Both the mounter and capacity lookup are resolved via NodeServer fields so
// tests can inject fakes that do not touch the real mount service or k8s API.
func (ns *NodeServer) stageNewVolume(volumeID, stagingTargetPath string, volContext map[string]string, readOnly bool) (*Volume, error) {
	mounter, effectiveVolContext, capacity, hasCapacity, err := ns.prepareMount(volumeID, volContext, readOnly)
	if err != nil {
		return nil, err
	}

	volume := NewVolume(volumeID, mounter, ns.Driver)
	volume.bindMountFn = ns.bindMountFn
	volume.volContext = effectiveVolContext
	volume.readOnly = readOnly
	if err := volume.Stage(stagingTargetPath); err != nil {
		return nil, err
	}

	// Apply quota if available.
	if hasCapacity {
		if err := volume.Quota(capacity); err != nil {
			glog.Warningf("failed to apply quota for volume %s: %v", volumeID, err)
			// Clean up the staged mount since we're returning an error
			if unstageErr := volume.Unstage(stagingTargetPath); unstageErr != nil {
				glog.Errorf("failed to unstage volume %s after quota failure: %v", volumeID, unstageErr)
			}
			return nil, err
		}
	} else {
		glog.V(4).Infof("volume capacity is unavailable for %s", volumeID)
	}

	return volume, nil
}

// prepareMount resolves what a new mount of the volume is made from: the
// volume context with the persisted attributes and the capacity merged in,
// the capacity if it is known, and a mounter for these settings.
func (ns *NodeServer) prepareMount(volumeID string, volContext map[string]string, readOnly bool) (mounter Mounter, effectiveVolContext map[string]string, capacity int64, hasCapacity bool, err error) {
	effectiveVolContext = cloneVolumeContext(volContext)
	persisted, err := ns.loadPersistedVolumeAttributes(context.Background(), volumeID)
	if err != nil {
		return nil, nil, 0, false, fmt.Errorf("reading persisted volume attributes for %s: %w", volumeID, err)
	}
	if len(persisted) > 0 {
		mergePersistedVolumeAttributes(effectiveVolContext, persisted)
	}
	// Static PV attributes skip controller-side validation entirely, so the
	// fully merged context is validated here — the last point before the
	// mount command is built.
	if err := validateConstrainedParameterValues(effectiveVolContext); err != nil {
		return nil, nil, 0, false, fmt.Errorf("invalid argument: %w", err)
	}
	if err := validateWritebackDlmCombo(effectiveVolContext); err != nil {
		return nil, nil, 0, false, fmt.Errorf("invalid argument: %w", err)
	}
	capacity, hasCapacity, err = ns.resolveVolumeCapacity(volumeID, effectiveVolContext)
	if err != nil {
		return nil, nil, 0, false, err
	}
	if hasCapacity {
		effectiveVolContext[volumeCapacityKey] = strconv.FormatInt(capacity, 10)
	}

	mounter, err = ns.mounterFactory(volumeID, readOnly, ns.Driver, effectiveVolContext)
	if err != nil {
		return nil, nil, 0, false, err
	}
	return mounter, effectiveVolContext, capacity, hasCapacity, nil
}

func cloneVolumeContext(volContext map[string]string) map[string]string {
	cloned := make(map[string]string, len(volContext)+1)
	for key, value := range volContext {
		cloned[key] = value
	}
	return cloned
}

func (ns *NodeServer) resolveVolumeCapacity(volumeID string, volContext map[string]string) (int64, bool, error) {
	if ns.capacityFn != nil {
		capacity, err := ns.capacityFn(volumeID)
		if err == nil {
			return capacity, true, nil
		}
		glog.V(4).Infof("could not resolve capacity for volume %s from orchestrator API, falling back to volume context: %v", volumeID, err)
	}

	value := volContext[volumeCapacityKey]
	if value == "" {
		return 0, false, nil
	}
	capacity, err := strconv.ParseInt(value, 10, 64)
	if err != nil || capacity < 0 {
		return 0, false, fmt.Errorf("invalid %s value %q", volumeCapacityKey, value)
	}
	return capacity, true, nil
}

// isReadOnlyAccessMode checks if the given access mode is read-only.
func isReadOnlyAccessMode(mode csi.VolumeCapability_AccessMode_Mode) bool {
	readOnlyModes := []csi.VolumeCapability_AccessMode_Mode{
		csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY,
		csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY,
	}

	for _, readOnlyMode := range readOnlyModes {
		if mode == readOnlyMode {
			return true
		}
	}

	return false
}

func isVolumeReadOnly(req *csi.NodeStageVolumeRequest) bool {
	cap := req.GetVolumeCapability()
	if cap == nil || cap.GetAccessMode() == nil {
		return false
	}
	return isReadOnlyAccessMode(cap.GetAccessMode().Mode)
}
