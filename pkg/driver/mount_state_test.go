//go:build linux

package driver

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/seaweedfs/seaweedfs-csi-driver/pkg/mountmanager"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/mount-utils"
)

// A restarted node plugin can re-stage a static volume with its original
// settings and re-bind only its surviving publishes with their original modes.
func TestMountStateRecoversExistingPublishesAfterRestart(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	stagingPath := filepath.Join(root, "staging")
	volumeID := "static-models"
	readWrite := filepath.Join(root, "read-write")
	readOnly := filepath.Join(root, "read-only")
	detached := filepath.Join(root, "detached")
	replaced := filepath.Join(root, "replaced")
	capability := &csi.VolumeCapability{}

	original := newTestNodeServer(t, &fakeMounter{})
	original.Driver.MountStateDir = filepath.Join(root, "state")
	original.vacLoader = func(context.Context, string) (map[string]string, error) {
		return map[string]string{"concurrentReaders": "64"}, nil
	}
	if _, err := original.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
		VolumeId:          volumeID,
		StagingTargetPath: stagingPath + "/",
		VolumeCapability:  capability,
		VolumeContext:     map[string]string{"path": "/models/team-a", "collection": "models", "concurrentReaders": "128"},
	}); err != nil {
		t.Fatalf("stage static volume: %v", err)
	}
	for _, target := range []string{readWrite, readOnly, detached, replaced} {
		if _, err := original.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{
			VolumeId:          volumeID,
			StagingTargetPath: stagingPath + "/",
			TargetPath:        target + "/.",
			VolumeCapability:  capability,
			Readonly:          target == readOnly,
		}); err != nil {
			t.Fatalf("publish %s: %v", target, err)
		}
	}
	if _, err := original.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
		VolumeId:          "/buckets/detached-volume",
		StagingTargetPath: filepath.Join(root, "detached-stage"),
		VolumeCapability:  capability,
	}); err != nil {
		t.Fatalf("stage second volume: %v", err)
	}

	mounter := &fakeMounter{}
	restarted := newTestNodeServer(t, mounter)
	restarted.Driver.MountStateDir = original.Driver.MountStateDir
	restarted.Driver.mountEndpoint = "unix:///tmp/unused-mount-service.sock"
	if err := restarted.restoreMountState(func() (map[string]string, error) {
		return map[string]string{
			stagingPath: "0:12",
			readWrite:   "0:12",
			readOnly:    "0:12",
			replaced:    "0:24",
		}, nil
	}); err != nil {
		t.Fatalf("restore after restart: %v", err)
	}
	if _, ok := restarted.volumes.Load("/buckets/detached-volume"); ok {
		t.Fatal("restored a volume without a surviving mount")
	}
	tracked, ok := restarted.volumes.Load(volumeID)
	if !ok {
		t.Fatal("lost the staged volume across restart")
	}

	// Drive the existing monitor's recovery with fake mount operations.
	tracked.(*Volume).unmounter = &fakeUnmounter{parent: mounter}
	restarted.isHealthyFn = func(string) bool { return false }
	var recoveredContext map[string]string
	restarted.mounterFactory = func(_ string, _ bool, _ *SeaweedFsDriver, volContext map[string]string) (Mounter, error) {
		recoveredContext = volContext
		return mounter, nil
	}
	recoveredPublishes := map[string]bool{}
	restarted.bindMountFn = func(source, target string, isReadOnly bool) error {
		if source != stagingPath {
			t.Errorf("bound from %q, want %q", source, stagingPath)
		}
		recoveredPublishes[target] = isReadOnly
		return nil
	}
	restarted.recoverVolume(volumeID)

	wantContext := map[string]string{"path": "/models/team-a", "collection": "models", "concurrentReaders": "64"}
	if !maps.Equal(recoveredContext, wantContext) {
		t.Errorf("mount context = %v, want %v", recoveredContext, wantContext)
	}
	wantPublishes := map[string]bool{readWrite: false, readOnly: true, replaced: false}
	if !maps.Equal(recoveredPublishes, wantPublishes) {
		t.Errorf("recovered publishes = %v, want %v", recoveredPublishes, wantPublishes)
	}
}

