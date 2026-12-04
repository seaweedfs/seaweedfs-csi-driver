//go:build linux

package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/seaweedfs/seaweedfs-csi-driver/pkg/mountmanager"
	"github.com/seaweedfs/seaweedfs/weed/pb/mount_pb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/mount-utils"
)

// currentEndpoint is the mount service of a restarted node plugin in tests
// that fake both its mounts and its answers.
const currentEndpoint = "unix:///tmp/current-mount-service.sock"

func publishRequest(stage, target string) *csi.NodePublishVolumeRequest {
	return &csi.NodePublishVolumeRequest{
		VolumeId: stagedVolumeID, StagingTargetPath: stage, TargetPath: target,
		VolumeCapability: &csi.VolumeCapability{},
	}
}

func unpublishRequest(target string) *csi.NodeUnpublishVolumeRequest {
	return &csi.NodeUnpublishVolumeRequest{VolumeId: stagedVolumeID, TargetPath: target}
}

// recordBinds returns the targets that the tracked volume binds from now on.
func recordBinds(t *testing.T, ns *NodeServer) *[]string {
	t.Helper()
	tracked, ok := ns.volumes.Load(stagedVolumeID)
	if !ok {
		t.Fatal("the staged volume is not tracked")
	}
	var binds []string
	tracked.(*Volume).bindMountFn = func(_, target string, _ bool) error {
		binds = append(binds, target)
		return nil
	}
	return &binds
}

func readMountState(t *testing.T, stateDir string) mountState {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(stateDir, mountStateName(stagedVolumeID)))
	if err != nil {
		t.Fatal(err)
	}
	var state mountState
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	return state
}

// While another mount service holds the staging mount, a pod gets a mount of
// its own through the current service, and loses only that on unpublish.
func TestPublishMountsForPodWhileAnotherServiceHoldsStaging(t *testing.T) {
	ctx := context.Background()
	oldEndpoint, oldUnmounts := startFakeMountService(t)
	stage, stateDir, mounts := stagedThrough(t, oldEndpoint)
	mounter := &fakeMounter{}
	ns := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter)
	ns.mountedFn = func(string, string) (bool, error) { return false, nil }
	var mountedReadOnly []bool
	ns.mounterFactory = func(_ string, readOnly bool, _ *SeaweedFsDriver, _ map[string]string) (Mounter, error) {
		mountedReadOnly = append(mountedReadOnly, readOnly)
		return mounter, nil
	}
	binds := recordBinds(t, ns)

	target := filepath.Join(t.TempDir(), "target")
	request := publishRequest(stage, target)
	request.Readonly = true
	// Kubelet can repeat a publish that already succeeded.
	for range 2 {
		if _, err := ns.NodePublishVolume(ctx, request); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}
	if !slices.Equal(mounter.podMounts, []string{target}) || len(*binds) != 0 {
		t.Fatalf("mounted for the pod at %v and bound %v, want one mount at %s and no bind", mounter.podMounts, *binds, target)
	}
	if !slices.Equal(mountedReadOnly, []bool{true}) {
		t.Errorf("read-only settings of the pod's mounts = %v, want one read-only mount", mountedReadOnly)
	}
	state := readMountState(t, stateDir)
	if state.PodMounts[target] != currentEndpoint || !state.PublishPaths[target] {
		t.Errorf("recorded pod mounts %v and publish paths %v, want %s read-only and mounted by %s",
			state.PodMounts, state.PublishPaths, target, currentEndpoint)
	}
	if state.MountEndpoint != oldEndpoint {
		t.Errorf("the staging mount is recorded for %q, want %q", state.MountEndpoint, oldEndpoint)
	}

	if _, err := ns.NodeUnpublishVolume(ctx, unpublishRequest(target)); err != nil {
		t.Fatalf("unpublish: %v", err)
	}
	if !slices.Equal(mounter.podUnmounts, []string{target}) {
		t.Fatalf("stopped the pod mounts at %v, want %s", mounter.podUnmounts, target)
	}
	if remaining, err := mounts.List(); err != nil || len(remaining) != 1 || remaining[0].Path != stage {
		t.Fatalf("after unpublish only the staging mount should remain: %v, list error: %v", remaining, err)
	}
	if state := readMountState(t, stateDir); len(state.PodMounts) != 0 || len(state.PublishPaths) != 0 {
		t.Errorf("the record keeps pod mounts %v and publish paths %v after unpublish", state.PodMounts, state.PublishPaths)
	}
	select {
	case got := <-oldUnmounts:
		t.Errorf("sent %+v to the mount service of the staging mount", got)
	default:
	}
}

// When no record names the mount service of the staging mount, the current
// service is asked whether the mount is its own. If it cannot be asked, the
// staging mount is bound as before.
func TestPublishAsksCurrentServiceAboutUnrecordedStaging(t *testing.T) {
	for name, tc := range map[string]struct {
		mounted      bool
		err          error
		wantPodMount bool
		wantEndpoint string
	}{
		"its own":       {mounted: true, wantEndpoint: currentEndpoint},
		"not its own":   {wantPodMount: true},
		"cannot answer": {err: errors.New("404 page not found")},
	} {
		t.Run(name, func(t *testing.T) {
			stage, stateDir, _ := stagedThrough(t, "")
			mounter := &fakeMounter{}
			ns := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter)
			var asked []string
			ns.mountedFn = func(volumeID, target string) (bool, error) {
				asked = append(asked, volumeID+" at "+target)
				return tc.mounted, tc.err
			}
			binds := recordBinds(t, ns)

			target := filepath.Join(t.TempDir(), "target")
			if _, err := ns.NodePublishVolume(context.Background(), publishRequest(stage, target)); err != nil {
				t.Fatalf("publish: %v", err)
			}
			if want := []string{stagedVolumeID + " at " + stage}; !slices.Equal(asked, want) {
				t.Errorf("asked the mount service about %v, want %v", asked, want)
			}
			if podMount := len(mounter.podMounts) == 1; podMount != tc.wantPodMount || len(*binds)+len(mounter.podMounts) != 1 {
				t.Errorf("mounted for the pod at %v and bound %v, want a pod mount: %v", mounter.podMounts, *binds, tc.wantPodMount)
			}
			if got := readMountState(t, stateDir).MountEndpoint; got != tc.wantEndpoint {
				t.Errorf("the staging mount is recorded for %q, want %q", got, tc.wantEndpoint)
			}
		})
	}
}

