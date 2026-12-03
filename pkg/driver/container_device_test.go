//go:build linux

package driver

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"k8s.io/mount-utils"
)

// remountCall is one replacement of a dead mount in the containers of a pod.
type remountCall struct {
	path, source, device string
	readOnly             bool
}

// recordRemounts makes the replacements of dead mounts in containers only
// recorded, and returns the record.
func recordRemounts(t *testing.T) *[]remountCall {
	t.Helper()
	var calls []remountCall
	original := remountInContainersFn
	remountInContainersFn = func(path, source, device string, readOnly bool) int {
		calls = append(calls, remountCall{path, source, device, readOnly})
		return 0
	}
	t.Cleanup(func() { remountInContainersFn = original })
	return &calls
}

// fakeFuseMounts lists the mounts in mounts the way the node plugin lists
// FUSE mounts. Each mount made at a path gets a device of its own, numbered
// from 0:31 in the order the mounts were made; a path in initial has the
// device given there until something is mounted at it.
func fakeFuseMounts(mounts *mount.FakeMounter, initial map[string]string) func() (map[string]string, error) {
	return func() (map[string]string, error) {
		devices := maps.Clone(initial)
		next := 31
		for _, action := range mounts.GetLog() {
			if action.Action == mount.FakeActionMount {
				devices[action.Target] = fmt.Sprintf("0:%d", next)
				next++
			}
		}
		points, err := mounts.List()
		if err != nil {
			return nil, err
		}
		listed := make(map[string]string)
		for _, point := range points {
			listed[point.Path] = devices[point.Path]
		}
		return listed, nil
	}
}

// When a pod's own mount has died, the monitor gives the pod's containers
// the new mount in place of the dead one, which it finds by the device the
// containers were given. The mount service may have detached the dead
// mount on the node already; then the device recorded when the mount was
// made is used. Without either no container mount is replaced, as one of
// another volume could be.
func TestMonitorReplacesDeadPodMountByItsDevice(t *testing.T) {
	for name, tc := range map[string]struct {
		attached   bool // the dead mount is still attached on the node
		unlisted   bool // the mounts could not be listed when the pod's mount was made
		wantDevice string
	}{
		"dead mount detached":                      {wantDevice: "0:31"},
		"dead mount attached":                      {attached: true, wantDevice: "0:31"},
		"dead mount attached, device not recorded": {attached: true, unlisted: true, wantDevice: "0:31"},
		"dead mount detached, device not recorded": {unlisted: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			stage, stateDir, mounts := stagedThrough(t, "unix:///tmp/old-mount-service.sock")
			mounter := &fakeMounter{}
			ns := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter)
			ns.mountedFn = func(string, string) (bool, error) { return false, nil }
			listMounts := fakeFuseMounts(mounts, map[string]string{stage: "0:12"})
			listable := !tc.unlisted
			ns.fuseMountsFn = func() (map[string]string, error) {
				if !listable {
					return nil, errors.New("no mount table")
				}
				return listMounts()
			}
			target := filepath.Join(t.TempDir(), "target")
			request := publishRequest(stage, target)
			request.Readonly = true
			if _, err := ns.NodePublishVolume(ctx, request); err != nil {
				t.Fatalf("publish: %v", err)
			}
			listable = true
			calls := recordRemounts(t)

			// The pod's weed mount dies, and its mount service may have
			// detached it.
			if !tc.attached {
				if err := mounts.Unmount(target); err != nil {
					t.Fatal(err)
				}
			}
			origMountPoint, origStatfs := isLikelyNotMountPointFn, statfsFn
			isLikelyNotMountPointFn = func(string) (bool, error) { return !tc.attached, nil }
			statfsFn = func(string) error { return syscall.ENOTCONN }
			t.Cleanup(func() { isLikelyNotMountPointFn, statfsFn = origMountPoint, origStatfs })
			ns.isHealthyFn = func(path string) bool { return path != target }
			ns.retryPublishPaths(stagedVolumeID)

			if !slices.Equal(mounter.podMounts, []string{target, target}) || !slices.Equal(mounter.podUnmounts, []string{target}) {
				t.Fatalf("mounted for the pod at %v and stopped %v, want the dead mount replaced", mounter.podMounts, mounter.podUnmounts)
			}
			var want []remountCall
			if tc.wantDevice != "" {
				want = []remountCall{{path: target, source: target, device: tc.wantDevice, readOnly: true}}
			}
			if !slices.Equal(*calls, want) {
				t.Errorf("replaced in the containers %+v, want %+v", *calls, want)
			}
			tracked, _ := ns.volumes.Load(stagedVolumeID)
			vol := tracked.(*Volume)
			if pm, own := vol.podMounts.Load(target); !own || pm.(*podMount).device != "0:32" {
				t.Errorf("the new mount is tracked as the pod's own: %v, want it with device 0:32", own)
			}
			if device, pending := vol.deadMountDevices.Load(target); pending {
				t.Errorf("device %v of the dead mount is still recorded after the containers got the new one", device)
			}
		})
	}
}

