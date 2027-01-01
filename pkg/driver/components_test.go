//go:build linux

package driver

import (
	"context"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// A driver that runs one component answers a call for the other one with
// Unimplemented. Such a call used to end the process.
func TestOneComponentRefusesCallsForTheOther(t *testing.T) {
	for name, tc := range map[string]struct {
		driver *SeaweedFsDriver
		call   func(context.Context, *grpc.ClientConn) error
	}{
		"node": {&SeaweedFsDriver{RunNode: true}, func(ctx context.Context, conn *grpc.ClientConn) error {
			_, err := csi.NewControllerClient(conn).ControllerGetCapabilities(ctx, &csi.ControllerGetCapabilitiesRequest{})
			return err
		}},
		"controller": {&SeaweedFsDriver{RunController: true}, func(ctx context.Context, conn *grpc.ClientConn) error {
			_, err := csi.NewNodeClient(conn).NodeGetInfo(ctx, &csi.NodeGetInfoRequest{})
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			tc.driver.endpoint = "unix://" + filepath.Join(t.TempDir(), "csi.sock")
			stopped := make(chan struct{})
			go func() {
				tc.driver.Run()
				close(stopped)
			}()

			conn, err := grpc.NewClient("passthrough:///"+tc.driver.endpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if _, err := csi.NewIdentityClient(conn).Probe(ctx, &csi.ProbeRequest{}, grpc.WaitForReady(true)); err != nil {
				t.Fatalf("probe: %v", err)
			}
			if err := tc.call(ctx, conn); status.Code(err) != codes.Unimplemented {
				t.Errorf("got %v, want Unimplemented", err)
			}

			// Run ends on SIGHUP as well; on SIGTERM weed's own handler exits.
			if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
				t.Fatal(err)
			}
			<-stopped
		})
	}
}