// A staging mount that this node plugin made through its mount service is
// bound without a question to the service.
func TestPublishBindsOwnStagingWithoutAsking(t *testing.T) {
	ctx := context.Background()
	stage := filepath.Join(t.TempDir(), "stage")
	mounter := &fakeMounter{}
	ns := newTestNodeServer(t, mounter)
	ns.Driver.mountEndpoint = currentEndpoint
	ns.mountedFn = func(volumeID, target string) (bool, error) {
		t.Errorf("asked the mount service about %s at %s", volumeID, target)
		return false, nil
	}
	if _, err := ns.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
		VolumeId: stagedVolumeID, StagingTargetPath: stage, VolumeCapability: &csi.VolumeCapability{},
	}); err != nil {
		t.Fatalf("stage: %v", err)
	}
	binds := recordBinds(t, ns)
	target := filepath.Join(t.TempDir(), "target")
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if !slices.Equal(*binds, []string{target}) || len(mounter.podMounts) != 0 {
		t.Fatalf("bound %v and mounted for the pod at %v, want a bind at %s", *binds, mounter.podMounts, target)
	}
}

// The question goes to the current mount service. One that predates the
// request answers 404, which leaves the staging mount in use as before.
func TestMountedByCurrentServiceAsksTheMountService(t *testing.T) {
	stage := "/staging/of/" + stagedVolumeID
	answering := serveMountService(t, func(w http.ResponseWriter, r *http.Request) {
		var req mountmanager.MountedRequest
		if r.Method != http.MethodPost || r.URL.Path != "/mounted" || json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "expected a mounted request", http.StatusBadRequest)
			return
		}
		json.NewEncoder(w).Encode(mountmanager.MountedResponse{Mounted: req.VolumeID == stagedVolumeID && req.TargetPath == stage})
	})
	older := serveMountService(t, http.NotFound)

	ns := newTestNodeServer(t, &fakeMounter{})
	ns.Driver.mountEndpoint = answering
	for target, want := range map[string]bool{stage: true, "/another/target": false} {
		if mounted, err := ns.mountedByCurrentService(stagedVolumeID, target); err != nil || mounted != want {
			t.Errorf("mounted at %s = %v, %v, want %v", target, mounted, err, want)
		}
	}

	ns.Driver.mountEndpoint = older
	if _, err := ns.mountedByCurrentService(stagedVolumeID, stage); err == nil {
		t.Fatal("a mount service without the request gave an answer")
	}
	vol := &Volume{VolumeId: stagedVolumeID, StagedPath: stage, mountEndpoint: "unix:///tmp/another-mount-service.sock"}
	if ns.stagedByOtherService(vol) {
		t.Fatal("pods leave a staging mount although the current mount service cannot mount for them")
	}
}

// A pod's mount shares neither the local socket nor the cache dir of the
// staging mount, which keep their names, and the node plugin tracks the
// socket that the mount was asked to listen on.
func TestPodMountHasItsOwnSocketAndCacheDir(t *testing.T) {
	mountRequests := make(chan mountmanager.MountRequest, 1)
	endpoint := serveMountService(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mounted":
			json.NewEncoder(w).Encode(mountmanager.MountedResponse{})
		case "/mount":
			var req mountmanager.MountRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mountRequests <- req
			json.NewEncoder(w).Encode(mountmanager.MountResponse{LocalSocket: req.LocalSocket})
		default:
			http.NotFound(w, r)
		}
	})
	stage, stateDir, _ := stagedThrough(t, "unix:///tmp/old-mount-service.sock")
	ns := restartNodeServer(t, stateDir, endpoint, stage, &fakeMounter{})
	ns.Driver.CacheDir = t.TempDir()
	ns.mounterFactory = newMounter

	target := filepath.Join(t.TempDir(), "target")
	if _, err := ns.NodePublishVolume(context.Background(), publishRequest(stage, target+"/")); err != nil {
		t.Fatalf("publish: %v", err)
	}
	var req mountmanager.MountRequest
	select {
	case req = <-mountRequests:
	default:
		t.Fatal("publish sent no mount request to the mount service")
	}
	if req.VolumeID != stagedVolumeID || req.TargetPath != target {
		t.Fatalf("asked for a mount of %q at %q, want %q at %q", req.VolumeID, req.TargetPath, stagedVolumeID, target)
	}
	if staging := GetLocalSocket(ns.Driver.volumeSocketDir, stagedVolumeID); req.LocalSocket == staging {
		t.Errorf("the pod's mount takes over the local socket %s of the staging mount", staging)
	}
	if staging := GetCacheDir(ns.Driver.CacheDir, stagedVolumeID); req.CacheDir == staging {
		t.Errorf("the pod's mount shares the cache dir %s of the staging mount", staging)
	}
	for _, arg := range []string{"-dir=" + target, "-localSocket=" + req.LocalSocket, "-cacheDir=" + req.CacheDir} {
		if !slices.Contains(req.MountArgs, arg) {
			t.Errorf("weed mount is not started with %s: %v", arg, req.MountArgs)
		}
	}
	tracked, _ := ns.volumes.Load(stagedVolumeID)
	pm, ok := tracked.(*Volume).podMounts.Load(target)
	if !ok || pm.(*podMount).localSocket != req.LocalSocket {
		t.Errorf("the pod mount is tracked as %+v, want the local socket %s", pm, req.LocalSocket)
	}
	name := podMountName(stagedVolumeID, target)
	if podMountName(stagedVolumeID, target+"-2") == name || podMountName(stagedVolumeID, target+"/") != name {
		t.Error("a pod mount is not named after its volume and its clean target alone")
	}
}

// publish answers with the path that the target shows, which the monitor
// binds into the pod's containers again.
func TestPublishReturnsThePathTheTargetShows(t *testing.T) {
	for _, podMount := range []bool{true, false} {
		stage, stateDir, _ := stagedThrough(t, "unix:///tmp/old-mount-service.sock")
		ns := restartNodeServer(t, stateDir, currentEndpoint, stage, &fakeMounter{})
		ns.mountedFn = func(string, string) (bool, error) { return !podMount, nil }
		tracked, _ := ns.volumes.Load(stagedVolumeID)
		target := filepath.Join(t.TempDir(), "target")
		want := stage
		if podMount {
			want = target
		}
		if source, err := ns.publish(tracked.(*Volume), stage, target, false); err != nil || source != want {
			t.Errorf("publish with a pod mount (%v) shows %q, %v, want %q", podMount, source, err, want)
		}
	}
}