// A repair that stops a dead pod mount but cannot mount it again keeps the
// device of the dead mount, which the mount table no longer lists, for the
// next attempt.
func TestMonitorKeepsDeadPodMountDeviceUntilRepaired(t *testing.T) {
	ctx := context.Background()
	stage, stateDir, mounts := stagedThrough(t, "unix:///tmp/old-mount-service.sock")
	mounter := &fakeMounter{}
	ns := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter)
	ns.mountedFn = func(string, string) (bool, error) { return false, nil }
	ns.fuseMountsFn = fakeFuseMounts(mounts, map[string]string{stage: "0:12"})
	target := filepath.Join(t.TempDir(), "target")
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	calls := recordRemounts(t)

	origMountPoint, origStatfs := isLikelyNotMountPointFn, statfsFn
	isLikelyNotMountPointFn = func(string) (bool, error) { return false, nil }
	statfsFn = func(string) error { return syscall.ENOTCONN }
	t.Cleanup(func() { isLikelyNotMountPointFn, statfsFn = origMountPoint, origStatfs })
	ns.isHealthyFn = func(path string) bool { return path != target }
	mounter.mountErr = errors.New("the mount service is busy")
	ns.retryPublishPaths(stagedVolumeID)
	if len(*calls) != 0 {
		t.Fatalf("replaced in the containers %+v without a new mount", *calls)
	}

	mounter.mountErr = nil
	isLikelyNotMountPointFn = func(string) (bool, error) { return true, nil }
	ns.retryPublishPaths(stagedVolumeID)
	if want := []remountCall{{path: target, source: target, device: "0:31"}}; !slices.Equal(*calls, want) {
		t.Errorf("replaced in the containers %+v, want %+v", *calls, want)
	}
}

