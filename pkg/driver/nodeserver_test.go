//go:build linux
// +build linux

package driver

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/seaweedfs/seaweedfs/weed/pb/mount_pb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/mount-utils"
)

// fakeMounter records Mount/Unmount calls and reports success without
// touching the real mount service.
type fakeMounter struct {
	mountCalls   int
	unmountCalls int
	lastTarget   string
	mountErr     error
	// podMounts and podUnmounts list the targets of the mounts made for
	// single pods and of those stopped again.
	podMounts   []string
	podUnmounts []string
	// podUnmountErr fails the stop of a pod's mount.
	podUnmountErr error
}

func (f *fakeMounter) Mount(target string) (Unmounter, error) {
	f.mountCalls++
	f.lastTarget = target
	if f.mountErr != nil {
		return nil, f.mountErr
	}
	return &fakeUnmounter{parent: f}, nil
}

// MountForPod also enters the mount in a fake mount table, where the node
// plugin would find the mount that a mount service makes.
func (f *fakeMounter) MountForPod(target string) (Unmounter, error) {
	if f.mountErr != nil {
		return nil, f.mountErr
	}
	f.podMounts = append(f.podMounts, target)
	if mounts, ok := mountutil.(*mount.FakeMounter); ok {
		if err := mounts.Mount("seaweedfs", target, "fuse.seaweedfs", nil); err != nil {
			return nil, err
		}
	}
	return &fakeUnmounter{parent: f, podTarget: target}, nil
}

type fakeUnmounter struct {
	parent    *fakeMounter
	podTarget string
}

func (f *fakeUnmounter) Unmount() error {
	if f.podTarget == "" {
		f.parent.unmountCalls++
		return nil
	}
	f.parent.podUnmounts = append(f.parent.podUnmounts, f.podTarget)
	if f.parent.podUnmountErr != nil {
		return f.parent.podUnmountErr
	}
	if mounts, ok := mountutil.(*mount.FakeMounter); ok {
		return mounts.Unmount(f.podTarget)
	}
	return nil
}

type mountFunc func(target string) (Unmounter, error)

func (f mountFunc) Mount(target string) (Unmounter, error) { return f(target) }

func (f mountFunc) MountForPod(target string) (Unmounter, error) { return f(target) }

// newTestNodeServer returns a NodeServer with all mount/filesystem
// factories replaced so tests do not touch the mount service or k8s API.
// The health monitor is not started.
func newTestNodeServer(t *testing.T, fake *fakeMounter) *NodeServer {
	t.Helper()
	ns := &NodeServer{
		Driver:        &SeaweedFsDriver{},
		volumeMutexes: NewKeyMutex(),
		stopCh:        make(chan struct{}),
		mounterFactory: func(volumeID string, readOnly bool, driver *SeaweedFsDriver, volContext map[string]string) (Mounter, error) {
			return fake, nil
		},
		capacityFn: func(volumeID string) (int64, error) {
			// Skip quota application in tests.
			return 0, errors.New("capacity not available in test")
		},
		isHealthyFn:      func(path string) bool { return true },
		cleanupStagingFn: func(path string) error { return nil },
		unmountFn:        func(path string) error { return nil },
		bindMountFn: func(source, target string, readOnly bool) error {
			// Create the target so follow-up checkMount calls see a directory.
			return nil
		},
	}
	return ns
}

func TestStageNewVolumeUsesInjectedFactories(t *testing.T) {
	fake := &fakeMounter{}
	ns := newTestNodeServer(t, fake)

	// Volume.Stage's checkMount will try to create the staging directory if
	// it does not exist, so point it at a tempdir.
	stagingPath := filepath.Join(t.TempDir(), "staging")

	vol, err := ns.stageNewVolume("vol-1", stagingPath, map[string]string{"collection": "c"}, false)
	if err != nil {
		t.Fatalf("stageNewVolume failed: %v", err)
	}
	if vol == nil {
		t.Fatal("stageNewVolume returned nil volume")
	}
	if fake.mountCalls != 1 {
		t.Errorf("expected 1 mount call, got %d", fake.mountCalls)
	}
	if fake.lastTarget != stagingPath {
		t.Errorf("expected mount target %q, got %q", stagingPath, fake.lastTarget)
	}
	if vol.VolumeId != "vol-1" {
		t.Errorf("expected volume id %q, got %q", "vol-1", vol.VolumeId)
	}
	if vol.StagedPath != stagingPath {
		t.Errorf("expected staged path %q, got %q", stagingPath, vol.StagedPath)
	}
}