// A restarted node plugin tracks the pod mounts that are still mounted, and
// stops each through the mount service that started it.
func TestMountStateRestoresPodMounts(t *testing.T) {
	ctx := context.Background()
	stage, stateDir, mounts := stagedThrough(t, "unix:///tmp/old-mount-service.sock")
	podEndpoint, podUnmounts := startFakeMountService(t)
	ns := restartNodeServer(t, stateDir, podEndpoint, stage, &fakeMounter{})
	ns.mountedFn = func(string, string) (bool, error) { return false, nil }
	kept := filepath.Join(t.TempDir(), "kept")
	gone := filepath.Join(t.TempDir(), "gone")
	for _, target := range []string{kept, gone} {
		if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err != nil {
			t.Fatalf("publish %s: %v", target, err)
		}
	}

	// The node plugin has moved on to a third mount service since.
	restarted := restartNodeServer(t, stateDir, currentEndpoint, stage, &fakeMounter{}, kept)
	tracked, ok := restarted.volumes.Load(stagedVolumeID)
	if !ok {
		t.Fatal("lost the staged volume across restart")
	}
	if _, ok := tracked.(*Volume).podMounts.Load(gone); ok || tracked.(*Volume).HasPublishPath(gone) {
		t.Errorf("restored the pod mount at %s, which is not mounted any more", gone)
	}
	// A later publish rewrites the record. Each mount keeps its service.
	restarted.mountedFn = func(string, string) (bool, error) { return false, nil }
	later := filepath.Join(t.TempDir(), "later")
	if _, err := restarted.NodePublishVolume(ctx, publishRequest(stage, later)); err != nil {
		t.Fatalf("publish %s: %v", later, err)
	}
	if got, want := readMountState(t, stateDir).PodMounts, map[string]string{kept: podEndpoint, later: currentEndpoint}; !maps.Equal(got, want) {
		t.Errorf("recorded pod mounts %v, want %v", got, want)
	}
	if _, err := restarted.NodeUnpublishVolume(ctx, unpublishRequest(kept)); err != nil {
		t.Fatalf("unpublish: %v", err)
	}
	select {
	case got := <-podUnmounts:
		if got.VolumeID != stagedVolumeID || got.TargetPath != kept {
			t.Errorf("unmounted volume %q at %q, want %q at %q", got.VolumeID, got.TargetPath, stagedVolumeID, kept)
		}
	default:
		t.Error("unpublish did not reach the mount service of the pod's mount")
	}
	// The mount service only acknowledged the request, as a restarted one
	// does for a mount it does not know.
	for _, mounted := range mounts.GetLog() {
		if mounted.Action == mount.FakeActionUnmount && mounted.Target == kept {
			return
		}
	}
	t.Errorf("the node plugin did not check that %s is detached", kept)
}

// A record that names an unusable mount service for a pod mount is invalid.
func TestMountStateSkipsRecordWithBadPodMountEndpoint(t *testing.T) {
	ns := newTestNodeServer(t, &fakeMounter{})
	ns.Driver.MountStateDir = t.TempDir()
	ns.Driver.mountEndpoint = currentEndpoint
	stage, target := "/staging", "/target"
	record := fmt.Sprintf(`{"volumeId":"bad","stagingPath":%q,"volumeContext":{},"publishPaths":{%q:false},"podMounts":{%q:"tcp://127.0.0.1:1"}}`,
		stage, target, target)
	if err := os.WriteFile(filepath.Join(ns.Driver.MountStateDir, mountStateName("bad")), []byte(record), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ns.restoreMountState(func() (map[string]string, error) {
		return map[string]string{stage: "0:12", target: "0:13"}, nil
	}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if _, ok := ns.volumes.Load("bad"); ok {
		t.Fatal("restored a record whose pod mount names an unusable mount service")
	}
}

// Recovery of the staging mount concerns the pods that are bound to it. A
// pod with a mount of its own keeps that mount.
func TestRecoveryLeavesPodMountsAlone(t *testing.T) {
	ctx := context.Background()
	oldEndpoint, _ := startFakeMountService(t)
	stage, stateDir, _ := stagedThrough(t, oldEndpoint)
	bound := filepath.Join(t.TempDir(), "bound")
	original := restartNodeServer(t, stateDir, oldEndpoint, stage, &fakeMounter{})
	if _, err := original.NodePublishVolume(ctx, publishRequest(stage, bound)); err != nil {
		t.Fatalf("publish before the switch: %v", err)
	}

	mounter := &fakeMounter{}
	ns := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter, bound)
	ns.mountedFn = func(string, string) (bool, error) { return false, nil }
	own := filepath.Join(t.TempDir(), "own")
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, own)); err != nil {
		t.Fatalf("publish after the switch: %v", err)
	}

	var unmounted, rebound []string
	ns.unmountFn = func(path string) error {
		unmounted = append(unmounted, path)
		return nil
	}
	ns.bindMountFn = func(_, target string, _ bool) error {
		rebound = append(rebound, target)
		return nil
	}
	ns.isHealthyFn = func(path string) bool { return path != stage }
	ns.recoverVolume(stagedVolumeID)

	if mounter.mountCalls != 1 {
		t.Fatalf("recovery staged the volume %d times, want 1", mounter.mountCalls)
	}
	if !slices.Equal(unmounted, []string{bound}) || !slices.Equal(rebound, []string{bound}) {
		t.Errorf("recovery unmounted %v and bound %v, want only %s", unmounted, rebound, bound)
	}
	if len(mounter.podUnmounts) != 0 {
		t.Errorf("recovery stopped the pod mounts at %v", mounter.podUnmounts)
	}
	tracked, _ := ns.volumes.Load(stagedVolumeID)
	vol := tracked.(*Volume)
	if _, ok := vol.podMounts.Load(own); !ok || !vol.HasPublishPath(own) || !vol.HasPublishPath(bound) {
		t.Error("the recovered volume lost a publish path or its pod mount")
	}
	state := readMountState(t, stateDir)
	if state.PodMounts[own] != currentEndpoint || state.MountEndpoint != currentEndpoint {
		t.Errorf("recorded pod mounts %v and staging by %q, want both by %s", state.PodMounts, state.MountEndpoint, currentEndpoint)
	}
}

