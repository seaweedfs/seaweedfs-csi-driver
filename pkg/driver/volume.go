package driver

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/seaweedfs/seaweedfs-csi-driver/pkg/mountmanager"
	"github.com/seaweedfs/seaweedfs/weed/glog"
	"github.com/seaweedfs/seaweedfs/weed/pb/mount_pb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"k8s.io/mount-utils"
)

const volumeCapacityKey = "volumeCapacity"

type Volume struct {
	VolumeId   string
	StagedPath string

	mounter   Mounter
	unmounter Unmounter

	// unix socket used to manage volume
	localSocket string
	driver      *SeaweedFsDriver

	// mountEndpoint is the mount service that started the staging mount.
	// It is empty for a mount adopted without a record of who started it.
	mountEndpoint string

	// Fields for health monitor recovery
	publishPaths sync.Map          // targetPath (string) -> bool (readOnly)
	volContext   map[string]string // volume context stored for re-staging
	readOnly     bool              // FUSE-level readOnly flag
	// podMounts holds the publish paths that are weed mounts of their own
	// instead of binds of the staging mount: targetPath (string) -> *podMount
	podMounts sync.Map
	// deadMountDevices holds the publish paths whose repair has not
	// finished, each with the device of the dead mount that the pod's
	// containers still show: paths that recovery could not bind again, and
	// pod mounts that the monitor stopped but could not mount again.
	// targetPath (string) -> "major:minor"
	deadMountDevices sync.Map
	// mountStateStale marks a volume whose mount state on disk lags what it
	// tracks: a record of deadMountDevices not saved yet, or a save that
	// failed. The health monitor saves it again until a save succeeds.
	mountStateStale atomic.Bool
	// stagingLost marks a volume restored while only its pod binds were
	// mounted; it publishes again once recovery re-stages it.
	stagingLost bool
	// adopted marks a mount found at staging after a plugin restart; its
	// daemon is stopped only once a probe shows it dead.
	adopted bool

	// bindMountFn is used by Publish to perform the bind mount from the
	// staging path to the pod-specific target path. Populated by the
	// NodeServer that owns this volume; tests override it with a fake.
	bindMountFn BindMountFn
}

// podMount is a weed mount of a volume that serves a single pod at its
// publish target. A pod gets one while other pods still use a staging mount
// that belongs to a mount service the node plugin no longer mounts through.
type podMount struct {
	unmounter Unmounter
	// mountEndpoint is the mount service that started the mount.
	mountEndpoint string
	// unix socket used to manage the mount
	localSocket string
	// device is the "major:minor" of the mount, which the pod's containers
	// are given. Once the mount is dead it tells it apart from the other
	// mounts in the containers. It is empty if it could not be read.
	device string
	// quotaFailed marks a mount whose quota could not be set and that
	// could not be stopped either; a repeated publish sets the quota again.
	quotaFailed bool
}

func NewVolume(volumeID string, mounter Mounter, driver *SeaweedFsDriver) *Volume {
	return &Volume{
		VolumeId:      volumeID,
		mounter:       mounter,
		localSocket:   mountmanager.LocalSocketPath(driver.volumeSocketDir, volumeID),
		driver:        driver,
		mountEndpoint: driver.mountEndpoint,
	}
}

func (vol *Volume) Stage(stagingTargetPath string) error {
	// check whether it can be mounted
	if isMnt, err := checkMount(stagingTargetPath); err != nil {
		return err
	} else if isMnt {
		// try to unmount before mounting again
		if err := mountutil.Unmount(stagingTargetPath); err == nil {
			resetStatfsProbe(stagingTargetPath)
		}
	}

	if u, err := vol.mounter.Mount(stagingTargetPath); err == nil {
		if vol.StagedPath != "" {
			if vol.StagedPath == stagingTargetPath {
				glog.Warningf("staged path is already set to %s for volume %s", vol.StagedPath, vol.VolumeId)
			} else {
				glog.Warningf("staged path is already set to %s and differs from %s for volume %s", vol.StagedPath, stagingTargetPath, vol.VolumeId)
			}
		}

		vol.StagedPath = stagingTargetPath
		vol.unmounter = u

		return nil
	} else {
		return err
	}
}

func (vol *Volume) Publish(stagingTargetPath string, targetPath string, readOnly bool) error {
	// check whether it can be mounted
	if isMnt, err := checkMount(targetPath); err != nil {
		return err
	} else if isMnt {
		// maybe already mounted?
		return nil
	}

	bind := vol.bindMountFn
	if bind == nil {
		bind = defaultBindMount
	}
	return bind(stagingTargetPath, targetPath, readOnly)
}

// defaultBindMount performs a real bind mount via mountutil. It is the
// production implementation of BindMountFn.
func defaultBindMount(source, target string, readOnly bool) error {
	mountOptions := []string{"bind"}
	if readOnly {
		mountOptions = append(mountOptions, "ro")
	}
	err := mountutil.Mount(source, target, "", mountOptions)
	if err == nil || !readOnly {
		return err
	}
	// The bind is made before it is made read-only. If that failed, the writable
	// mount must not stay for a retry to find.
	if isMnt, checkErr := mountutil.IsMountPoint(target); checkErr != nil || isMnt {
		if unmountErr := mountutil.Unmount(target); unmountErr != nil {
			err = errors.Join(err, unmountErr, lazyUnmount(target))
		}
	}
	return err
}