// A repair of a dead pod mount while the staging mount is down can mount
// again, fail to set the quota and stop the new mount; the pod mount then
// has the device of that mount, while its containers still show the dead
// one. A recovery of the staging mount in between keeps the device of the
// dead mount for the repair that finally succeeds.
func TestRecoveryKeepsDeviceOfUnfinishedPodMountRepair(t *testing.T) {
	ctx := context.Background()
	oldEndpoint, _ := startFakeMountService(t)
	stage, stateDir, mounts := stagedThrough(t, oldEndpoint)
	mounter := &fakeMounter{}
	ns := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter)
	ns.mountedFn = func(string, string) (bool, error) { return false, nil }
	// A bind of another pod keeps the staging mount in use, so the pod
	// gets a mount of its own.
	other := filepath.Join(t.TempDir(), "other")
	mounts.MountPoints = append(mounts.MountPoints, mount.MountPoint{Path: other})
	ns.fuseMountsFn = fakeFuseMounts(mounts, map[string]string{stage: "0:12", other: "0:12"})
	target := filepath.Join(t.TempDir(), "target")
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	calls := recordRemounts(t)
	origMountPoint := isLikelyNotMountPointFn
	isLikelyNotMountPointFn = func(string) (bool, error) { return true, nil }
	t.Cleanup(func() { isLikelyNotMountPointFn = origMountPoint })

	// The pod mount (0:31) dies while the staging mount is down. The repair
	// mounts again (0:32) but cannot set the quota and stops that mount.
	ns.isHealthyFn = func(path string) bool { return path != target && path != stage }
	ns.capacityFn = func(string) (int64, error) { return 1 << 30, nil }
	ns.retryPublishPaths(stagedVolumeID)
	tracked, _ := ns.volumes.Load(stagedVolumeID)
	if pm, own := tracked.(*Volume).podMounts.Load(target); !own || pm.(*podMount).device != "0:32" || len(*calls) != 0 {
		t.Fatalf("after the failed repair the pod mount is tracked: %v, and %+v was replaced in containers; want it with device 0:32 and nothing replaced", own, *calls)
	}

	// Recovery stages the volume again.
	ns.capacityFn = nil
	ns.recoverVolume(stagedVolumeID)
	if mounter.mountCalls != 1 {
		t.Fatalf("recovery staged the volume %d times, want 1", mounter.mountCalls)
	}

	// The next repair binds the pod to the new staging mount.
	ns.isHealthyFn = func(path string) bool { return path != target }
	ns.retryPublishPaths(stagedVolumeID)
	if want := []remountCall{{path: target, source: stage, device: "0:31"}}; !slices.Equal(*calls, want) {
		t.Errorf("replaced in the containers %+v, want %+v", *calls, want)
	}
}