// The monitor publishes a pod again whose own mount has died: with a new
// mount of its own, or bound to the staging mount once that belongs to the
// current mount service. A mount whose daemon still answers is left alone.
func TestMonitorRepublishesDeadPodMount(t *testing.T) {
	for name, tc := range map[string]struct {
		probe         error
		statfs        error
		stagingMoved  bool
		stagingDown   bool
		repairFails   bool
		wantPodMounts int
		wantBinds     int
	}{
		"repair fails while staging hangs":   {statfs: syscall.ENOTCONN, stagingDown: true, repairFails: true, wantPodMounts: 1},
		"staging hangs":                      {statfs: syscall.ENOTCONN, stagingDown: true, stagingMoved: true, wantPodMounts: 2},
		"staging still with another service": {statfs: syscall.ENOTCONN, wantPodMounts: 2},
		"staging with the current service":   {statfs: syscall.ENOTCONN, stagingMoved: true, wantPodMounts: 1, wantBinds: 1},
		"daemon still answers":               {wantPodMounts: 1},
		"probe finds a dead daemon":          {probe: syscall.ENOTCONN, statfs: syscall.ENOTCONN, wantPodMounts: 2},
		"probe proves nothing":               {probe: syscall.EPERM, wantPodMounts: 1},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			stage, stateDir, _ := stagedThrough(t, "unix:///tmp/old-mount-service.sock")
			mounter := &fakeMounter{}
			ns := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter)
			stagingMoved := false
			ns.mountedFn = func(string, string) (bool, error) { return stagingMoved, nil }
			target := filepath.Join(t.TempDir(), "target")
			if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err != nil {
				t.Fatalf("publish: %v", err)
			}
			binds := recordBinds(t, ns)

			origMountPoint, origStatfs := isLikelyNotMountPointFn, statfsFn
			isLikelyNotMountPointFn = func(string) (bool, error) { return false, tc.probe }
			statfsFn = func(string) error { return tc.statfs }
			t.Cleanup(func() { isLikelyNotMountPointFn, statfsFn = origMountPoint, origStatfs })
			ns.isHealthyFn = func(path string) bool { return path != target && (path != stage || !tc.stagingDown) }
			stagingMoved = tc.stagingMoved
			if tc.repairFails {
				mounter.mountErr = errors.New("the mount service is busy")
			}
			ns.retryPublishPaths(stagedVolumeID)

			if len(mounter.podMounts) != tc.wantPodMounts || len(*binds) != tc.wantBinds {
				t.Fatalf("mounted for the pod at %v and bound %v, want %d mounts and %d binds",
					mounter.podMounts, *binds, tc.wantPodMounts, tc.wantBinds)
			}
			dead := tc.statfs != nil
			if stopped := slices.Equal(mounter.podUnmounts, []string{target}); stopped != dead || len(mounter.podUnmounts) > 1 {
				t.Errorf("stopped the pod mounts at %v, dead: %v", mounter.podUnmounts, dead)
			}
			tracked, _ := ns.volumes.Load(stagedVolumeID)
			_, own := tracked.(*Volume).podMounts.Load(target)
			if want := tc.wantBinds == 0; own != want || !tracked.(*Volume).HasPublishPath(target) {
				t.Errorf("the publish path is tracked as a pod mount: %v, want %v", own, want)
			}
			if _, recorded := readMountState(t, stateDir).PodMounts[target]; recorded != own {
				t.Errorf("the record lists the publish path as a pod mount: %v, want %v", recorded, own)
			}
		})
	}
}

type quotaRecorder struct {
	mount_pb.UnimplementedSeaweedMountServer
	capacities chan int64
}

func (r *quotaRecorder) Configure(_ context.Context, req *mount_pb.ConfigureRequest) (*mount_pb.ConfigureResponse, error) {
	r.capacities <- req.CollectionCapacity
	return &mount_pb.ConfigureResponse{}, nil
}

// A new capacity is told to every weed mount of the volume on the node.
func TestQuotaReachesPodMounts(t *testing.T) {
	dir := t.TempDir()
	recorders := make(map[string]*quotaRecorder)
	for _, name := range []string{"staging", "pod-a", "pod-b"} {
		listener, err := net.Listen("unix", filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		recorders[name] = &quotaRecorder{capacities: make(chan int64, 1)}
		server := grpc.NewServer()
		mount_pb.RegisterSeaweedMountServer(server, recorders[name])
		go server.Serve(listener)
		t.Cleanup(server.Stop)
	}

	vol := &Volume{VolumeId: stagedVolumeID, localSocket: filepath.Join(dir, "staging")}
	vol.podMounts.Store("/pods/a", &podMount{localSocket: filepath.Join(dir, "pod-a")})
	vol.podMounts.Store("/pods/b", &podMount{localSocket: filepath.Join(dir, "pod-b")})
	if err := vol.Quota(5 << 30); err != nil {
		t.Fatalf("quota: %v", err)
	}
	for name, recorder := range recorders {
		select {
		case got := <-recorder.capacities:
			if got != 5<<30 {
				t.Errorf("the mount at %s was told capacity %d, want %d", name, got, 5<<30)
			}
		default:
			t.Errorf("the mount at %s was not told the capacity", name)
		}
	}

	vol.podMounts.Store("/pods/c", &podMount{localSocket: filepath.Join(dir, "missing")})
	if err := vol.Quota(6 << 30); err == nil {
		t.Fatal("quota succeeded although one mount could not be reached")
	}
	for name, recorder := range recorders {
		select {
		case got := <-recorder.capacities:
			if got != 6<<30 {
				t.Errorf("the mount at %s was told capacity %d, want %d", name, got, 6<<30)
			}
		default:
			t.Errorf("a mount that cannot be reached kept the capacity from the mount at %s", name)
		}
	}
}

// expectUnmount checks that the mount service received exactly one unmount
// request, for the staged volume at target, or none if target is empty.
func expectUnmount(t *testing.T, unmounts <-chan mountmanager.UnmountRequest, target string) {
	t.Helper()
	select {
	case got := <-unmounts:
		if target == "" || got.VolumeID != stagedVolumeID || got.TargetPath != target {
			t.Errorf("the mount service was asked to unmount %+v, want target %q", got, target)
		}
	default:
		if target != "" {
			t.Errorf("the mount service was not asked to unmount %s", target)
		}
	}
	select {
	case got := <-unmounts:
		t.Errorf("the mount service was also asked to unmount %+v", got)
	default:
	}
}

// A staging mount of another mount service that no pod uses is not kept for
// the next pod: the volume is staged through the current service, and the
// pod is bound to that mount like every pod after it.
func TestPublishRestagesUnusedStagingOfAnotherService(t *testing.T) {
	ctx := context.Background()
	oldEndpoint, oldUnmounts := startFakeMountService(t)
	stage, stateDir, _ := stagedThrough(t, oldEndpoint)
	mounter := &fakeMounter{}
	ns := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter)
	asked := 0
	ns.mountedFn = func(string, string) (bool, error) {
		asked++
		return false, nil
	}
	ns.fuseMountsFn = func() (map[string]string, error) {
		return map[string]string{stage: "0:12", "/mount/of/another/volume": "0:13"}, nil
	}
	binds := recordBinds(t, ns)

	first := filepath.Join(t.TempDir(), "first")
	second := filepath.Join(t.TempDir(), "second")
	for _, target := range []string{first, second} {
		if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err != nil {
			t.Fatalf("publish %s: %v", target, err)
		}
	}
	expectUnmount(t, oldUnmounts, stage)
	if mounter.mountCalls != 1 || len(mounter.podMounts) != 0 || !slices.Equal(*binds, []string{first, second}) {
		t.Fatalf("staged %d times, mounted for pods at %v and bound %v, want one staging mount bound at both targets",
			mounter.mountCalls, mounter.podMounts, *binds)
	}
	// Once whether the staging mount is another service's, once whether the
	// current service holds it or takes it over before the restage; not
	// again for the second pod: the new staging mount is its own.
	if asked != 2 {
		t.Errorf("asked the mount service %d times, want twice: the new staging mount is its own", asked)
	}
	if tracked, _ := ns.volumes.Load(stagedVolumeID); tracked.(*Volume).adopted {
		t.Error("the staging mount that this node plugin made is tracked as an adopted one")
	}
	if state := readMountState(t, stateDir); state.MountEndpoint != currentEndpoint || len(state.PodMounts) != 0 {
		t.Errorf("recorded the staging mount for %q with pod mounts %v, want %s and none", state.MountEndpoint, state.PodMounts, currentEndpoint)
	}

	// The staging mount now ends through the current mount service.
	for _, target := range []string{first, second} {
		if _, err := ns.NodeUnpublishVolume(ctx, unpublishRequest(target)); err != nil {
			t.Fatalf("unpublish %s: %v", target, err)
		}
	}
	if _, err := ns.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{VolumeId: stagedVolumeID, StagingTargetPath: stage}); err != nil {
		t.Fatalf("unstage: %v", err)
	}
	expectUnmount(t, oldUnmounts, "")
	if mounter.unmountCalls != 1 {
		t.Errorf("the current mount service unmounted the staging mount %d times, want 1", mounter.unmountCalls)
	}
}