// Recovery can re-stage a volume and fail to bind one pod again, which keeps
// that bind on the old FUSE. After a restart with staging healthy, the
// monitor's publish retry still binds it to the new staging mount.
func TestMountStateRetriesPendingPublishAfterRestart(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	stagingPath := filepath.Join(root, "staging")
	pending := filepath.Join(root, "pending")
	bound := filepath.Join(root, "bound")
	volumeID := "pending-publish"
	capability := &csi.VolumeCapability{}

	original := newTestNodeServer(t, &fakeMounter{})
	original.Driver.MountStateDir = filepath.Join(root, "state")
	if _, err := original.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
		VolumeId:          volumeID,
		StagingTargetPath: stagingPath,
		VolumeCapability:  capability,
	}); err != nil {
		t.Fatalf("stage: %v", err)
	}
	for _, target := range []string{pending, bound} {
		if _, err := original.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{
			VolumeId:          volumeID,
			StagingTargetPath: stagingPath,
			TargetPath:        target,
			VolumeCapability:  capability,
		}); err != nil {
			t.Fatalf("publish %s: %v", target, err)
		}
	}

	restarted := newTestNodeServer(t, &fakeMounter{})
	restarted.Driver.MountStateDir = original.Driver.MountStateDir
	restarted.Driver.mountEndpoint = "unix:///tmp/unused-mount-service.sock"
	if err := restarted.restoreMountState(func() (map[string]string, error) {
		return map[string]string{stagingPath: "0:24", bound: "0:24", pending: "0:12"}, nil
	}); err != nil {
		t.Fatalf("restore after restart: %v", err)
	}

	restarted.isHealthyFn = func(path string) bool { return path != pending }
	var unmounted []string
	restarted.unmountFn = func(path string) error {
		unmounted = append(unmounted, path)
		return nil
	}
	tracked, ok := restarted.volumes.Load(volumeID)
	if !ok {
		t.Fatal("lost the staged volume across restart")
	}
	rebound := map[string]string{}
	tracked.(*Volume).bindMountFn = func(source, target string, _ bool) error {
		rebound[target] = source
		return nil
	}
	restarted.retryPublishPaths(volumeID)

	if !slices.Equal(unmounted, []string{pending}) {
		t.Errorf("unmounted %v, want only %s", unmounted, pending)
	}
	if want := map[string]string{pending: stagingPath}; !maps.Equal(rebound, want) {
		t.Errorf("re-bound %v, want %v", rebound, want)
	}
}

// Recovery can unmount staging and then fail to mount it again. A restart in
// that window still finds the pods' binds, so the volume stays tracked.
func TestMountStateRestoresVolumeWhoseStagingRecoveryFailed(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	stagingPath := filepath.Join(root, "staging")
	target := filepath.Join(root, "target")
	volumeID := "half-recovered"
	capability := &csi.VolumeCapability{}

	original := newTestNodeServer(t, &fakeMounter{})
	original.Driver.MountStateDir = filepath.Join(root, "state")
	if _, err := original.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
		VolumeId:          volumeID,
		StagingTargetPath: stagingPath,
		VolumeCapability:  capability,
	}); err != nil {
		t.Fatalf("stage: %v", err)
	}
	if _, err := original.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{
		VolumeId:          volumeID,
		StagingTargetPath: stagingPath,
		TargetPath:        target,
		VolumeCapability:  capability,
	}); err != nil {
		t.Fatalf("publish: %v", err)
	}

	restarted := newTestNodeServer(t, &fakeMounter{})
	restarted.Driver.MountStateDir = original.Driver.MountStateDir
	restarted.Driver.mountEndpoint = "unix:///tmp/unused-mount-service.sock"
	if err := restarted.restoreMountState(func() (map[string]string, error) {
		return map[string]string{target: "0:12"}, nil
	}); err != nil {
		t.Fatalf("restore after restart: %v", err)
	}
	tracked, ok := restarted.volumes.Load(volumeID)
	if !ok {
		t.Fatal("forgot a volume whose pods still hold its bind")
	}
	if _, ok := tracked.(*Volume).publishPaths.Load(target); !ok {
		t.Fatalf("publish path %s is not tracked", target)
	}
	other := filepath.Join(root, "other-target")
	_, err := restarted.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{
		VolumeId:          volumeID,
		StagingTargetPath: stagingPath,
		TargetPath:        other,
		VolumeCapability:  capability,
	})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("publish onto the unmounted staging: %v, want Unavailable", err)
	}
	if _, ok := tracked.(*Volume).publishPaths.Load(other); ok {
		t.Fatalf("publish path %s is tracked though nothing was bound", other)
	}
}