// A restarted node plugin knows the device of each pod mount it restores.
func TestMountStateRestoresPodMountDevice(t *testing.T) {
	ctx := context.Background()
	stage, stateDir, _ := stagedThrough(t, "unix:///tmp/old-mount-service.sock")
	ns := restartNodeServer(t, stateDir, currentEndpoint, stage, &fakeMounter{})
	ns.mountedFn = func(string, string) (bool, error) { return false, nil }
	target := filepath.Join(t.TempDir(), "target")
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err != nil {
		t.Fatalf("publish: %v", err)
	}

	restarted := newTestNodeServer(t, &fakeMounter{})
	restarted.Driver.MountStateDir = stateDir
	restarted.Driver.mountEndpoint = currentEndpoint
	restarted.Driver.volumeSocketDir = t.TempDir()
	if err := restarted.restoreMountState(func() (map[string]string, error) {
		return map[string]string{stage: "0:12", target: "0:31"}, nil
	}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	tracked, ok := restarted.volumes.Load(stagedVolumeID)
	if !ok {
		t.Fatal("lost the staged volume across restart")
	}
	if pm, own := tracked.(*Volume).podMounts.Load(target); !own || pm.(*podMount).device != "0:31" {
		t.Errorf("restored the pod mount: %v, want it with device 0:31", own)
	}
}

// The containers of a pod that recovery could not bind again keep the dead
// staging mount. Recovery records its device, and whoever binds the pod
// later, the monitor or another recovery, replaces that mount in the
// containers by it, not by the device of a newer dead mount.
func TestRecoveryRecordsDeviceOfPodItCouldNotBind(t *testing.T) {
	for _, later := range []string{"monitor", "recovery"} {
		t.Run(later, func(t *testing.T) {
			ctx := context.Background()
			endpoint, _ := startFakeMountService(t)
			stage, stateDir, _ := stagedThrough(t, endpoint)
			bound := filepath.Join(t.TempDir(), "bound")
			original := restartNodeServer(t, stateDir, endpoint, stage, &fakeMounter{})
			if _, err := original.NodePublishVolume(ctx, publishRequest(stage, bound)); err != nil {
				t.Fatalf("publish: %v", err)
			}
			ns := restartNodeServer(t, stateDir, endpoint, stage, &fakeMounter{}, bound)
			calls := recordRemounts(t)
			fuseMounts := map[string]string{stage: "0:12", bound: "0:12"}
			ns.fuseMountsFn = func() (map[string]string, error) { return maps.Clone(fuseMounts), nil }
			bindFails := true
			ns.bindMountFn = func(string, string, bool) error {
				if bindFails {
					return errors.New("bind failed")
				}
				return nil
			}

			// The staging mount dies. Recovery stages the volume again,
			// but cannot bind the pod.
			ns.isHealthyFn = func(path string) bool { return path != stage }
			ns.recoverVolume(stagedVolumeID)
			tracked, _ := ns.volumes.Load(stagedVolumeID)
			if device, _ := tracked.(*Volume).deadMountDevices.Load(bound); device != "0:12" || len(*calls) != 0 {
				t.Fatalf("recovery recorded device %v for the pod it could not bind and replaced %+v in containers, want 0:12 and nothing", device, *calls)
			}

			bindFails = false
			if later == "monitor" {
				fuseMounts = map[string]string{stage: "0:57"}
				ns.isHealthyFn = func(path string) bool { return path != bound }
				ns.retryPublishPaths(stagedVolumeID)
			} else {
				// The new staging mount dies as well.
				fuseMounts = map[string]string{stage: "0:57"}
				ns.recoverVolume(stagedVolumeID)
			}
			if want := []remountCall{{path: bound, source: stage, device: "0:12"}}; !slices.Equal(*calls, want) {
				t.Errorf("replaced in the containers %+v, want %+v", *calls, want)
			}
			tracked, _ = ns.volumes.Load(stagedVolumeID)
			if device, pending := tracked.(*Volume).deadMountDevices.Load(bound); pending {
				t.Errorf("device %v is still recorded after the pod was bound again", device)
			}
		})
	}
}

// A repair that stops a dead pod mount but cannot mount it again records the
// device of the dead mount in the mount state. A node plugin restarted in
// that window, with no mount at the path, finishes the repair and replaces
// only the container mounts of that device. Once the repair has finished, a
// restart restores no record, and the record of a pod that is gone is
// dropped.
func TestMountStateKeepsDeadMountDeviceOfUnfinishedRepairAcrossRestart(t *testing.T) {
	ctx := context.Background()
	stage, stateDir, mounts := stagedThrough(t, "unix:///tmp/old-mount-service.sock")
	mounter := &fakeMounter{}
	ns := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter)
	ns.mountedFn = func(string, string) (bool, error) { return false, nil }
	ns.fuseMountsFn = fakeFuseMounts(mounts, map[string]string{stage: "0:12"})
	target := filepath.Join(t.TempDir(), "target")
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if err := os.MkdirAll(target, 0o750); err != nil {
		t.Fatal(err)
	}
	calls := recordRemounts(t)

	// The pod mount (0:31) dies. The repair stops it but cannot mount again.
	origMountPoint, origStatfs := isLikelyNotMountPointFn, statfsFn
	isLikelyNotMountPointFn = func(string) (bool, error) { return false, nil }
	statfsFn = func(string) error { return syscall.ENOTCONN }
	t.Cleanup(func() { isLikelyNotMountPointFn, statfsFn = origMountPoint, origStatfs })
	ns.isHealthyFn = func(path string) bool { return path != target }
	mounter.mountErr = errors.New("the mount service is busy")
	ns.retryPublishPaths(stagedVolumeID)

	// The node plugin restarts. Nothing is mounted at the path.
	restartedMounter := &fakeMounter{}
	restarted := restartNodeServer(t, stateDir, currentEndpoint, stage, restartedMounter)
	restarted.mountedFn = func(string, string) (bool, error) { return false, nil }
	restarted.fuseMountsFn = func() (map[string]string, error) { return map[string]string{stage: "0:12"}, nil }
	isLikelyNotMountPointFn = func(string) (bool, error) { return true, nil }
	restarted.isHealthyFn = func(path string) bool { return path != target }
	restarted.retryPublishPaths(stagedVolumeID)
	if want := []remountCall{{path: target, source: target, device: "0:31"}}; !slices.Equal(*calls, want) {
		t.Fatalf("after the restart replaced in the containers %+v, want %+v", *calls, want)
	}

	// The repair has finished: another restart restores no record.
	again := restartNodeServer(t, stateDir, currentEndpoint, stage, &fakeMounter{}, target)
	tracked, _ := again.volumes.Load(stagedVolumeID)
	if device, pending := tracked.(*Volume).deadMountDevices.Load(target); pending {
		t.Errorf("restored device %v of a repair that has finished", device)
	}

	// A record of a pod that is gone (kubelet removed the directory of its
	// volume) does not bring its path back.
	tracked.(*Volume).deadMountDevices.Store(target, "0:31")
	if err := again.saveMountState(tracked.(*Volume)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Dir(target)); err != nil {
		t.Fatal(err)
	}
	gone := restartNodeServer(t, stateDir, currentEndpoint, stage, &fakeMounter{})
	tracked, _ = gone.volumes.Load(stagedVolumeID)
	if tracked.(*Volume).HasPublishPath(target) {
		t.Errorf("tracked the removed path %s because of its record", target)
	}
	if _, pending := tracked.(*Volume).deadMountDevices.Load(target); pending {
		t.Errorf("restored a record for the removed path %s", target)
	}
}