// The staging mount of another mount service is stopped only when nothing
// can be using it and its mount service is known, so that it can be waited
// for. Any doubt keeps the mount, and the pod gets a mount of its own.
func TestPublishKeepsStagingOfAnotherServiceThatMayBeInUse(t *testing.T) {
	for name, listMounts := range map[string]func(stage, bound string) (map[string]string, error){
		"a mount service that is not known": func(stage, _ string) (map[string]string, error) {
			return map[string]string{stage: "0:12"}, nil
		},
		"a mount service that does not answer": func(stage, _ string) (map[string]string, error) {
			return map[string]string{stage: "0:12"}, nil
		},
		"a bind that is not tracked": func(stage, _ string) (map[string]string, error) {
			return map[string]string{stage: "0:12", "/pods/unknown/mount": "0:12"}, nil
		},
		"a tracked bind that is not listed": func(stage, _ string) (map[string]string, error) {
			return map[string]string{stage: "0:12"}, nil
		},
		"mounts that cannot be listed": func(string, string) (map[string]string, error) {
			return nil, errors.New("no mountinfo")
		},
		"a staging mount that is not listed": func(string, string) (map[string]string, error) {
			return map[string]string{}, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			oldEndpoint, oldUnmounts := startFakeMountService(t)
			stagedBy := oldEndpoint
			switch name {
			case "a mount service that is not known":
				stagedBy = ""
			case "a mount service that does not answer":
				stagedBy = "unix://" + filepath.Join(t.TempDir(), "gone.sock")
			}
			stage, stateDir, _ := stagedThrough(t, stagedBy)
			bound := filepath.Join(t.TempDir(), "bound")
			var tracked []string
			if name == "a tracked bind that is not listed" {
				original := restartNodeServer(t, stateDir, oldEndpoint, stage, &fakeMounter{})
				if _, err := original.NodePublishVolume(ctx, publishRequest(stage, bound)); err != nil {
					t.Fatalf("publish before the switch: %v", err)
				}
				tracked = []string{bound}
			}
			mounter := &fakeMounter{}
			ns := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter, tracked...)
			ns.mountedFn = func(string, string) (bool, error) { return false, nil }
			ns.fuseMountsFn = func() (map[string]string, error) { return listMounts(stage, bound) }

			target := filepath.Join(t.TempDir(), "target")
			if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err != nil {
				t.Fatalf("publish: %v", err)
			}
			expectUnmount(t, oldUnmounts, "")
			if mounter.mountCalls != 0 || !slices.Equal(mounter.podMounts, []string{target}) {
				t.Fatalf("staged %d times and mounted for pods at %v, want only a pod mount at %s", mounter.mountCalls, mounter.podMounts, target)
			}
		})
	}
}

// When the last pod leaves the staging mount of another mount service while
// pods with mounts of their own remain, kubelet does not unstage the volume.
// It is staged through the current service then, for the pods to come.
func TestUnpublishRestagesStagingThatLostItsLastPod(t *testing.T) {
	for name, tc := range map[string]struct {
		podMounts   []string
		unpublish   string
		wantRestage bool
	}{
		"the last bound pod leaves, pod mounts remain":       {podMounts: []string{"own", "other"}, unpublish: "bound", wantRestage: true},
		"a pod mount leaves, a bound pod and another remain": {podMounts: []string{"own", "other"}, unpublish: "own"},
		"the last pod of the volume leaves":                  {unpublish: "bound"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			oldEndpoint, oldUnmounts := startFakeMountService(t)
			stage, stateDir, _ := stagedThrough(t, oldEndpoint)
			dir := t.TempDir()
			bound := filepath.Join(dir, "bound")
			original := restartNodeServer(t, stateDir, oldEndpoint, stage, &fakeMounter{})
			if _, err := original.NodePublishVolume(ctx, publishRequest(stage, bound)); err != nil {
				t.Fatalf("publish before the switch: %v", err)
			}

			mounter := &fakeMounter{}
			ns := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter, bound)
			ns.mountedFn = func(string, string) (bool, error) { return false, nil }
			fuseMounts := map[string]string{stage: "0:12", bound: "0:12"}
			ns.fuseMountsFn = func() (map[string]string, error) { return fuseMounts, nil }
			for i, name := range tc.podMounts {
				if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, filepath.Join(dir, name))); err != nil {
					t.Fatalf("publish after the switch: %v", err)
				}
				fuseMounts[filepath.Join(dir, name)] = fmt.Sprintf("0:%d", 13+i)
			}
			unpublish := func(name string) {
				t.Helper()
				delete(fuseMounts, filepath.Join(dir, name))
				if _, err := ns.NodeUnpublishVolume(ctx, unpublishRequest(filepath.Join(dir, name))); err != nil {
					t.Fatalf("unpublish %s: %v", name, err)
				}
			}

			unpublish(tc.unpublish)
			wantEndpoint, wantUnmount, wantStaged := oldEndpoint, "", 0
			if tc.wantRestage {
				wantEndpoint, wantUnmount, wantStaged = currentEndpoint, stage, 1
			}
			expectUnmount(t, oldUnmounts, wantUnmount)
			if mounter.mountCalls != wantStaged {
				t.Errorf("staged through the current mount service %d times, want %d", mounter.mountCalls, wantStaged)
			}
			state := readMountState(t, stateDir)
			if state.MountEndpoint != wantEndpoint {
				t.Errorf("the staging mount is recorded for %q, want %q", state.MountEndpoint, wantEndpoint)
			}
			if !tc.wantRestage {
				return
			}
			if len(mounter.podUnmounts) != 0 || len(state.PodMounts) != len(tc.podMounts) {
				t.Errorf("the remaining pod mounts were stopped (%v) or lost from the record (%v)", mounter.podUnmounts, state.PodMounts)
			}
			// The staging mount is the current mount service's now and stays
			// when the next pod leaves.
			unpublish(tc.podMounts[0])
			if mounter.mountCalls != 1 || mounter.unmountCalls != 0 {
				t.Errorf("staged %d times and unstaged %d times, want the staging mount of the current mount service kept",
					mounter.mountCalls, mounter.unmountCalls)
			}
		})
	}
}

