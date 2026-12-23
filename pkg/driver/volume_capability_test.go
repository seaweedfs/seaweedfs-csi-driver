//go:build linux

package driver

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/seaweedfs/seaweedfs/weed/pb"
	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func capability(block bool, mode csi.VolumeCapability_AccessMode_Mode) *csi.VolumeCapability {
	c := &csi.VolumeCapability{AccessMode: &csi.VolumeCapability_AccessMode{Mode: mode}}
	if block {
		c.AccessType = &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}}
	} else {
		c.AccessType = &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}
	}
	return c
}

// A PVC with volumeMode: Block must fail with a reason, not leave its pod
// waiting for a device.
func TestRawBlockVolumeIsRefused(t *testing.T) {
	ctx := context.Background()
	block := capability(true, csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER)
	cs, _ := modifyTestDriver()
	ns := newTestNodeServer(t, &fakeMounter{})
	dir := t.TempDir()

	for name, call := range map[string]func() error{
		"CreateVolume": func() error {
			req := createVolumeReq("pvc-abc", nil, nil)
			req.VolumeCapabilities = append(req.VolumeCapabilities, block)
			_, err := cs.CreateVolume(ctx, req)
			return err
		},
		"NodeStageVolume": func() error {
			_, err := ns.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
				VolumeId: "/buckets/pvc-abc", StagingTargetPath: dir + "/staging", VolumeCapability: block,
			})
			return err
		},
		"NodePublishVolume": func() error {
			_, err := ns.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{
				VolumeId: "/buckets/pvc-abc", StagingTargetPath: dir + "/staging", TargetPath: dir + "/target", VolumeCapability: block,
			})
			return err
		},
	} {
		if err := call(); status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "volumeMode: Filesystem") {
			t.Errorf("%s of a raw block volume: %v, want InvalidArgument and what to use instead", name, err)
		}
	}
}

// existingVolumeFiler has every volume that is asked for.
type existingVolumeFiler struct {
	filer_pb.UnimplementedSeaweedFilerServer
}

func (existingVolumeFiler) LookupDirectoryEntry(_ context.Context, req *filer_pb.LookupDirectoryEntryRequest) (*filer_pb.LookupDirectoryEntryResponse, error) {
	return &filer_pb.LookupDirectoryEntryResponse{Entry: &filer_pb.Entry{Name: req.Name, IsDirectory: true}}, nil
}

func TestValidateVolumeCapabilities(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	filer_pb.RegisterSeaweedFilerServer(server, existingVolumeFiler{})
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	filer := pb.NewServerAddress("127.0.0.1", 1, listener.Addr().(*net.TCPAddr).Port)
	cs := &ControllerServer{Driver: NewSeaweedFsDriver("test", string(filer), "node-1", "", "unix:///tmp/mount.sock", true)}

	const rwo = csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	for _, tc := range []struct {
		name string
		caps []*csi.VolumeCapability
		want bool
	}{
		{"ReadWriteOnce", []*csi.VolumeCapability{capability(false, rwo)}, true},
		{"ReadWriteOncePod", []*csi.VolumeCapability{capability(false, csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER)}, true},
		{"ReadWriteMany", []*csi.VolumeCapability{capability(false, csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER)}, true},
		{"ReadOnlyMany", []*csi.VolumeCapability{capability(false, csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY)}, true},
		{"unknown mode", []*csi.VolumeCapability{capability(false, rwo), capability(false, csi.VolumeCapability_AccessMode_UNKNOWN)}, false},
		{"raw block", []*csi.VolumeCapability{capability(false, rwo), capability(true, rwo)}, false},
	} {
		resp, err := cs.ValidateVolumeCapabilities(context.Background(), &csi.ValidateVolumeCapabilitiesRequest{VolumeId: "/buckets/pvc-abc", VolumeCapabilities: tc.caps})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if confirmed := len(resp.GetConfirmed().GetVolumeCapabilities()) == len(tc.caps); confirmed != tc.want || confirmed == (resp.GetMessage() != "") {
			t.Errorf("%s: confirmed %v with message %q, want confirmed %v", tc.name, confirmed, resp.GetMessage(), tc.want)
		}
	}
}
