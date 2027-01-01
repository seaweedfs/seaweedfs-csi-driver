//go:build linux

package driver

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
)

// Kubelet repeats a stage that it gave up on while the first one still runs, and
// unstages the volume when the pod is deleted meanwhile. The unstage has to wait
// for the repeated stage also after the first one failed: beside it, it would
// find nothing to stop, and the stage would leave a mount that nobody unstages.
func TestUnstageWaitsForAStageThatWaitedForAFailedOne(t *testing.T) {
	ctx := context.Background()
	ns := newTestNodeServer(t, nil)
	mounting, result := make(chan struct{}), make(chan error)
	ns.mounterFactory = func(string, bool, *SeaweedFsDriver, map[string]string) (Mounter, error) {
		return mountFunc(func(string) (Unmounter, error) {
			mounting <- struct{}{}
			return &fakeUnmounter{parent: &fakeMounter{}}, <-result
		}), nil
	}
	ns.vacLoader = func(context.Context, string) (map[string]string, error) { return nil, nil }
	stagingPath := filepath.Join(resolvedTempDir(t), "globalmount")
	stages := make(chan error, 2)
	stage := func() {
		_, err := ns.NodeStageVolume(ctx, stageRequest(stagingPath, map[string]string{}))
		stages <- err
	}

	go stage()
	<-mounting
	lock := ns.getVolumeMutex("vol-1") // what a call that waits now holds on to
	go stage()
	result <- errors.New("the filer does not answer")
	if err := <-stages; err == nil {
		t.Fatal("the first stage succeeded without a mount")
	}
	if ns.getVolumeMutex("vol-1") != lock {
		t.Error("the failed stage replaced the lock of the volume")
	}
	<-mounting

	unstaged := make(chan error, 1)
	go func() {
		_, err := ns.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{VolumeId: "vol-1", StagingTargetPath: stagingPath})
		unstaged <- err
	}()
	select {
	case <-unstaged:
		t.Error("the unstage ran while the volume was being staged")
	case <-time.After(200 * time.Millisecond):
	}
	result <- nil
	if err := <-stages; err != nil {
		t.Fatalf("the second stage: %v", err)
	}
	if t.Failed() {
		return
	}
	if err := <-unstaged; err != nil {
		t.Fatalf("unstage: %v", err)
	}
	if _, ok := ns.volumes.Load("vol-1"); ok {
		t.Error("the volume is still recorded as staged")
	}
	if ns.getVolumeMutex("vol-1") != lock {
		t.Error("the unstage replaced the lock of the volume")
	}
}
