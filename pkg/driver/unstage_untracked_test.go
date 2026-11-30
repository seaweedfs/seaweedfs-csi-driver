//go:build linux

package driver

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/seaweedfs/seaweedfs-csi-driver/pkg/mountmanager"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/mount-utils"
)

// untrackedUnmount is an unmount request that a mount service received,
// and whether the staging mount was still attached when it came.
type untrackedUnmount struct {
	req      mountmanager.UnmountRequest
	attached bool
}

// untrackedMountService serves a mount service that records the unmount
// requests it receives. One that holds the staging mount detaches it, as a
// mount service does once the weed mount process has exited, before it
// answers; one that fails answers with an error.
func untrackedMountService(t *testing.T, mounts *mount.FakeMounter, stage string, holds, fails bool) (string, <-chan untrackedUnmount) {
	t.Helper()
	requests := make(chan untrackedUnmount, 4)
	return serveMountService(t, func(w http.ResponseWriter, r *http.Request) {
		var req mountmanager.UnmountRequest
		if r.Method != http.MethodPost || r.URL.Path != "/unmount" || json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "expected an unmount request", http.StatusBadRequest)
			return
		}
		points, err := mounts.List()
		if err != nil {
			t.Error(err)
		}
		attached := slices.ContainsFunc(points, func(point mount.MountPoint) bool { return point.Path == stage })
		requests <- untrackedUnmount{req: req, attached: attached}
		if fails {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(mountmanager.ErrorResponse{Error: "timed out waiting for weed mount to stop"})
			return
		}
		if holds {
			if err := mounts.Unmount(stage); err != nil {
				t.Error(err)
			}
		}
		fmt.Fprint(w, "{}")
	}), requests
}