// A read-only pod that re-stages a writable volume keeps the FUSE mount
// writable for the other pods; only its own bind is read-only.
func TestPublishRestageOfWritableVolumeStaysWritable(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	ns := newTestNodeServer(t, &fakeMounter{})
	var stagedReadOnly *bool
	ns.mounterFactory = func(_ string, readOnly bool, _ *SeaweedFsDriver, _ map[string]string) (Mounter, error) {
		stagedReadOnly = &readOnly
		return &fakeMounter{}, nil
	}
	ns.bindMountFn = func(string, string, bool) error { return nil }
	if _, err := ns.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{
		VolumeId:          "shared",
		StagingTargetPath: filepath.Join(root, "staging"),
		TargetPath:        filepath.Join(root, "reader"),
		VolumeCapability: &csi.VolumeCapability{
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
		},
		Readonly: true,
	}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if stagedReadOnly == nil {
		t.Fatal("publish did not re-stage the volume")
	}
	if *stagedReadOnly {
		t.Fatal("staging was mounted read-only, want writable")
	}
	tracked, ok := ns.volumes.Load("shared")
	if !ok || tracked.(*Volume).readOnly {
		t.Fatal("re-staged writable volume is tracked as read-only")
	}
}

// An invalid journal record cannot make the driver adopt a live mount or
// prevent a valid record from being restored.
func TestMountStateRestoresValidRecordsAlongsideInvalidRecords(t *testing.T) {
	ns := newTestNodeServer(t, &fakeMounter{})
	ns.Driver.MountStateDir = t.TempDir()
	ns.Driver.mountEndpoint = "unix:///tmp/unused-mount-service.sock"
	stagingPath := filepath.Join(t.TempDir(), "staging")

	records := map[string]string{
		mountStateName("valid"): fmt.Sprintf(
			`{"volumeId":"valid","stagingPath":%q,"volumeContext":{}}`, stagingPath),
		mountStateName("wrong-name"): fmt.Sprintf(
			`{"volumeId":"mismatched","stagingPath":%q,"volumeContext":{}}`, stagingPath),
		mountStateName("null-context"): fmt.Sprintf(
			`{"volumeId":"null-context","stagingPath":%q,"volumeContext":null}`, stagingPath),
		mountStateName("corrupt"): `{"volumeId":"corrupt",`,
		mountStateName("bad-endpoint"): fmt.Sprintf(
			`{"volumeId":"bad-endpoint","stagingPath":%q,"volumeContext":{},"mountEndpoint":"tcp://127.0.0.1:1"}`, stagingPath),
	}
	for name, contents := range records {
		if err := os.WriteFile(filepath.Join(ns.Driver.MountStateDir, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}

	if err := ns.restoreMountState(func() (map[string]string, error) {
		return map[string]string{stagingPath: "0:12"}, nil
	}); err != nil {
		t.Fatalf("restore journal: %v", err)
	}
	if _, ok := ns.volumes.Load("valid"); !ok {
		t.Error("valid record was not restored")
	}
	ns.volumes.Range(func(key, _ any) bool {
		if key != "valid" {
			t.Errorf("unexpected restored volume %q", key)
		}
		return true
	})
}

// A successful retry after a journal write failure must record the mount
// that the first request already staged. Subsequent teardown clears it.
func TestMountStateStageRetryAndTeardown(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	stagingPath := filepath.Join(root, "staging")
	stateDir := filepath.Join(root, "state")
	volumeID := "read-only-models"
	mounter := &fakeMounter{}
	ns := newTestNodeServer(t, mounter)
	ns.Driver.MountStateDir = stateDir
	ns.Driver.CacheDir = filepath.Join(root, "cache")
	ns.Driver.volumeSocketDir = root
	if err := os.WriteFile(stateDir, nil, 0600); err != nil {
		t.Fatal(err)
	}
	capability := &csi.VolumeCapability{
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY},
	}
	request := &csi.NodeStageVolumeRequest{
		VolumeId:          volumeID,
		StagingTargetPath: stagingPath,
		VolumeCapability:  capability,
	}
	if _, err := ns.NodeStageVolume(ctx, request); status.Code(err) != codes.Internal {
		t.Fatalf("stage with unavailable state directory = %v, want Internal", err)
	}
	if err := os.Remove(stateDir); err != nil {
		t.Fatal(err)
	}
	if _, err := ns.NodeStageVolume(ctx, request); err != nil {
		t.Fatalf("retry stage: %v", err)
	}
	if mounter.mountCalls != 1 {
		t.Errorf("stage retry mounted %d times, want 1", mounter.mountCalls)
	}

	target := filepath.Join(root, "publish")
	restart := func() *NodeServer {
		t.Helper()
		restarted := newTestNodeServer(t, &fakeMounter{})
		restarted.Driver.MountStateDir = stateDir
		restarted.Driver.mountEndpoint = "unix:///tmp/unused-mount-service.sock"
		if err := restarted.restoreMountState(func() (map[string]string, error) {
			return map[string]string{stagingPath: "0:12", target: "0:12"}, nil
		}); err != nil {
			t.Fatalf("restore after restart: %v", err)
		}
		return restarted
	}
	tracked, ok := restart().volumes.Load(volumeID)
	if !ok {
		t.Fatal("stage retry did not record the existing mount")
	}
	if !tracked.(*Volume).readOnly {
		t.Error("volume was staged read-only before restart")
	}

	if _, err := ns.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{
		VolumeId:          volumeID,
		StagingTargetPath: stagingPath,
		TargetPath:        target,
		VolumeCapability:  capability,
		Readonly:          true,
	}); err != nil {
		t.Fatalf("publish volume: %v", err)
	}
	if _, err := ns.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{
		VolumeId:   volumeID,
		TargetPath: target + "/.",
	}); err != nil {
		t.Fatalf("unpublish volume: %v", err)
	}
	tracked, ok = restart().volumes.Load(volumeID)
	if !ok {
		t.Fatal("unpublish removed still-staged mount")
	}
	if tracked.(*Volume).HasPublishPath(target) {
		t.Error("unpublished target was still in the journal")
	}

	if _, err := ns.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{
		VolumeId:          volumeID,
		StagingTargetPath: stagingPath,
	}); err != nil {
		t.Fatalf("unstage volume: %v", err)
	}
	if _, ok := restart().volumes.Load(volumeID); ok {
		t.Fatal("unstaged volume was still in the journal")
	}
}