// If the volume cannot be staged again after the old mount was stopped, no
// pod is bound to the empty staging path. Recovery stages the volume.
func TestRestageFailureLeavesStagingToRecovery(t *testing.T) {
	ctx := context.Background()
	oldEndpoint, oldUnmounts := startFakeMountService(t)
	stage, stateDir, _ := stagedThrough(t, oldEndpoint)
	mounter := &fakeMounter{mountErr: errors.New("the mount service is busy")}
	ns := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter)
	ns.mountedFn = func(string, string) (bool, error) { return false, nil }
	ns.fuseMountsFn = func() (map[string]string, error) { return map[string]string{stage: "0:12"}, nil }
	binds := recordBinds(t, ns)

	target := filepath.Join(t.TempDir(), "target")
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); status.Code(err) != codes.Internal {
		t.Fatalf("publish while the volume cannot be staged = %v, want Internal", err)
	}
	expectUnmount(t, oldUnmounts, stage)
	mounter.mountErr = nil
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); status.Code(err) != codes.Unavailable {
		t.Fatalf("publish before recovery = %v, want Unavailable", err)
	}
	if len(*binds) != 0 || len(mounter.podMounts) != 0 {
		t.Fatalf("published at %v and %v without a staging mount", *binds, mounter.podMounts)
	}

	ns.isHealthyFn = func(path string) bool { return path != stage }
	ns.recoverVolume(stagedVolumeID)
	binds = recordBinds(t, ns)
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err != nil {
		t.Fatalf("publish after recovery: %v", err)
	}
	if mounter.mountCalls != 2 || !slices.Equal(*binds, []string{target}) || len(mounter.podMounts) != 0 {
		t.Fatalf("staged %d times, bound %v and mounted for pods at %v, want the recovered staging mount bound at %s",
			mounter.mountCalls, *binds, mounter.podMounts, target)
	}
}

// The new staging mount is recorded for the current mount service even when
// the pod's bind of it fails, so that a restart unstages it there.
func TestRestageSavesStateOnBindFailure(t *testing.T) {
	ctx := context.Background()
	oldEndpoint, oldUnmounts := startFakeMountService(t)
	stage, stateDir, _ := stagedThrough(t, oldEndpoint)
	ns := restartNodeServer(t, stateDir, currentEndpoint, stage, &fakeMounter{})
	ns.mountedFn = func(string, string) (bool, error) { return false, nil }
	ns.fuseMountsFn = func() (map[string]string, error) { return map[string]string{stage: "0:12"}, nil }
	tracked, _ := ns.volumes.Load(stagedVolumeID)
	tracked.(*Volume).bindMountFn = func(_, _ string, _ bool) error { return errors.New("bind failed") }

	target := filepath.Join(t.TempDir(), "target")
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err == nil {
		t.Fatal("publish succeeded although the bind failed")
	}
	expectUnmount(t, oldUnmounts, stage)
	if state := readMountState(t, stateDir); state.MountEndpoint != currentEndpoint {
		t.Errorf("recorded the staging mount for %q, want %q", state.MountEndpoint, currentEndpoint)
	}
}

// A pod's own mount does not depend on the staging mount, so a repeated
// publish of it succeeds while the volume waits for recovery to stage it.
func TestRepublishWhileStagingLost(t *testing.T) {
	ctx := context.Background()
	oldEndpoint, _ := startFakeMountService(t)
	stage, stateDir, _ := stagedThrough(t, oldEndpoint)
	mounter := &fakeMounter{}
	ns := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter)
	ns.mountedFn = func(string, string) (bool, error) { return false, nil }
	ns.fuseMountsFn = func() (map[string]string, error) { return nil, errors.New("no mount table") }

	target := filepath.Join(t.TempDir(), "target")
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	tracked, _ := ns.volumes.Load(stagedVolumeID)
	tracked.(*Volume).stagingLost = true
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err != nil {
		t.Fatalf("repeated publish of the pod's mount while staging is lost: %v", err)
	}
	if !slices.Equal(mounter.podMounts, []string{target}) {
		t.Errorf("mounted for the pod at %v, want one mount at %s", mounter.podMounts, target)
	}
	// Restored after a restart, the lost staging mount can be recorded for
	// the current service while the pod's mount is still tracked.
	tracked.(*Volume).mountEndpoint = currentEndpoint
	binds := recordBinds(t, ns)
	if err := mountutil.Unmount(target); err != nil {
		t.Fatal(err)
	}
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err != nil {
		t.Fatalf("publish after the pod's mount went away: %v", err)
	}
	if !slices.Equal(mounter.podMounts, []string{target, target}) || len(*binds) != 0 {
		t.Errorf("mounted for the pod at %v and bound %v, want a second mount at %s and no bind", mounter.podMounts, *binds, target)
	}
	other := filepath.Join(t.TempDir(), "other")
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, other)); status.Code(err) != codes.Unavailable {
		t.Errorf("publish of a new target while staging is lost = %v, want Unavailable", err)
	}
}

// A pod's mount that got no quota and could not be stopped either keeps
// failing a repeated publish until the quota is set, also while the
// capacity cannot be read.
func TestPodMountQuotaRetryNeedsCapacity(t *testing.T) {
	ctx := context.Background()
	oldEndpoint, _ := startFakeMountService(t)
	stage, stateDir, _ := stagedThrough(t, oldEndpoint)
	mounter := &fakeMounter{podUnmountErr: errors.New("busy")}
	ns := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter)
	ns.mountedFn = func(string, string) (bool, error) { return false, nil }
	ns.fuseMountsFn = func() (map[string]string, error) { return nil, errors.New("no mount table") }
	ns.capacityFn = func(string) (int64, error) { return 1 << 30, nil }

	target := filepath.Join(t.TempDir(), "target")
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err == nil {
		t.Fatal("publish succeeded although the quota could not be set")
	}
	ns.capacityFn = func(string) (int64, error) { return 0, errors.New("orchestrator API unavailable") }
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err == nil {
		t.Fatal("repeated publish succeeded without setting the quota")
	}
	tracked, _ := ns.volumes.Load(stagedVolumeID)
	if pm, ok := tracked.(*Volume).podMounts.Load(target); !ok || !pm.(*podMount).quotaFailed {
		t.Error("the pod's mount is no longer tracked as missing its quota")
	}
	if !slices.Equal(mounter.podMounts, []string{target}) {
		t.Errorf("mounted for the pod at %v, want one mount at %s", mounter.podMounts, target)
	}
}