func TestStageNewVolumePropagatesMounterError(t *testing.T) {
	wantErr := errors.New("mount refused")
	ns := newTestNodeServer(t, nil)
	ns.mounterFactory = func(volumeID string, readOnly bool, driver *SeaweedFsDriver, volContext map[string]string) (Mounter, error) {
		return nil, wantErr
	}

	_, err := ns.stageNewVolume("vol-1", t.TempDir(), nil, false)
	if !errors.Is(err, wantErr) {
		t.Fatalf("expected error %v, got %v", wantErr, err)
	}
}

func TestStageNewVolumeAppliesPersistedVolumeAttributes(t *testing.T) {
	var capturedVolContext map[string]string
	ns := newTestNodeServer(t, &fakeMounter{})
	ns.mounterFactory = func(volumeID string, readOnly bool, driver *SeaweedFsDriver, volContext map[string]string) (Mounter, error) {
		capturedVolContext = volContext
		return &fakeMounter{}, nil
	}
	ns.vacLoader = func(_ context.Context, volumeID string) (map[string]string, error) {
		return map[string]string{
			"diskType":          "ssd",
			"concurrentReaders": "64",
			"collection":        "must-not-apply",
		}, nil
	}

	stagingPath := filepath.Join(t.TempDir(), "staging")
	if _, err := ns.stageNewVolume("/buckets/pvc-1", stagingPath, map[string]string{"collection": "c", "concurrentReaders": "128"}, false); err != nil {
		t.Fatalf("stageNewVolume failed: %v", err)
	}

	if capturedVolContext["diskType"] != "ssd" {
		t.Errorf("persisted diskType not applied: %v", capturedVolContext)
	}
	if capturedVolContext["concurrentReaders"] != "64" {
		t.Errorf("persisted concurrentReaders not overriding PV value: %v", capturedVolContext)
	}
	if capturedVolContext["collection"] != "c" {
		t.Errorf("structural key leaked from persisted store: %v", capturedVolContext)
	}
}

func TestStageNewVolumeFailsWhenVacStoreUnreadable(t *testing.T) {
	ns := newTestNodeServer(t, &fakeMounter{})
	ns.vacLoader = func(_ context.Context, volumeID string) (map[string]string, error) {
		return nil, errors.New("filer unreachable")
	}

	stagingPath := filepath.Join(t.TempDir(), "staging")
	_, err := ns.stageNewVolume("vol-1", stagingPath, map[string]string{"concurrentReaders": "128"}, false)
	if err == nil {
		t.Fatal("stageNewVolume must fail when the VAC store is unreadable")
	}
}

func TestStageNewVolumeFallsBackWhenNoVacEntry(t *testing.T) {
	var capturedVolContext map[string]string
	ns := newTestNodeServer(t, &fakeMounter{})
	ns.mounterFactory = func(volumeID string, readOnly bool, driver *SeaweedFsDriver, volContext map[string]string) (Mounter, error) {
		capturedVolContext = volContext
		return &fakeMounter{}, nil
	}
	ns.vacLoader = func(_ context.Context, volumeID string) (map[string]string, error) {
		return nil, nil
	}

	stagingPath := filepath.Join(t.TempDir(), "staging")
	if _, err := ns.stageNewVolume("vol-1", stagingPath, map[string]string{"concurrentReaders": "128"}, false); err != nil {
		t.Fatalf("stageNewVolume must proceed when no VAC entry exists: %v", err)
	}
	if capturedVolContext["concurrentReaders"] != "128" {
		t.Errorf("PV attributes must stay intact when no VAC entry exists: %v", capturedVolContext)
	}
}

func TestStageNewVolumeRejectsWritebackDlmCombo(t *testing.T) {
	ns := newTestNodeServer(t, &fakeMounter{})
	ns.vacLoader = func(_ context.Context, volumeID string) (map[string]string, error) {
		return map[string]string{"writebackCache": "true"}, nil
	}

	stagingPath := filepath.Join(t.TempDir(), "staging")
	_, err := ns.stageNewVolume("/buckets/pvc-1", stagingPath, map[string]string{"dlm": "true"}, false)
	if err == nil {
		t.Fatal("expected combo rejection")
	}
	if !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("error should name the exclusivity: %v", err)
	}
}

