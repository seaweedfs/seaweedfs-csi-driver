package mountmanager

import (
	"errors"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"

	"k8s.io/mount-utils"
)

// waitForExitedWeedMount runs a process that exits at once and waits for it
// the way the mount service waits for a weed mount at target.
func waitForExitedWeedMount(t *testing.T, target string) {
	t.Helper()
	cmd, output := newWeedCommand("sh", []string{"-c", "exit 0"}, "vol")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	p := &weedMountProcess{cmd: cmd, target: target, output: output, exited: make(chan struct{}), done: make(chan struct{})}
	p.wait()
}

// TestWeedMountExitLeavesAnUnmountedTargetAlone checks that the target of a
// weed mount that unmounted it while stopping is not unmounted again: umount
// only fails with EINVAL there, and the fallback after it logs two warnings
// for every normal stop. A target that is gone is left alone too.
func TestWeedMountExitLeavesAnUnmountedTargetAlone(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target func(t *testing.T) string
	}{
		{name: "unmounted directory", target: func(t *testing.T) string { return t.TempDir() }},
		{name: "missing target", target: func(t *testing.T) string { return filepath.Join(t.TempDir(), "gone") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := tc.target(t)
			fake := mount.NewFakeMounter(nil)
			var lazyCalls int32
			restore := withFakeMounter(target, fake, func(string) error {
				atomic.AddInt32(&lazyCalls, 1)
				return nil
			})
			defer restore()

			waitForExitedWeedMount(t, target)

			for _, a := range fake.GetLog() {
				if a.Action == mount.FakeActionUnmount {
					t.Fatalf("unmounted %s, which was no longer a mount point", a.Target)
				}
			}
			if n := atomic.LoadInt32(&lazyCalls); n != 0 {
				t.Fatalf("lazy unmount called %d times for a target that was no longer a mount point", n)
			}
		})
	}
}

// TestWeedMountExitUnmountsATargetLeftMounted checks that a target the weed
// mount did not unmount, still mounted or with a dead FUSE connection, is
// unmounted, lazily when the regular unmount fails.
func TestWeedMountExitUnmountsATargetLeftMounted(t *testing.T) {
	for _, tc := range []struct {
		name       string
		checkErr   error
		unmountErr error
		wantLazy   bool
	}{
		{name: "still mounted"},
		{name: "dead FUSE connection", checkErr: syscall.ENOTCONN},
		{name: "regular unmount fails", checkErr: syscall.ENOTCONN, unmountErr: errors.New("umount: target is busy"), wantLazy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := t.TempDir()
			fake := mount.NewFakeMounter([]mount.MountPoint{{Device: "fuse", Path: target, Type: "fuse.seaweedfs"}})
			if tc.checkErr != nil {
				fake.MountCheckErrors = map[string]error{target: tc.checkErr}
			}
			var unmountCalls int32
			fake.UnmountFunc = func(string) error {
				atomic.AddInt32(&unmountCalls, 1)
				return tc.unmountErr
			}
			var lazyCalls int32
			restore := withFakeMounter(target, fake, func(string) error {
				atomic.AddInt32(&lazyCalls, 1)
				return nil
			})
			defer restore()

			waitForExitedWeedMount(t, target)

			if n := atomic.LoadInt32(&unmountCalls); n != 1 {
				t.Fatalf("unmount called %d times, want 1", n)
			}
			if got := atomic.LoadInt32(&lazyCalls) == 1; got != tc.wantLazy {
				t.Fatalf("lazy unmount called: %v, want %v", got, tc.wantLazy)
			}
		})
	}
}
