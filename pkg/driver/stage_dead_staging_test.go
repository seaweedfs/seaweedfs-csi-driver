//go:build linux
// +build linux

package driver

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// stageRecordedVolume stages vol-1 at a fresh staging path and records it, as
// a successful NodeStageVolume does.
func stageRecordedVolume(t *testing.T, ns *NodeServer, volCtx map[string]string) (*Volume, string) {
	t.Helper()
	stagingPath := filepath.Join(t.TempDir(), "staging")
	vol, err := ns.stageNewVolume("vol-1", stagingPath, volCtx, false)
	if err != nil {
		t.Fatalf("stageNewVolume: %v", err)
	}
	vol.volContext = volCtx
	ns.volumes.Store("vol-1", vol)
	return vol, stagingPath
}

func stageRequest(stagingPath string, volCtx map[string]string) *csi.NodeStageVolumeRequest {
	return &csi.NodeStageVolumeRequest{
		VolumeId:          "vol-1",
		StagingTargetPath: stagingPath,
		VolumeCapability:  &csi.VolumeCapability{},
		VolumeContext:     volCtx,
	}
}

// An unstage whose weed mount does not stop in time keeps the volume's record,
// while the weed mount has already unmounted the staging path. A stage that
// comes before the weed mount is gone must not answer "staged": kubelet would
// bind the bare staging directory into the next pod. Once the weed mount has
// exited, the stage replaces the staging mount.
func TestNodeStageReplacesTheStagingOfAnUnstageThatTimedOut(t *testing.T) {
	ctx := context.Background()
	state := newFakeMountState()
	ns := newNodeServerWithFakes(t, state)
	volCtx := map[string]string{"collection": "c"}
	vol, stagingPath := stageRecordedVolume(t, ns, volCtx)

	// The last pod left. The weed mount unmounted the staging path at once,
	// but it was still exiting when the mount service gave up on it.
	state.mu.Lock()
	state.unstageErr = errors.New("timed out waiting for weed mount to stop")
	state.mu.Unlock()
	state.healthy.Store(false)
	if _, err := ns.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{VolumeId: "vol-1", StagingTargetPath: stagingPath}); err == nil {
		t.Fatal("unstage succeeded although the weed mount did not stop")
	}
	if got, ok := ns.volumes.Load("vol-1"); !ok || got.(*Volume) != vol {
		t.Fatal("a failed unstage dropped the volume's record")
	}

	// The next pod arrives while the weed mount is still exiting.
	_, err := ns.NodeStageVolume(ctx, stageRequest(stagingPath, volCtx))
	if status.Code(err) != codes.Internal {
		t.Fatalf("stage over a staging mount that is gone and not yet replaceable: got %v, want an Internal error", err)
	}
	state.mu.Lock()
	stages := state.stageCalls
	state.mu.Unlock()
	if stages != 1 {
		t.Fatalf("staged %d times while the old weed mount was still stopping, want 1", stages)
	}
	if got, _ := ns.volumes.Load("vol-1"); got.(*Volume) != vol {
		t.Fatal("a failed stage replaced the volume's record")
	}

	// The weed mount has exited; kubelet retries the stage.
	state.mu.Lock()
	state.unstageErr = nil
	state.mu.Unlock()
	if _, err := ns.NodeStageVolume(ctx, stageRequest(stagingPath, volCtx)); err != nil {
		t.Fatalf("stage after the old weed mount exited: %v", err)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.stageCalls != 2 {
		t.Errorf("staged %d times, want a fresh staging mount (2)", state.stageCalls)
	}
	if state.cleanupCalls != 1 {
		t.Errorf("cleaned the staging path %d times, want 1", state.cleanupCalls)
	}
	got, ok := ns.volumes.Load("vol-1")
	if !ok || got.(*Volume) == vol {
		t.Fatal("the volume's record was not replaced by the fresh staging")
	}
	if got.(*Volume).StagedPath != stagingPath {
		t.Errorf("the fresh staging is at %q, want %q", got.(*Volume).StagedPath, stagingPath)
	}
}

// A healthy staging mount is answered as staged without being touched.
func TestNodeStageKeepsAHealthyRecordedStaging(t *testing.T) {
	ctx := context.Background()
	state := newFakeMountState()
	ns := newNodeServerWithFakes(t, state)
	volCtx := map[string]string{"collection": "c"}
	vol, stagingPath := stageRecordedVolume(t, ns, volCtx)

	if _, err := ns.NodeStageVolume(ctx, stageRequest(stagingPath, volCtx)); err != nil {
		t.Fatalf("stage of a staged volume: %v", err)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.stageCalls != 1 || state.unstageCalls != 0 || state.cleanupCalls != 0 {
		t.Errorf("a healthy staging was touched: %d stages, %d unmounts, %d cleanups", state.stageCalls, state.unstageCalls, state.cleanupCalls)
	}
	if got, _ := ns.volumes.Load("vol-1"); got.(*Volume) != vol {
		t.Error("the record of a healthy staging was replaced")
	}
}

// A record rebuilt from an existing mount after a restart has no volume
// context; the stage request supplies it, so its dead staging can be replaced.
func TestNodeStageReplacesTheDeadStagingOfARebuiltRecord(t *testing.T) {
	ctx := context.Background()
	state := newFakeMountState()
	ns := newNodeServerWithFakes(t, state)
	volCtx := map[string]string{"collection": "c"}
	vol, stagingPath := stageRecordedVolume(t, ns, volCtx)
	vol.volContext = nil

	state.healthy.Store(false)
	if _, err := ns.NodeStageVolume(ctx, stageRequest(stagingPath, volCtx)); err != nil {
		t.Fatalf("stage over a dead staging mount: %v", err)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.stageCalls != 2 || state.unstageCalls != 1 {
		t.Errorf("got %d stages and %d unmounts, want the dead mount stopped and staged again (2, 1)", state.stageCalls, state.unstageCalls)
	}
	got, _ := ns.volumes.Load("vol-1")
	if got.(*Volume) == vol || got.(*Volume).volContext["collection"] != "c" {
		t.Errorf("the fresh staging was not recorded with the request's volume context: %v", got.(*Volume).volContext)
	}
}

// NodeStageVolume and the health monitor both replace a dead staging mount,
// each under the volume's mutex, so they take turns; run under -race.
func TestNodeStageAndHealthMonitorReplaceADeadStagingInTurn(t *testing.T) {
	ctx := context.Background()
	state := newFakeMountState()
	ns := newNodeServerWithFakes(t, state)
	volCtx := map[string]string{"collection": "c"}
	_, stagingPath := stageRecordedVolume(t, ns, volCtx)

	state.healthy.Store(false)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := ns.NodeStageVolume(ctx, stageRequest(stagingPath, volCtx)); err != nil {
				t.Errorf("stage over a dead staging mount: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			ns.checkAndRecoverVolumes()
		}()
	}
	wg.Wait()
	ns.recoveryWg.Wait()

	got, ok := ns.volumes.Load("vol-1")
	if !ok || got.(*Volume).StagedPath != stagingPath || got.(*Volume).volContext["collection"] != "c" {
		t.Fatalf("after the replacements the volume's record is %v (present %v)", got, ok)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.stageCalls != state.unstageCalls+1 {
		t.Errorf("%d stages for %d stopped mounts: a replacement started a mount without stopping the one before", state.stageCalls, state.unstageCalls)
	}
}