// Teardown removes the mounts even if the driver cannot update or delete
// its journal. A restart ignores the detached publish in the old record.
func TestMountStateTeardownWithUnavailableJournal(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	stage := filepath.Join(root, "stage")
	target := filepath.Join(root, "target")
	const volumeID = "models"
	capability := &csi.VolumeCapability{}
	ns := newTestNodeServer(t, &fakeMounter{})
	ns.Driver.MountStateDir = filepath.Join(root, "state")
	ns.Driver.volumeSocketDir = root
	originalMountutil := mountutil
	localMounter := mount.NewFakeMounter(nil)
	mountutil = localMounter
	t.Cleanup(func() { mountutil = originalMountutil })
	ns.bindMountFn = defaultBindMount

	if _, err := ns.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
		VolumeId: volumeID, StagingTargetPath: stage, VolumeCapability: capability,
	}); err != nil {
		t.Fatalf("stage volume: %v", err)
	}
	// The fake mount service acknowledges Stage without mounting FUSE.
	if err := localMounter.Mount("0:12", stage, "fuse.seaweedfs", nil); err != nil {
		t.Fatalf("record the mount service's staging mount: %v", err)
	}
	if _, err := ns.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{
		VolumeId: volumeID, StagingTargetPath: stage, TargetPath: target, VolumeCapability: capability,
	}); err != nil {
		t.Fatalf("publish volume: %v", err)
	}
	if mounted, err := localMounter.IsMountPoint(target); err != nil || !mounted {
		t.Fatalf("publish target was not mounted: %v", err)
	}
	oldStateDir := filepath.Join(root, "old-state")
	if err := os.Rename(ns.Driver.MountStateDir, oldStateDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ns.Driver.MountStateDir, nil, 0600); err != nil {
		t.Fatal(err)
	}

	if _, err := ns.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{
		VolumeId: volumeID, TargetPath: target,
	}); err != nil {
		t.Fatalf("unpublish with unavailable journal: %v", err)
	}
	remaining, err := localMounter.List()
	if err != nil || len(remaining) != 1 || remaining[0].Path != stage {
		t.Fatalf("after unpublish only staging should remain: %v, list error: %v", remaining, err)
	}

	restarted := newTestNodeServer(t, &fakeMounter{})
	restarted.Driver.MountStateDir = oldStateDir
	restarted.Driver.mountEndpoint = "unix:///tmp/unused-mount-service.sock"
	if err := restarted.restoreMountState(func() (map[string]string, error) {
		return map[string]string{remaining[0].Path: remaining[0].Device}, nil
	}); err != nil {
		t.Fatalf("restore journal: %v", err)
	}
	tracked, ok := restarted.volumes.Load(volumeID)
	if !ok || tracked.(*Volume).HasPublishPath(target) {
		t.Fatal("restore did not keep the stage and discard the detached publish")
	}

	if _, err := ns.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{
		VolumeId: volumeID, StagingTargetPath: stage,
	}); err != nil {
		t.Fatalf("unstage with unavailable journal: %v", err)
	}
	if remaining, err := localMounter.List(); err != nil || len(remaining) != 0 {
		t.Fatalf("mounts remained after teardown: %v, list error: %v", remaining, err)
	}
}