func TestStageNewVolumeValidatesMergedValues(t *testing.T) {
	ns := newTestNodeServer(t, &fakeMounter{})
	ns.vacLoader = func(_ context.Context, volumeID string) (map[string]string, error) {
		return map[string]string{"concurrentReaders": "64"}, nil
	}

	stagingPath := filepath.Join(t.TempDir(), "staging")
	// Static PV attribute with a typo: stage must fail with an invalid
	// argument error instead of a weed mount flag parse failure.
	_, err := ns.stageNewVolume("/buckets/pvc-1", stagingPath, map[string]string{"writebackCache": "yes"}, false)
	if err == nil || !strings.Contains(err.Error(), "invalid argument") {
		t.Fatalf("expected invalid argument error, got %v", err)
	}
}

// The volume is tracked only after its mount succeeds, so the orphan sweep
// must stay off the staging path for the whole NodeStageVolume call.
func TestNodeStageVolumeHoldsOffOrphanSweep(t *testing.T) {
	root := t.TempDir()
	stagingPath := filepath.Join(root, "kubernetes.io", "csi", "seaweedfs-csi-driver", "stagehash", globalMountSuffix)

	ns := newTestNodeServer(t, nil)
	ns.Driver.KubeletPluginsDir = root
	ns.isMountPointFn = func(string) (bool, error) { return false, nil }
	ns.mounterFactory = func(volumeID string, readOnly bool, driver *SeaweedFsDriver, volContext map[string]string) (Mounter, error) {
		return mountFunc(func(target string) (Unmounter, error) {
			old := time.Now().Add(-sweepGracePeriod - time.Minute)
			if err := os.Chtimes(target, old, old); err != nil {
				t.Fatalf("chtimes %s: %v", target, err)
			}
			ns.sweepOrphanGlobalMounts()
			if _, err := os.Stat(target); err != nil {
				t.Errorf("orphan sweep removed %s while it was being staged: %v", target, err)
			}
			return &fakeUnmounter{parent: &fakeMounter{}}, nil
		}), nil
	}

	_, err := ns.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
		VolumeId:          "/buckets/pvc-stage",
		StagingTargetPath: stagingPath,
		VolumeCapability:  &csi.VolumeCapability{},
	})
	if err != nil {
		t.Fatalf("NodeStageVolume: %v", err)
	}
}