// A repair of a dead pod mount while the staging mount is down can mount
// again, fail to set the quota and stop the new mount, which removes the
// target directory. The device of the dead mount stays recorded, and a
// restart still finishes the repair with it.
func TestMountStateKeepsDeadMountDeviceAfterQuotaCleanupRemovedTarget(t *testing.T) {
	ctx := context.Background()
	// The restarted plugin stops the pod mount through its mount service.
	endpoint, _ := startFakeMountService(t)
	stage, stateDir, mounts := stagedThrough(t, "unix:///tmp/old-mount-service.sock")
	mounter := &fakeMounter{}
	ns := restartNodeServer(t, stateDir, endpoint, stage, mounter)
	ns.mountedFn = func(string, string) (bool, error) { return false, nil }
	ns.fuseMountsFn = fakeFuseMounts(mounts, map[string]string{stage: "0:12"})
	volumeDir := t.TempDir()
	target := filepath.Join(volumeDir, "mount")
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if err := os.MkdirAll(target, 0o750); err != nil {
		t.Fatal(err)
	}
	calls := recordRemounts(t)
	origMountPoint := isLikelyNotMountPointFn
	isLikelyNotMountPointFn = func(string) (bool, error) { return true, nil }
	t.Cleanup(func() { isLikelyNotMountPointFn = origMountPoint })

	// The pod mount (0:31) dies while the staging mount is down. The repair
	// mounts again but cannot set the quota, and stopping that mount
	// removes the target directory.
	ns.isHealthyFn = func(path string) bool { return path != target && path != stage }
	ns.capacityFn = func(string) (int64, error) { return 1 << 30, nil }
	ns.retryPublishPaths(stagedVolumeID)
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("the target directory is still there after the failed repair: %v", err)
	}

	// The node plugin restarts and finishes the repair.
	restarted := restartNodeServer(t, stateDir, endpoint, stage, &fakeMounter{})
	restarted.mountedFn = func(string, string) (bool, error) { return false, nil }
	restarted.fuseMountsFn = func() (map[string]string, error) { return map[string]string{stage: "0:12"}, nil }
	restarted.isHealthyFn = func(path string) bool { return path != target }
	restarted.retryPublishPaths(stagedVolumeID)
	if want := []remountCall{{path: target, source: target, device: "0:31"}}; !slices.Equal(*calls, want) {
		t.Errorf("after the restart replaced in the containers %+v, want %+v", *calls, want)
	}
}