// A pod's mount that is mounted again but gets no quota stays tracked once
// it is stopped, so that a repair while staging is unhealthy is retried. A
// first mount for a pod that gets no quota is not tracked.
func TestPodMountQuotaFailureKeepsTrackedPath(t *testing.T) {
	oldEndpoint, _ := startFakeMountService(t)
	stage, stateDir, _ := stagedThrough(t, oldEndpoint)
	mounter := &fakeMounter{}
	ns := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter)
	ns.capacityFn = func(string) (int64, error) { return 1 << 30, nil }
	tracked, _ := ns.volumes.Load(stagedVolumeID)
	vol := tracked.(*Volume)

	repaired := filepath.Join(t.TempDir(), "repaired")
	vol.podMounts.Store(repaired, &podMount{unmounter: &fakeUnmounter{parent: mounter, podTarget: repaired}})
	if err := ns.mountForPod(vol, repaired, false); err == nil {
		t.Fatal("mount for the pod succeeded although the quota could not be set")
	}
	if pm, ok := vol.podMounts.Load(repaired); !ok || pm.(*podMount).quotaFailed {
		t.Errorf("the stopped mount at %s is tracked=%v, want tracked for the next repair", repaired, ok)
	}

	fresh := filepath.Join(t.TempDir(), "fresh")
	if err := ns.mountForPod(vol, fresh, false); err == nil {
		t.Fatal("mount for the pod succeeded although the quota could not be set")
	}
	if _, ok := vol.podMounts.Load(fresh); ok {
		t.Errorf("the stopped first mount at %s is still tracked", fresh)
	}
	if !slices.Equal(mounter.podUnmounts, []string{repaired, fresh}) {
		t.Errorf("stopped the mounts at %v, want %s and %s", mounter.podUnmounts, repaired, fresh)
	}
}

// The health monitor repairs a dead pod mount while staging hangs again on
// the next sweep after the repaired mount got no quota and was stopped.
func TestMonitorRetriesPodMountRepairWithoutQuota(t *testing.T) {
	ctx := context.Background()
	stage, stateDir, _ := stagedThrough(t, "unix:///tmp/old-mount-service.sock")
	mounter := &fakeMounter{}
	ns := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter)
	ns.mountedFn = func(string, string) (bool, error) { return false, nil }
	target := filepath.Join(t.TempDir(), "target")
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err != nil {
		t.Fatalf("publish: %v", err)
	}

	origMountPoint, origStatfs := isLikelyNotMountPointFn, statfsFn
	isLikelyNotMountPointFn = func(string) (bool, error) { return false, nil }
	statfsFn = func(string) error { return syscall.ENOTCONN }
	t.Cleanup(func() { isLikelyNotMountPointFn, statfsFn = origMountPoint, origStatfs })
	ns.isHealthyFn = func(path string) bool { return path != target && path != stage }
	ns.capacityFn = func(string) (int64, error) { return 1 << 30, nil }
	ns.retryPublishPaths(stagedVolumeID)
	if len(mounter.podMounts) != 2 {
		t.Fatalf("mounted for the pod at %v, want the publish and one repair", mounter.podMounts)
	}

	ns.capacityFn = nil
	ns.retryPublishPaths(stagedVolumeID)
	if len(mounter.podMounts) != 3 {
		t.Fatalf("mounted for the pod at %v, want the repair tried again", mounter.podMounts)
	}
	tracked, _ := ns.volumes.Load(stagedVolumeID)
	if pm, ok := tracked.(*Volume).podMounts.Load(target); !ok || pm.(*podMount).quotaFailed {
		t.Errorf("the repaired pod mount at %s is tracked=%v, want tracked with its quota", target, ok)
	}
}

// A repeated publish that asks for another readonly flag than the target
// was published with is refused, for a pod's mount and for a bind alike.
func TestRepublishWithOtherReadonlyFlag(t *testing.T) {
	ctx := context.Background()
	oldEndpoint, _ := startFakeMountService(t)
	stage, stateDir, _ := stagedThrough(t, oldEndpoint)
	mounter := &fakeMounter{}
	ns := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter)
	ns.mountedFn = func(string, string) (bool, error) { return false, nil }
	ns.fuseMountsFn = func() (map[string]string, error) { return nil, errors.New("no mount table") }

	podTarget := filepath.Join(t.TempDir(), "pod")
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, podTarget)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	tracked, _ := ns.volumes.Load(stagedVolumeID)
	vol := tracked.(*Volume)
	bindTarget := filepath.Join(t.TempDir(), "bind")
	vol.AddPublishPath(bindTarget, true)

	for target, readOnly := range map[string]bool{podTarget: false, bindTarget: true} {
		req := publishRequest(stage, target)
		req.Readonly = !readOnly
		if _, err := ns.NodePublishVolume(ctx, req); status.Code(err) != codes.AlreadyExists {
			t.Errorf("publish of %s with readonly=%v = %v, want AlreadyExists", target, !readOnly, err)
		}
		if recorded, _ := vol.publishPaths.Load(target); recorded != readOnly {
			t.Errorf("%s is recorded with readonly=%v, want %v", target, recorded, readOnly)
		}
	}
	if !slices.Equal(mounter.podMounts, []string{podTarget}) {
		t.Errorf("mounted for the pod at %v, want one mount at %s", mounter.podMounts, podTarget)
	}
}

// A pod's mount that got no quota and could not be stopped is recorded, so
// that a node plugin restarted before the publish is repeated sets the
// quota again instead of taking the mount for a bind, also when the staging
// mount is gone.
func TestMountStateRestoresPodMountWithoutQuota(t *testing.T) {
	for _, stagingMounted := range []bool{true, false} {
		t.Run(fmt.Sprintf("staging mounted=%v", stagingMounted), func(t *testing.T) {
			ctx := context.Background()
			oldEndpoint, _ := startFakeMountService(t)
			stage, stateDir, _ := stagedThrough(t, oldEndpoint)
			mounter := &fakeMounter{podUnmountErr: errors.New("busy")}
			ns := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter)
			ns.mountedFn = func(string, string) (bool, error) { return false, nil }
			ns.fuseMountsFn = func() (map[string]string, error) { return nil, errors.New("no mount table") }
			ns.capacityFn = func(string) (int64, error) { return 1 << 30, nil }

			target := filepath.Join(t.TempDir(), "target")
			if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err == nil {
				t.Fatal("publish succeeded although the quota could not be set")
			}
			if state := readMountState(t, stateDir); !slices.Equal(state.QuotaFailed, []string{target}) {
				t.Fatalf("recorded pod mounts without quota %v, want %s", state.QuotaFailed, target)
			}

			restarted := newTestNodeServer(t, &fakeMounter{})
			restarted.Driver.MountStateDir = stateDir
			restarted.Driver.mountEndpoint = currentEndpoint
			restarted.Driver.volumeSocketDir = t.TempDir()
			restarted.capacityFn = ns.capacityFn
			if err := restarted.restoreMountState(func() (map[string]string, error) {
				mounts := map[string]string{target: "0:13"}
				if stagingMounted {
					mounts[stage] = "0:12"
				}
				return mounts, nil
			}); err != nil {
				t.Fatalf("restore after restart: %v", err)
			}
			binds := recordBinds(t, restarted)
			tracked, _ := restarted.volumes.Load(stagedVolumeID)
			if pm, ok := tracked.(*Volume).podMounts.Load(target); !ok || !pm.(*podMount).quotaFailed {
				t.Fatalf("the restored pod mount at %s is tracked=%v, want tracked as missing its quota", target, ok)
			}
			if _, err := restarted.NodePublishVolume(ctx, publishRequest(stage, target)); err == nil {
				t.Error("repeated publish after a restart succeeded without setting the quota")
			}
			if len(*binds) != 0 {
				t.Errorf("bound %v over the pod's mount", *binds)
			}
		})
	}
}

