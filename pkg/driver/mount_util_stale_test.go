package driver

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"k8s.io/mount-utils"
)

// TestCleanupStaleStagingPathUnmountsOnlyAMount checks that a stale staging
// path is unmounted before it is removed when it still is a mount, alive or
// dead, and that a plain directory is removed without an umount, which would
// only fail with EINVAL there and log a warning.
func TestCleanupStaleStagingPathUnmountsOnlyAMount(t *testing.T) {
	for _, tc := range []struct {
		name        string
		mounted     bool
		checkErr    error
		wantUnmount bool
	}{
		{name: "plain directory"},
		{name: "mounted", mounted: true, wantUnmount: true},
		{name: "dead FUSE mount", mounted: true, checkErr: syscall.ENOTCONN, wantUnmount: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stagingPath := filepath.Join(resolvedTempDir(t), "globalmount")
			if err := os.MkdirAll(stagingPath, 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			origMountutil := mountutil
			defer func() { mountutil = origMountutil }()
			var mounts []mount.MountPoint
			if tc.mounted {
				mounts = []mount.MountPoint{{Device: "fuse", Path: stagingPath, Type: "fuse.seaweedfs"}}
			}
			fake := mount.NewFakeMounter(mounts)
			if tc.checkErr != nil {
				fake.MountCheckErrors = map[string]error{stagingPath: tc.checkErr}
			}
			mountutil = fake

			if err := cleanupStaleStagingPath(stagingPath); err != nil {
				t.Fatalf("cleanupStaleStagingPath: %v", err)
			}
			unmounted := false
			for _, a := range fake.GetLog() {
				if a.Action == mount.FakeActionUnmount {
					unmounted = true
				}
			}
			if unmounted != tc.wantUnmount {
				t.Fatalf("unmounted: %v, want %v", unmounted, tc.wantUnmount)
			}
			if _, err := os.Stat(stagingPath); !os.IsNotExist(err) {
				t.Fatalf("staging path not removed: %v", err)
			}
		})
	}
}