// After a node reboot no container shows the dead mount of an unfinished
// repair, and nothing is mounted: the record does not bring the volume back.
func TestMountStateDropsDeadMountDeviceAfterReboot(t *testing.T) {
	ctx := context.Background()
	origBootID := bootIDFn
	bootIDFn = func() string { return "boot-1" }
	t.Cleanup(func() { bootIDFn = origBootID })
	endpoint, _ := startFakeMountService(t)
	stage, stateDir, mounts := stagedThrough(t, "unix:///tmp/old-mount-service.sock")
	ns := restartNodeServer(t, stateDir, endpoint, stage, &fakeMounter{})
	ns.mountedFn = func(string, string) (bool, error) { return false, nil }
	ns.fuseMountsFn = fakeFuseMounts(mounts, map[string]string{stage: "0:12"})
	target := filepath.Join(t.TempDir(), "mount")
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if err := os.MkdirAll(target, 0o750); err != nil {
		t.Fatal(err)
	}
	recordRemounts(t)
	origMountPoint := isLikelyNotMountPointFn
	isLikelyNotMountPointFn = func(string) (bool, error) { return true, nil }
	t.Cleanup(func() { isLikelyNotMountPointFn = origMountPoint })
	ns.isHealthyFn = func(path string) bool { return path != target && path != stage }
	ns.capacityFn = func(string) (int64, error) { return 1 << 30, nil }
	ns.retryPublishPaths(stagedVolumeID)

	bootIDFn = func() string { return "boot-2" }
	rebooted := newTestNodeServer(t, &fakeMounter{})
	rebooted.Driver.MountStateDir = stateDir
	rebooted.Driver.mountEndpoint = endpoint
	if err := rebooted.restoreMountState(func() (map[string]string, error) { return map[string]string{}, nil }); err != nil {
		t.Fatalf("restore after reboot: %v", err)
	}
	if _, ok := rebooted.volumes.Load(stagedVolumeID); ok {
		t.Errorf("the volume was restored after a reboot from the dead mount record alone")
	}
}

// A save of the mount state that fails is tried again by a later sweep,
// although the device it holds has not changed since.
func TestMonitorRetriesFailedSaveOfDeadMountDevice(t *testing.T) {
	ctx := context.Background()
	stage, stateDir, mounts := stagedThrough(t, "unix:///tmp/old-mount-service.sock")
	mounter := &fakeMounter{}
	ns := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter)
	ns.mountedFn = func(string, string) (bool, error) { return false, nil }
	ns.fuseMountsFn = fakeFuseMounts(mounts, map[string]string{stage: "0:12"})
	target := filepath.Join(t.TempDir(), "target")
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if err := os.MkdirAll(target, 0o750); err != nil {
		t.Fatal(err)
	}

	origMountPoint, origStatfs := isLikelyNotMountPointFn, statfsFn
	isLikelyNotMountPointFn = func(string) (bool, error) { return false, nil }
	statfsFn = func(string) error { return syscall.ENOTCONN }
	t.Cleanup(func() { isLikelyNotMountPointFn, statfsFn = origMountPoint, origStatfs })
	ns.isHealthyFn = func(path string) bool { return path != target }
	mounter.mountErr = errors.New("the mount service is busy")

	// The first repair fails and so does the save of its record; the second
	// repair fails again with the same device.
	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ns.Driver.MountStateDir = notDir
	ns.retryPublishPaths(stagedVolumeID)
	ns.retryPublishPaths(stagedVolumeID)

	// The directory works again: a later sweep saves the record.
	ns.Driver.MountStateDir = stateDir
	ns.retryPublishPaths(stagedVolumeID)
	restarted := restartNodeServer(t, stateDir, currentEndpoint, stage, &fakeMounter{})
	tracked, ok := restarted.volumes.Load(stagedVolumeID)
	if !ok {
		t.Fatal("lost the staged volume across restart")
	}
	if device, _ := tracked.(*Volume).deadMountDevices.Load(target); device != "0:31" {
		t.Errorf("restored device %v for the unfinished repair, want 0:31", device)
	}
}