// A plugin that adopts a surviving mount through either CSI entry point
// must release that volume through the mount service on unstage.
func TestAdoptedMountUnstage(t *testing.T) {
	ctx := context.Background()
	endpoint, unmounted := startFakeMountService(t)

	for _, entryPoint := range []string{"stage", "publish"} {
		t.Run(entryPoint, func(t *testing.T) {
			volumeID := "models-" + entryPoint
			stage := t.TempDir()
			originalMountutil := mountutil
			mountutil = mount.NewFakeMounter([]mount.MountPoint{{Path: stage}})
			t.Cleanup(func() { mountutil = originalMountutil })

			mounter := &fakeMounter{}
			ns := newTestNodeServer(t, mounter)
			ns.bindMountFn = defaultBindMount
			ns.Driver.mountEndpoint = endpoint
			ns.Driver.volumeSocketDir = t.TempDir()
			capability := &csi.VolumeCapability{}
			var err error
			if entryPoint == "stage" {
				_, err = ns.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
					VolumeId: volumeID, StagingTargetPath: stage, VolumeCapability: capability,
				})
			} else {
				target := filepath.Join(t.TempDir(), "target")
				_, err = ns.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{
					VolumeId: volumeID, StagingTargetPath: stage, VolumeCapability: capability,
					TargetPath: target,
				})
				if err == nil {
					_, err = ns.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{
						VolumeId: volumeID, TargetPath: target,
					})
				}
			}
			if err != nil || mounter.mountCalls != 0 {
				t.Fatalf("adopt surviving mount: %v, new mounts: %d", err, mounter.mountCalls)
			}
			if _, err := ns.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{
				VolumeId: volumeID, StagingTargetPath: stage,
			}); err != nil {
				t.Fatalf("unstage adopted mount: %v", err)
			}
			select {
			case got := <-unmounted:
				if got.VolumeID != volumeID || got.TargetPath != stage {
					t.Fatalf("unmounted volume %q at %q, want %q at %q", got.VolumeID, got.TargetPath, volumeID, stage)
				}
			default:
				t.Fatal("unstage did not contact the mount service")
			}
		})
	}
}