// A restarted node plugin tracks no volume, while their weed mounts and local
// sockets are still there.
func TestNodeExpandVolumeUntracked(t *testing.T) {
	ns := newTestNodeServer(t, &fakeMounter{})
	// t.TempDir is too long for a unix socket.
	dir, err := os.MkdirTemp("", "ex")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ns.Driver.volumeSocketDir = dir

	listener, err := net.Listen("unix", GetLocalSocket(dir, stagedVolumeID))
	if err != nil {
		t.Fatal(err)
	}
	recorder := &quotaRecorder{capacities: make(chan int64, 1)}
	server := grpc.NewServer()
	mount_pb.RegisterSeaweedMountServer(server, recorder)
	go server.Serve(listener)
	t.Cleanup(server.Stop)

	expand := func(volumeID string) error {
		_, err := ns.NodeExpandVolume(context.Background(), &csi.NodeExpandVolumeRequest{
			VolumeId:      volumeID,
			VolumePath:    "/target",
			CapacityRange: &csi.CapacityRange{RequiredBytes: 5 << 30},
		})
		return err
	}

	if err := expand(stagedVolumeID); err != nil {
		t.Fatalf("expand: %v", err)
	}
	select {
	case got := <-recorder.capacities:
		if got != 5<<30 {
			t.Errorf("the mount was told capacity %d, want %d", got, int64(5<<30))
		}
	default:
		t.Error("the mount was not told the new capacity")
	}

	// a pod with a weed mount of its own, and no staging mount
	podListener, err := net.Listen("unix", GetLocalSocket(dir, podMountName("pod-only", "/target")))
	if err != nil {
		t.Fatal(err)
	}
	podRecorder := &quotaRecorder{capacities: make(chan int64, 1)}
	podServer := grpc.NewServer()
	mount_pb.RegisterSeaweedMountServer(podServer, podRecorder)
	go podServer.Serve(podListener)
	t.Cleanup(podServer.Stop)
	if err := expand("pod-only"); err != nil {
		t.Fatalf("expand of a volume with only a pod's mount: %v", err)
	}
	select {
	case got := <-podRecorder.capacities:
		if got != 5<<30 {
			t.Errorf("the pod's mount was told capacity %d, want %d", got, int64(5<<30))
		}
	default:
		t.Error("the pod's mount was not told the new capacity")
	}

	// a staging mount and a pod's own mount are both told
	bothRecorders := make(map[string]*quotaRecorder)
	for _, name := range []string{"both", podMountName("both", "/target")} {
		listener, err := net.Listen("unix", GetLocalSocket(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		bothRecorders[name] = &quotaRecorder{capacities: make(chan int64, 1)}
		server := grpc.NewServer()
		mount_pb.RegisterSeaweedMountServer(server, bothRecorders[name])
		go server.Serve(listener)
		t.Cleanup(server.Stop)
	}
	if err := expand("both"); err != nil {
		t.Fatalf("expand of a volume with a staging and a pod's mount: %v", err)
	}
	for name, recorder := range bothRecorders {
		select {
		case got := <-recorder.capacities:
			if got != 5<<30 {
				t.Errorf("mount %q was told capacity %d, want %d", name, got, int64(5<<30))
			}
		default:
			t.Errorf("mount %q was not told the new capacity", name)
		}
	}

	if err := expand("/buckets/not-on-this-node"); status.Code(err) != codes.NotFound {
		t.Errorf("expand of a volume without a mount: %v, want NotFound", err)
	}

	// left behind by a mount that is gone
	if err := os.WriteFile(GetLocalSocket(dir, "stale"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := expand("stale"); status.Code(err) != codes.Internal {
		t.Errorf("expand of a volume whose mount does not answer: %v, want Internal", err)
	}

	// a staging mount that is gone does not keep the pod's own mount small
	if err := os.WriteFile(GetLocalSocket(dir, "stale-staging"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	podListener, err = net.Listen("unix", GetLocalSocket(dir, podMountName("stale-staging", "/target")))
	if err != nil {
		t.Fatal(err)
	}
	podServer = grpc.NewServer()
	mount_pb.RegisterSeaweedMountServer(podServer, podRecorder)
	go podServer.Serve(podListener)
	t.Cleanup(podServer.Stop)
	if err := expand("stale-staging"); status.Code(err) != codes.Internal {
		t.Errorf("expand of a volume whose staging mount does not answer: %v, want Internal", err)
	}
	select {
	case got := <-podRecorder.capacities:
		if got != 5<<30 {
			t.Errorf("the pod's mount was told capacity %d, want %d", got, int64(5<<30))
		}
	default:
		t.Error("the pod's mount was not told the new capacity while the staging mount does not answer")
	}
}

func TestNodePublishVolumeReadOnlyMountOption(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags []string
		// left writable by a driver that did not read mount flags
		recorded, mounted bool
		want              bool
	}{
		{"no mount options", nil, false, false, false},
		{"ro", []string{"noatime", "ro"}, false, false, true},
		{"ro, published before", []string{"ro"}, true, true, false},
		{"ro, published before, not recorded", []string{"ro"}, false, true, false},
		{"ro, published before, mount gone", []string{"ro"}, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := newTestNodeServer(t, &fakeMounter{})
			original := isMountedWritableFn
			t.Cleanup(func() { isMountedWritableFn = original })
			isMountedWritableFn = func(string) (bool, error) { return tc.mounted, nil }
			var bound []bool
			ns.bindMountFn = func(source, target string, readOnly bool) error {
				bound = append(bound, readOnly)
				return nil
			}
			dir := t.TempDir()
			vol := &Volume{
				VolumeId:      stagedVolumeID,
				StagedPath:    filepath.Join(dir, "stage"),
				mountEndpoint: ns.Driver.mountEndpoint,
				bindMountFn:   ns.bindMountFn,
			}
			if tc.recorded {
				vol.AddPublishPath(filepath.Join(dir, "target"), false)
			}
			ns.volumes.Store(stagedVolumeID, vol)
			req := &csi.NodePublishVolumeRequest{
				VolumeId:          stagedVolumeID,
				StagingTargetPath: filepath.Join(dir, "stage"),
				TargetPath:        filepath.Join(dir, "target"),
				VolumeCapability: &csi.VolumeCapability{
					AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{MountFlags: tc.flags}},
					AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
				},
			}
			// A repeated publish must agree with the first one.
			for range 2 {
				if _, err := ns.NodePublishVolume(context.Background(), req); err != nil {
					t.Fatalf("publish: %v", err)
				}
			}
			if len(bound) == 0 || slices.Contains(bound, !tc.want) {
				t.Errorf("bound with readOnly %v, want %v each time", bound, tc.want)
			}
			volume, _ := ns.volumes.Load(stagedVolumeID)
			if recorded, _ := volume.(*Volume).publishPaths.Load(req.TargetPath); recorded != tc.want {
				t.Errorf("recorded with readOnly %v, want %v", recorded, tc.want)
			}
		})
	}
}

func TestIsMountedWritable(t *testing.T) {
	original := mountutil
	t.Cleanup(func() { mountutil = original })
	mountutil = mount.NewFakeMounter([]mount.MountPoint{
		{Path: "/target/rw", Opts: []string{"rw", "relatime"}},
		{Path: "/target/ro", Opts: []string{"ro", "relatime"}},
		{Path: "/target/covered", Opts: []string{"rw"}},
		{Path: "/target/covered", Opts: []string{"ro"}},
		{Path: `/target/a\040b`, Opts: []string{"rw"}},
	})
	for path, want := range map[string]bool{"/target/rw": true, "/target/ro": false, "/target/covered": false, "/target/a b": true, "/target/none": false} {
		if got, err := isMountedWritable(path); got != want || err != nil {
			t.Errorf("%s: %v, %v, want %v", path, got, err, want)
		}
	}
}

// Without the mount table the mode of the target is unknown, and nothing may be
// recorded about it.
func TestNodePublishVolumeUnknownMode(t *testing.T) {
	ns := newTestNodeServer(t, &fakeMounter{})
	original := isMountedWritableFn
	t.Cleanup(func() { isMountedWritableFn = original })
	isMountedWritableFn = func(string) (bool, error) { return false, errors.New("no mount table") }
	dir := t.TempDir()
	vol := &Volume{VolumeId: stagedVolumeID, StagedPath: filepath.Join(dir, "stage"), mountEndpoint: ns.Driver.mountEndpoint}
	ns.volumes.Store(stagedVolumeID, vol)
	_, err := ns.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
		VolumeId:          stagedVolumeID,
		StagingTargetPath: filepath.Join(dir, "stage"),
		TargetPath:        filepath.Join(dir, "target"),
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{MountFlags: []string{"ro"}}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
		},
	})
	if status.Code(err) != codes.Internal {
		t.Errorf("publish: %v, want Internal", err)
	}
	if recorded, ok := vol.publishPaths.Load(filepath.Join(dir, "target")); ok {
		t.Errorf("recorded with readOnly %v", recorded)
	}
}