// Quota applies the capacity to every mount of the volume on the node.
func (vol *Volume) Quota(sizeByte int64) error {
	err := setQuota(vol.localSocket, sizeByte)
	vol.podMounts.Range(func(_, pm any) bool {
		err = errors.Join(err, setQuota(pm.(*podMount).localSocket, sizeByte))
		return true
	})
	return err
}

// quotaTimeout bounds a Configure call, which runs under the volume lock.
const quotaTimeout = 30 * time.Second

// setQuota tells the weed mount that listens on localSocket the capacity
// of its collection.
func setQuota(localSocket string, sizeByte int64) error {
	target := fmt.Sprintf("passthrough:///unix://%s", localSocket)
	dialOption := grpc.WithTransportCredentials(insecure.NewCredentials())

	clientConn, err := grpc.Dial(target, dialOption)
	if err != nil {
		return err
	}
	defer clientConn.Close()

	// We can't create PV of zero size, so we're using quota of 1 byte to define no quota.
	if sizeByte == 1 {
		sizeByte = 0
	}

	ctx, cancel := context.WithTimeout(context.Background(), quotaTimeout)
	defer cancel()
	client := mount_pb.NewSeaweedMountClient(clientConn)
	_, err = client.Configure(ctx, &mount_pb.ConfigureRequest{
		CollectionCapacity: sizeByte,
	})
	return err
}

func (vol *Volume) Unpublish(targetPath string) error {
	// Try unmounting target path and deleting it.
	if err := mount.CleanupMountPoint(targetPath, mountutil, true); err != nil {
		return err
	}
	// The bind mount was removed; an in-flight probe's result describes
	// the old mount and must not be reused for its replacement.
	resetStatfsProbe(targetPath)

	return nil
}

func (vol *Volume) AddPublishPath(path string, readOnly bool) {
	vol.publishPaths.Store(path, readOnly)
}

func (vol *Volume) HasPublishPath(path string) bool {
	_, ok := vol.publishPaths.Load(path)
	return ok
}

func (vol *Volume) RemovePublishPath(path string) {
	vol.publishPaths.Delete(path)
	vol.deadMountDevices.Delete(path)
}

func (vol *Volume) hasPodMounts() bool {
	found := false
	vol.podMounts.Range(func(_, _ any) bool {
		found = true
		return false
	})
	return found
}

// takeStagingMount makes vol track the staging mount of fresh, a volume
// object that was staged at the same path in place of the mount vol had.
// The publish paths and pod mounts of vol stay as they are.
func (vol *Volume) takeStagingMount(fresh *Volume) {
	vol.unmounter, vol.adopted = fresh.unmounter, false
	vol.mountEndpoint, vol.volContext = fresh.mountEndpoint, fresh.volContext
}

// takePodMounts makes vol track the pod mounts of the volume object it
// replaces. They outlive a staging mount: none of them depends on it. So
// does an unfinished repair of one: the device that the pod's containers
// still show.
func (vol *Volume) takePodMounts(replaced *Volume) {
	replaced.podMounts.Range(func(path, pm any) bool {
		if readOnly, ok := replaced.publishPaths.Load(path); ok {
			vol.publishPaths.Store(path, readOnly)
		}
		if device, ok := replaced.deadMountDevices.Load(path); ok {
			vol.deadMountDevices.Store(path, device)
		}
		vol.podMounts.Store(path, pm)
		return true
	})
}

func (vol *Volume) Unstage(stagingTargetPath string) error {
	glog.V(0).Infof("unmounting volume %s from %s", vol.VolumeId, stagingTargetPath)

	stagingTargetPath = filepath.Clean(stagingTargetPath)
	if vol.StagedPath != "" && stagingTargetPath != filepath.Clean(vol.StagedPath) {
		return fmt.Errorf("staging path %s differs from %s for volume %s", stagingTargetPath, vol.StagedPath, vol.VolumeId)
	}
	if vol.unmounter != nil {
		if err := vol.unmounter.Unmount(); err != nil {
			return fmt.Errorf("unmounting volume %s during unstage: %w", vol.VolumeId, err)
		}
	}
	// A restarted mount service can acknowledge Unmount without knowing
	// about the old FUSE mount. Verify that the staging path is detached.
	if err := mount.CleanupMountPoint(stagingTargetPath, mountutil, true); err != nil {
		return fmt.Errorf("cleaning up staging path %s for volume %s: %w", stagingTargetPath, vol.VolumeId, err)
	}

	// The mount at stagingTargetPath was removed; an in-flight probe's
	// result describes the old mount and must not be reused for its
	// replacement.
	resetStatfsProbe(stagingTargetPath)

	// Always attempt to remove the cache directory and socket file
	CleanupVolumeResources(vol.driver, vol.VolumeId)

	return nil
}