// A replacement mount service can acknowledge Unmount without detaching a
// staging mount left by its predecessor. NodeUnstage must detach it only
// when the request names the correct staging path.
func TestMountStateUnstageDetachesMountAfterManagerRestart(t *testing.T) {
	ctx := context.Background()
	volumeID := "static-models"
	stage := t.TempDir()
	stateDir := t.TempDir()

	originalManager := &fakeMounter{}
	ns := newTestNodeServer(t, originalManager)
	ns.Driver.MountStateDir = stateDir
	ns.Driver.mountEndpoint = "unix:///tmp/unused-mount-service.sock"
	ns.Driver.volumeSocketDir = stateDir
	if _, err := ns.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
		VolumeId: volumeID, StagingTargetPath: stage, VolumeCapability: &csi.VolumeCapability{},
	}); err != nil {
		t.Fatalf("stage volume: %v", err)
	}
	if err := ns.restoreMountState(func() (map[string]string, error) {
		return map[string]string{stage: "0:12"}, nil
	}); err != nil {
		t.Fatalf("restore tracking: %v", err)
	}
	tracked, ok := ns.volumes.Load(volumeID)
	if !ok {
		t.Fatal("lost the staged volume across restart")
	}
	// Match the response from a mount service with no entry for the volume.
	replacementManager := &fakeMounter{}
	tracked.(*Volume).unmounter = &fakeUnmounter{parent: replacementManager}

	originalMountutil := mountutil
	localMounter := mount.NewFakeMounter([]mount.MountPoint{{Path: stage}})
	mountutil = localMounter
	t.Cleanup(func() { mountutil = originalMountutil })

	if _, err := ns.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{
		VolumeId: volumeID, StagingTargetPath: filepath.Join(t.TempDir(), "wrong-stage"),
	}); status.Code(err) != codes.Internal {
		t.Fatalf("unstage with wrong path = %v, want Internal", err)
	}
	if replacementManager.unmountCalls != 0 {
		t.Fatal("unstage with wrong path called the mount service")
	}
	if remaining, err := localMounter.List(); err != nil || len(remaining) != 1 {
		t.Fatalf("wrong-path unstage affected the staging mount: %v, list error: %v", remaining, err)
	}

	if _, err := ns.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{
		VolumeId: volumeID, StagingTargetPath: stage + "/.",
	}); err != nil {
		t.Fatalf("unstage volume: %v", err)
	}
	if replacementManager.unmountCalls != 1 {
		t.Fatalf("mount service received %d unmounts, want 1", replacementManager.unmountCalls)
	}
	if remaining, err := localMounter.List(); err != nil || len(remaining) != 0 {
		t.Fatalf("staging mount remained attached: %v, list error: %v", remaining, err)
	}
}

// serveMountService serves handler as a mount service on a unix socket and
// returns its endpoint.
func serveMountService(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "mount.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler}
	t.Cleanup(func() { server.Close() })
	go server.Serve(listener)
	return "unix://" + socket
}

// startFakeMountService starts a mount service that acknowledges unmount
// requests. It returns its endpoint and the requests it has received.
func startFakeMountService(t *testing.T) (string, <-chan mountmanager.UnmountRequest) {
	t.Helper()
	unmounted := make(chan mountmanager.UnmountRequest, 2)
	return serveMountService(t, func(w http.ResponseWriter, r *http.Request) {
		var req mountmanager.UnmountRequest
		if r.Method != http.MethodPost || r.URL.Path != "/unmount" || json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "expected an unmount request", http.StatusBadRequest)
			return
		}
		unmounted <- req
		fmt.Fprint(w, "{}")
	}), unmounted
}

const stagedVolumeID = "models"

// stagedThrough stages the volume stagedVolumeID with a node plugin that
// mounts through endpoint. It returns the staging path, the directory of
// the plugin's records, and the host's mounts, which hold the staging mount.
func stagedThrough(t *testing.T, endpoint string) (string, string, *mount.FakeMounter) {
	t.Helper()
	stage, stateDir := t.TempDir(), t.TempDir()
	ns := newTestNodeServer(t, &fakeMounter{})
	ns.Driver.MountStateDir = stateDir
	ns.Driver.mountEndpoint = endpoint
	if _, err := ns.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
		VolumeId: stagedVolumeID, StagingTargetPath: stage, VolumeCapability: &csi.VolumeCapability{},
	}); err != nil {
		t.Fatalf("stage volume: %v", err)
	}
	originalMountutil := mountutil
	mounts := mount.NewFakeMounter([]mount.MountPoint{{Path: stage}})
	mountutil = mounts
	t.Cleanup(func() { mountutil = originalMountutil })
	return stage, stateDir, mounts
}