// remountFails is a mounter whose binds cannot be made read-only.
type remountFails struct{ *mount.FakeMounter }

func (m remountFails) Mount(source, target, fstype string, _ []string) error {
	return errors.Join(m.FakeMounter.Mount(source, target, fstype, []string{"bind"}), errors.New("remount failed"))
}

// A retry must not find the writable half of a read-only bind.
func TestReadOnlyBindIsRolledBack(t *testing.T) {
	original, originalLazy := mountutil, lazyUnmount
	t.Cleanup(func() { mountutil, lazyUnmount = original, originalLazy })
	for _, busy := range []bool{false, true} {
		fake := mount.NewFakeMounter(nil)
		mountutil = remountFails{fake}
		target := t.TempDir()
		lazyUnmount = func(path string) error {
			fake.UnmountFunc = nil
			return fake.Unmount(path)
		}
		if busy {
			fake.UnmountFunc = func(string) error { return errors.New("target is busy") }
		}
		if err := defaultBindMount("/stage", target, true); err == nil || !strings.Contains(err.Error(), "remount failed") {
			t.Errorf("busy %v: bind: %v, want the error of the remount", busy, err)
		}
		if mounts, _ := fake.List(); len(mounts) != 0 {
			t.Errorf("busy %v: left mounted: %v", busy, mounts)
		}
	}
}