// NodeUnstage of a volume that the node plugin does not track, as after a
// restart without a record, asks every mount service that may run its weed
// mount to stop it: the current one and the previous one if it is named.
// Only then is the staging path cleaned up. A mount service unmounts the
// target of its weed mount process after the process has exited, and done
// later than unstage, that would detach the mount of the next stage. A
// mount service that does not listen runs no weed mount process; one that
// cannot stop the mount fails the unstage, and nothing is cleaned up.
func TestUnstageStopsUntrackedMountBeforeCleanup(t *testing.T) {
	refused := filepath.Join(t.TempDir(), "refused.sock")
	listener, err := net.Listen("unix", refused)
	if err != nil {
		t.Fatal(err)
	}
	listener.(*net.UnixListener).SetUnlinkOnClose(false)
	listener.Close()

	for name, tc := range map[string]struct {
		current, previous string // answers, fails, removed (no socket), refuses (nothing listens) or "" (not named)
		holder            string // the mount service that runs the weed mount, if any
		wantErr           bool
	}{
		"previous service runs it":        {current: "answers", previous: "answers", holder: "previous"},
		"current service runs it":         {current: "answers", previous: "answers", holder: "current"},
		"no previous service named":       {current: "answers", holder: "current"},
		"no service runs it":              {current: "answers", previous: "answers"},
		"previous service gone":           {current: "answers", previous: "removed"},
		"current service gone":            {current: "refuses", previous: "answers", holder: "previous"},
		"previous service cannot stop it": {current: "answers", previous: "fails", wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			stage := filepath.Join(t.TempDir(), "globalmount")
			if err := os.MkdirAll(stage, 0750); err != nil {
				t.Fatal(err)
			}
			mounts := mount.NewFakeMounter([]mount.MountPoint{{Path: stage}})
			originalMountutil := mountutil
			mountutil = mounts
			t.Cleanup(func() { mountutil = originalMountutil })

			endpoints := map[string]string{}
			requests := map[string]<-chan untrackedUnmount{}
			for role, kind := range map[string]string{"current": tc.current, "previous": tc.previous} {
				switch kind {
				case "answers", "fails":
					endpoints[role], requests[role] = untrackedMountService(t, mounts, stage, tc.holder == role, kind == "fails")
				case "removed":
					endpoints[role] = "unix://" + filepath.Join(t.TempDir(), "mount.sock")
				case "refuses":
					endpoints[role] = "unix://" + refused
				}
			}
			ns := newTestNodeServer(t, &fakeMounter{})
			ns.Driver.mountEndpoint = endpoints["current"]
			ns.Driver.PreviousMountEndpoint = endpoints["previous"]
			ns.Driver.CacheDir, ns.Driver.volumeSocketDir = t.TempDir(), t.TempDir()

			_, err := ns.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
				VolumeId: stagedVolumeID, StagingTargetPath: stage,
			})
			remaining, listErr := mounts.List()
			if listErr != nil {
				t.Fatal(listErr)
			}
			if tc.wantErr {
				if status.Code(err) != codes.Internal || len(remaining) != 1 {
					t.Fatalf("unstage = %v and left mounts %v, want Internal and the staging mount attached", err, remaining)
				}
			} else if err != nil || len(remaining) != 0 {
				t.Fatalf("unstage = %v and left mounts %v, want the staging path cleaned up", err, remaining)
			}

			for role, got := range requests {
				select {
				case request := <-got:
					if request.req.VolumeID != stagedVolumeID || request.req.TargetPath != stage {
						t.Errorf("the %s mount service was asked to unmount %+v, want %s at %s", role, request.req, stagedVolumeID, stage)
					}
					if role == tc.holder && !request.attached {
						t.Errorf("the staging path was cleaned up before the %s mount service, which runs the mount, stopped it", role)
					}
				default:
					t.Errorf("the %s mount service was not asked to stop the mount", role)
				}
				select {
				case request := <-got:
					t.Errorf("the %s mount service was asked again: %+v", role, request.req)
				default:
				}
			}
			// The mount service that runs the mount detaches it, and the
			// cleanup finds it detached; otherwise the cleanup detaches it.
			// After a failure nothing does.
			unmounts, wantUnmounts := 0, 1
			if tc.wantErr {
				wantUnmounts = 0
			}
			for _, action := range mounts.GetLog() {
				if action.Action == mount.FakeActionUnmount && action.Target == stage {
					unmounts++
				}
			}
			if unmounts != wantUnmounts {
				t.Errorf("detached the staging mount %d times, want %d", unmounts, wantUnmounts)
			}
		})
	}
}

// The clients that an untracked unstage makes for the mount services are
// dropped after their request, and leave no connection open.
func TestUnstageUntrackedClosesItsConnections(t *testing.T) {
	stage := filepath.Join(t.TempDir(), "globalmount")
	if err := os.MkdirAll(stage, 0750); err != nil {
		t.Fatal(err)
	}
	originalMountutil := mountutil
	mountutil = mount.NewFakeMounter([]mount.MountPoint{{Path: stage}})
	t.Cleanup(func() { mountutil = originalMountutil })

	var open atomic.Int32
	serve := func() string {
		socket := filepath.Join(t.TempDir(), "mount.sock")
		listener, err := net.Listen("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		server := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "{}") }),
			ConnState: func(_ net.Conn, state http.ConnState) {
				switch state {
				case http.StateNew:
					open.Add(1)
				case http.StateClosed, http.StateHijacked:
					open.Add(-1)
				}
			},
		}
		t.Cleanup(func() { server.Close() })
		go server.Serve(listener)
		return "unix://" + socket
	}
	ns := newTestNodeServer(t, &fakeMounter{})
	ns.Driver.mountEndpoint, ns.Driver.PreviousMountEndpoint = serve(), serve()
	ns.Driver.CacheDir, ns.Driver.volumeSocketDir = t.TempDir(), t.TempDir()

	if _, err := ns.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
		VolumeId: stagedVolumeID, StagingTargetPath: stage,
	}); err != nil {
		t.Fatalf("unstage: %v", err)
	}
	for deadline := time.Now().Add(2 * time.Second); open.Load() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d connection(s) to the mount services are still open after unstage", open.Load())
		}
	}
}