// restartNodeServer returns a node plugin that mounts through endpoint and
// has restored the records in stateDir while stage is a FUSE mount, bound at
// the given publish paths.
func restartNodeServer(t *testing.T, stateDir, endpoint, stage string, mounter *fakeMounter, binds ...string) *NodeServer {
	t.Helper()
	ns := newTestNodeServer(t, mounter)
	ns.Driver.MountStateDir = stateDir
	ns.Driver.mountEndpoint = endpoint
	ns.Driver.volumeSocketDir = t.TempDir()
	if err := ns.restoreMountState(func() (map[string]string, error) {
		mounts := map[string]string{stage: "0:12"}
		for _, path := range binds {
			mounts[path] = "0:12"
		}
		return mounts, nil
	}); err != nil {
		t.Fatalf("restore after restart: %v", err)
	}
	return ns
}

// A node plugin restarted with another mount endpoint stops a mount through
// the mount service that started it, also after rewriting the record. A
// record that names no mount service goes to the current one, as before.
func TestMountStateUnstagesThroughRecordedMountService(t *testing.T) {
	for _, recorded := range []bool{true, false} {
		t.Run(fmt.Sprintf("recorded=%v", recorded), func(t *testing.T) {
			ctx := context.Background()
			oldEndpoint, oldUnmounts := startFakeMountService(t)
			newEndpoint, newUnmounts := startFakeMountService(t)
			stagedBy := oldEndpoint
			if !recorded {
				stagedBy = ""
			}
			stage, stateDir, _ := stagedThrough(t, stagedBy)

			restarted := restartNodeServer(t, stateDir, newEndpoint, stage, &fakeMounter{})
			if _, err := restarted.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{
				VolumeId: stagedVolumeID, StagingTargetPath: stage, VolumeCapability: &csi.VolumeCapability{},
				TargetPath: filepath.Join(t.TempDir(), "target"),
			}); err != nil {
				t.Fatalf("publish after restart: %v", err)
			}

			restarted = restartNodeServer(t, stateDir, newEndpoint, stage, &fakeMounter{})
			if _, err := restarted.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{
				VolumeId: stagedVolumeID, StagingTargetPath: stage,
			}); err != nil {
				t.Fatalf("unstage volume: %v", err)
			}

			owner, other := oldUnmounts, newUnmounts
			if !recorded {
				owner, other = newUnmounts, oldUnmounts
			}
			select {
			case got := <-owner:
				if got.VolumeID != stagedVolumeID || got.TargetPath != stage {
					t.Errorf("unmounted volume %q at %q, want %q at %q", got.VolumeID, got.TargetPath, stagedVolumeID, stage)
				}
			default:
				t.Error("unstage did not reach the mount service of the mount")
			}
			select {
			case got := <-other:
				t.Errorf("unstage sent %+v to the other mount service", got)
			default:
			}
		})
	}
}

// Recovery stops a dead mount through its own mount service and mounts the
// volume again through the current one, which the record then names.
func TestMountStateRecoveryRecordsCurrentMountService(t *testing.T) {
	oldEndpoint, oldUnmounts := startFakeMountService(t)
	newEndpoint, newUnmounts := startFakeMountService(t)
	stage, stateDir, _ := stagedThrough(t, oldEndpoint)

	mounter := &fakeMounter{}
	restarted := restartNodeServer(t, stateDir, newEndpoint, stage, mounter)
	restarted.isHealthyFn = func(string) bool { return false }
	restarted.recoverVolume(stagedVolumeID)
	if mounter.mountCalls != 1 {
		t.Fatalf("recovery mounted %d times through the current mount service, want 1", mounter.mountCalls)
	}
	select {
	case got := <-oldUnmounts:
		if got.VolumeID != stagedVolumeID || got.TargetPath != stage {
			t.Errorf("recovery unmounted volume %q at %q, want %q at %q", got.VolumeID, got.TargetPath, stagedVolumeID, stage)
		}
	default:
		t.Error("recovery did not stop the dead mount through its mount service")
	}
	if state := readMountState(t, stateDir); state.MountEndpoint != newEndpoint {
		t.Errorf("recovery recorded the mount for %q, want %q", state.MountEndpoint, newEndpoint)
	}

	restarted = restartNodeServer(t, stateDir, newEndpoint, stage, &fakeMounter{})
	if _, err := restarted.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
		VolumeId: stagedVolumeID, StagingTargetPath: stage,
	}); err != nil {
		t.Fatalf("unstage recovered volume: %v", err)
	}
	select {
	case got := <-oldUnmounts:
		t.Errorf("unstage sent %+v to the mount service of the replaced mount", got)
	default:
	}
	select {
	case <-newUnmounts:
	default:
		t.Error("unstage did not reach the mount service that mounted the volume again")
	}
}