// Once a repair has given the containers the new mount, the record of the
// dead one is gone from the mount state too. A restart with the new mount
// live, and its death later, replace that mount in the containers, not the
// device that the finished repair had recorded.
func TestMountStateDropsDeadMountDeviceOfFinishedRepair(t *testing.T) {
	ctx := context.Background()
	endpoint, _ := startFakeMountService(t)
	stage, stateDir, mounts := stagedThrough(t, "unix:///tmp/old-mount-service.sock")
	mounter := &fakeMounter{}
	ns := restartNodeServer(t, stateDir, endpoint, stage, mounter)
	ns.mountedFn = func(string, string) (bool, error) { return false, nil }
	ns.fuseMountsFn = fakeFuseMounts(mounts, map[string]string{stage: "0:12"})
	target := filepath.Join(t.TempDir(), "target")
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	calls := recordRemounts(t)
	origMountPoint, origStatfs := isLikelyNotMountPointFn, statfsFn
	isLikelyNotMountPointFn = func(string) (bool, error) { return false, nil }
	statfsFn = func(string) error { return syscall.ENOTCONN }
	t.Cleanup(func() { isLikelyNotMountPointFn, statfsFn = origMountPoint, origStatfs })

	// The pod mount (0:31) dies; the first repair cannot mount again, the
	// second one does.
	ns.isHealthyFn = func(path string) bool { return path != target }
	mounter.mountErr = errors.New("the mount service is busy")
	ns.retryPublishPaths(stagedVolumeID)
	mounter.mountErr = nil
	isLikelyNotMountPointFn = func(string) (bool, error) { return true, nil }
	ns.retryPublishPaths(stagedVolumeID)
	if want := []remountCall{{path: target, source: target, device: "0:31"}}; !slices.Equal(*calls, want) {
		t.Fatalf("replaced in the containers %+v, want %+v", *calls, want)
	}

	// The plugin restarts with the new mount (0:57) live, and it dies.
	restarted := restartNodeServer(t, stateDir, endpoint, stage, &fakeMounter{}, target)
	restarted.mountedFn = func(string, string) (bool, error) { return false, nil }
	restarted.fuseMountsFn = func() (map[string]string, error) {
		return map[string]string{stage: "0:12", target: "0:57"}, nil
	}
	isLikelyNotMountPointFn = func(string) (bool, error) { return false, nil }
	restarted.isHealthyFn = func(path string) bool { return path != target }
	restarted.retryPublishPaths(stagedVolumeID)
	want := []remountCall{
		{path: target, source: target, device: "0:31"},
		{path: target, source: target, device: "0:57"},
	}
	if !slices.Equal(*calls, want) {
		t.Errorf("replaced in the containers %+v, want %+v", *calls, want)
	}
}

// A repair that finishes while the mount state cannot be written leaves the
// record of the dead mount on disk. Once every path is healthy again, a later
// sweep still saves the state, so a restart does not restore that record next
// to the new mount.
func TestMonitorSavesMountStateAfterFailedSaveOfFinishedRepair(t *testing.T) {
	ctx := context.Background()
	endpoint, _ := startFakeMountService(t)
	stage, stateDir, mounts := stagedThrough(t, "unix:///tmp/old-mount-service.sock")
	mounter := &fakeMounter{}
	ns := restartNodeServer(t, stateDir, endpoint, stage, mounter)
	ns.mountedFn = func(string, string) (bool, error) { return false, nil }
	ns.fuseMountsFn = fakeFuseMounts(mounts, map[string]string{stage: "0:12"})
	target := filepath.Join(t.TempDir(), "target")
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	recordRemounts(t)
	origMountPoint, origStatfs := isLikelyNotMountPointFn, statfsFn
	isLikelyNotMountPointFn = func(string) (bool, error) { return false, nil }
	statfsFn = func(string) error { return syscall.ENOTCONN }
	t.Cleanup(func() { isLikelyNotMountPointFn, statfsFn = origMountPoint, origStatfs })

	// The pod mount (0:31) dies and the first repair cannot mount again: the
	// mount state records 0:31.
	ns.isHealthyFn = func(path string) bool { return path != target }
	mounter.mountErr = errors.New("the mount service is busy")
	ns.retryPublishPaths(stagedVolumeID)

	// The second repair finishes, but the mount state cannot be written.
	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ns.Driver.MountStateDir = notDir
	mounter.mountErr = nil
	isLikelyNotMountPointFn = func(string) (bool, error) { return true, nil }
	ns.retryPublishPaths(stagedVolumeID)

	// Every path is healthy and the directory works again: a sweep saves.
	ns.Driver.MountStateDir = stateDir
	ns.isHealthyFn = func(string) bool { return true }
	ns.performVolumeHealthCheck(stagedVolumeID)

	restarted := restartNodeServer(t, stateDir, endpoint, stage, &fakeMounter{}, target)
	tracked, ok := restarted.volumes.Load(stagedVolumeID)
	if !ok {
		t.Fatal("lost the staged volume across restart")
	}
	if device, ok := tracked.(*Volume).deadMountDevices.Load(target); ok {
		t.Errorf("restored device %v of a finished repair", device)
	}
}