// A staging mount that the mount state names no mount service for, and that
// the current service does not hold, is taken to be the previous mount
// service's if the operator has named one. It is then recorded as such,
// stopped through that service and replaced once no pod uses it. A recorded
// mount service is kept, and without a previous one the mount stays.
func TestPreviousMountEndpointOwnsUnrecordedStaging(t *testing.T) {
	for name, tc := range map[string]struct {
		recorded     bool // the mount state names the service that staged
		previous     string
		heldCurrent  bool
		askErr       error
		wantPodMount bool
		wantOwner    string // the service the first publish leaves recorded
		wantRestage  bool
	}{
		"previous service named":        {previous: "previous", wantPodMount: true, wantOwner: "previous", wantRestage: true},
		"no previous service named":     {wantPodMount: true},
		"previous service is current":   {previous: "current", wantPodMount: true},
		"current service holds it":      {previous: "previous", heldCurrent: true, wantOwner: "current"},
		"current service cannot answer": {previous: "previous", askErr: errors.New("404 page not found")},
		"another service is recorded":   {recorded: true, previous: "previous", wantPodMount: true, wantOwner: "staged", wantRestage: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			stagedEndpoint, stagedUnmounts := startFakeMountService(t)
			previousEndpoint, previousUnmounts := startFakeMountService(t)
			endpoints := map[string]string{"": "", "current": currentEndpoint, "previous": previousEndpoint, "staged": stagedEndpoint}
			recordedEndpoint := ""
			if tc.recorded {
				recordedEndpoint = stagedEndpoint
			}
			stage, stateDir, _ := stagedThrough(t, recordedEndpoint)
			dir := t.TempDir()
			bound, own := filepath.Join(dir, "bound"), filepath.Join(dir, "own")
			// A pod from before the switch. The old service cannot be asked
			// about its mounts, so the record stays as it is.
			original := restartNodeServer(t, stateDir, stagedEndpoint, stage, &fakeMounter{})
			if _, err := original.NodePublishVolume(ctx, publishRequest(stage, bound)); err != nil {
				t.Fatalf("publish before the switch: %v", err)
			}

			mounter := &fakeMounter{}
			ns := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter, bound)
			ns.Driver.PreviousMountEndpoint = endpoints[tc.previous]
			ns.mountedFn = func(string, string) (bool, error) { return tc.heldCurrent, tc.askErr }
			fuseMounts := map[string]string{stage: "0:12", bound: "0:12"}
			ns.fuseMountsFn = func() (map[string]string, error) { return fuseMounts, nil }

			if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, own)); err != nil {
				t.Fatalf("publish after the switch: %v", err)
			}
			if podMount := len(mounter.podMounts) == 1; podMount != tc.wantPodMount {
				t.Fatalf("mounted for the pod at %v, want a pod mount: %v", mounter.podMounts, tc.wantPodMount)
			}
			if got := readMountState(t, stateDir).MountEndpoint; got != endpoints[tc.wantOwner] {
				t.Errorf("the staging mount is recorded for %q, want %q", got, endpoints[tc.wantOwner])
			}
			if !tc.wantPodMount {
				return
			}

			// The last pod of the old staging mount leaves.
			delete(fuseMounts, bound)
			fuseMounts[own] = "0:13"
			if _, err := ns.NodeUnpublishVolume(ctx, unpublishRequest(bound)); err != nil {
				t.Fatalf("unpublish: %v", err)
			}
			wantStaged, wantPrevious, wantStagedService := 0, "", ""
			if tc.wantRestage {
				wantStaged = 1
				if tc.recorded {
					wantStagedService = stage
				} else {
					wantPrevious = stage
				}
			}
			if mounter.mountCalls != wantStaged {
				t.Errorf("staged through the current mount service %d times, want %d", mounter.mountCalls, wantStaged)
			}
			expectUnmount(t, previousUnmounts, wantPrevious)
			expectUnmount(t, stagedUnmounts, wantStagedService)
		})
	}
}

// NodeUnstage of a staging mount without a recorded mount service finds out
// which service has to stop the mount: the current one if it holds the
// mount, else the previous one if the operator has named it.
func TestUnstageFindsMountServiceOfUnrecordedStaging(t *testing.T) {
	for name, tc := range map[string]struct {
		previous    bool
		heldCurrent bool
		askErr      error
		wantService string
	}{
		"previous service named":        {previous: true, wantService: "previous"},
		"no previous service named":     {wantService: "current"},
		"current service holds it":      {previous: true, heldCurrent: true, wantService: "current"},
		"current service cannot answer": {previous: true, askErr: errors.New("404 page not found"), wantService: "current"},
	} {
		t.Run(name, func(t *testing.T) {
			current, currentUnmounts := startFakeMountService(t)
			previous, previousUnmounts := startFakeMountService(t)
			stage, stateDir, _ := stagedThrough(t, "")
			ns := restartNodeServer(t, stateDir, current, stage, &fakeMounter{})
			if tc.previous {
				ns.Driver.PreviousMountEndpoint = previous
			}
			ns.mountedFn = func(string, string) (bool, error) { return tc.heldCurrent, tc.askErr }

			if _, err := ns.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
				VolumeId: stagedVolumeID, StagingTargetPath: stage,
			}); err != nil {
				t.Fatalf("unstage: %v", err)
			}
			wantCurrent, wantPrevious := stage, ""
			if tc.wantService == "previous" {
				wantCurrent, wantPrevious = "", stage
			}
			expectUnmount(t, currentUnmounts, wantCurrent)
			expectUnmount(t, previousUnmounts, wantPrevious)
		})
	}
}