// A mount service that the node plugin no longer mounts through can be gone
// for good, so it must not hold up unstage or recovery: the mount is left to
// the checks on the host. The current mount service is waited for instead.
func TestMountStateRetiredMountServiceGone(t *testing.T) {
	// A socket file that nothing listens on refuses connections.
	closed := filepath.Join(t.TempDir(), "mount.sock")
	listener, err := net.Listen("unix", closed)
	if err != nil {
		t.Fatal(err)
	}
	listener.(*net.UnixListener).SetUnlinkOnClose(false)
	listener.Close()
	gone := map[string]string{
		"socket removed":  "unix://" + filepath.Join(t.TempDir(), "mount.sock"),
		"nothing listens": "unix://" + closed,
	}
	unstage := func(ns *NodeServer, stage string) error {
		_, err := ns.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
			VolumeId: stagedVolumeID, StagingTargetPath: stage,
		})
		return err
	}

	for name, goneEndpoint := range gone {
		t.Run(name, func(t *testing.T) {
			currentEndpoint, currentUnmounts := startFakeMountService(t)

			t.Run("unstage", func(t *testing.T) {
				stage, stateDir, mounts := stagedThrough(t, goneEndpoint)
				restarted := restartNodeServer(t, stateDir, currentEndpoint, stage, &fakeMounter{})
				if err := unstage(restarted, stage); err != nil {
					t.Fatalf("unstage with the retired mount service gone: %v", err)
				}
				if remaining, err := mounts.List(); err != nil || len(remaining) != 0 {
					t.Fatalf("staging mount remained attached: %v, list error: %v", remaining, err)
				}
			})

			t.Run("recovery", func(t *testing.T) {
				stage, stateDir, _ := stagedThrough(t, goneEndpoint)
				mounter := &fakeMounter{}
				restarted := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter)
				restarted.isHealthyFn = func(string) bool { return false }
				restarted.recoverVolume(stagedVolumeID)
				if mounter.mountCalls != 1 {
					t.Fatalf("recovery mounted %d times through the current mount service, want 1", mounter.mountCalls)
				}
			})

			select {
			case got := <-currentUnmounts:
				t.Errorf("sent %+v to a mount service that does not own the mount", got)
			default:
			}

			t.Run("current", func(t *testing.T) {
				stage, stateDir, mounts := stagedThrough(t, goneEndpoint)
				restarted := restartNodeServer(t, stateDir, goneEndpoint, stage, &fakeMounter{})
				if err := unstage(restarted, stage); status.Code(err) != codes.Internal {
					t.Fatalf("unstage with the current mount service down = %v, want Internal", err)
				}
				if remaining, err := mounts.List(); err != nil || len(remaining) != 1 {
					t.Fatalf("failed unstage changed the staging mount: %v, list error: %v", remaining, err)
				}
			})
		})
	}
}

// A retired mount service that still answers decides about its mounts. If
// it cannot stop one, unstage fails and recovery mounts no replacement.
func TestMountStateRetiredMountServiceFailsToUnmount(t *testing.T) {
	retiredEndpoint := serveMountService(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(mountmanager.ErrorResponse{Error: "timed out waiting for weed mount to stop"})
	})
	currentEndpoint, _ := startFakeMountService(t)
	stage, stateDir, mounts := stagedThrough(t, retiredEndpoint)

	mounter := &fakeMounter{}
	restarted := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter)
	if _, err := restarted.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
		VolumeId: stagedVolumeID, StagingTargetPath: stage,
	}); status.Code(err) != codes.Internal {
		t.Fatalf("unstage of a mount its service could not stop = %v, want Internal", err)
	}
	if remaining, err := mounts.List(); err != nil || len(remaining) != 1 {
		t.Fatalf("failed unstage changed the staging mount: %v, list error: %v", remaining, err)
	}

	restarted.isHealthyFn = func(string) bool { return false }
	restarted.recoverVolume(stagedVolumeID)
	if mounter.mountCalls != 0 {
		t.Fatalf("recovery mounted a replacement %d time(s) while the old mount was not stopped", mounter.mountCalls)
	}
}