// Kubelet can publish a path again before the monitor repairs it, for one
// after a node plugin restart. The pod's containers still show the dead mount
// that the repair recorded: the publish replaces it there and drops the
// record.
func TestPublishReplacesDeadContainerMountOfPendingRepair(t *testing.T) {
	ctx := context.Background()
	stage, stateDir, mounts := stagedThrough(t, "unix:///tmp/old-mount-service.sock")
	mounter := &fakeMounter{}
	ns := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter)
	ns.mountedFn = func(string, string) (bool, error) { return false, nil }
	ns.fuseMountsFn = fakeFuseMounts(mounts, map[string]string{stage: "0:12"})
	target := filepath.Join(t.TempDir(), "target")
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if err := os.MkdirAll(target, 0o750); err != nil {
		t.Fatal(err)
	}
	calls := recordRemounts(t)

	// The pod mount (0:31) dies. The repair stops it but cannot mount again.
	origMountPoint, origStatfs := isLikelyNotMountPointFn, statfsFn
	isLikelyNotMountPointFn = func(string) (bool, error) { return false, nil }
	statfsFn = func(string) error { return syscall.ENOTCONN }
	t.Cleanup(func() { isLikelyNotMountPointFn, statfsFn = origMountPoint, origStatfs })
	ns.isHealthyFn = func(path string) bool { return path != target }
	mounter.mountErr = errors.New("the mount service is busy")
	ns.retryPublishPaths(stagedVolumeID)

	// The node plugin restarts, and kubelet publishes the path again before
	// the monitor gets to it.
	restarted := restartNodeServer(t, stateDir, currentEndpoint, stage, &fakeMounter{})
	restarted.mountedFn = func(string, string) (bool, error) { return false, nil }
	restarted.fuseMountsFn = func() (map[string]string, error) { return map[string]string{stage: "0:12"}, nil }
	isLikelyNotMountPointFn = func(string) (bool, error) { return true, nil }
	if _, err := restarted.NodePublishVolume(ctx, publishRequest(stage, target)); err != nil {
		t.Fatalf("publish after the restart: %v", err)
	}
	if want := []remountCall{{path: target, source: target, device: "0:31"}}; !slices.Equal(*calls, want) {
		t.Fatalf("the publish replaced in the containers %+v, want %+v", *calls, want)
	}

	// The repair has finished: a sweep of the healthy path replaces nothing
	// more, and a restart restores no record.
	restarted.isHealthyFn = func(string) bool { return true }
	restarted.performVolumeHealthCheck(stagedVolumeID)
	if len(*calls) != 1 {
		t.Errorf("replaced in the containers %+v, want only the replacement of the publish", *calls)
	}
	again := restartNodeServer(t, stateDir, currentEndpoint, stage, &fakeMounter{}, target)
	tracked, _ := again.volumes.Load(stagedVolumeID)
	if device, pending := tracked.(*Volume).deadMountDevices.Load(target); pending {
		t.Errorf("restored device %v of a repair that the publish finished", device)
	}
}
