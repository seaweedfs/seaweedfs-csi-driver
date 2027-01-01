//go:build linux

package driver

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"k8s.io/mount-utils"
)

// hungMounter is a mount table whose mounts do not answer: a check or a
// regular unmount of one waits for its daemon.
type hungMounter struct {
	*mount.FakeMounter
	hung chan struct{} // closed once the mount is detached
}

func (m hungMounter) IsMountPoint(path string) (bool, error) {
	<-m.hung
	return m.FakeMounter.IsMountPoint(path)
}

// A pod is deleted while the weed mount of its volume hangs. Its unpublish must
// not wait for the weed mount with the volume lock held: the pod would stay
// Terminating, and the recovery of the mount would never get the lock.
func TestUnpublishDetachesAMountThatDoesNotAnswer(t *testing.T) {
	for _, tracked := range []bool{true, false} {
		target := filepath.Join(resolvedTempDir(t), "mount")
		if err := os.Mkdir(target, 0750); err != nil {
			t.Fatal(err)
		}
		mounts := hungMounter{mount.NewFakeMounter([]mount.MountPoint{{Path: target}}), make(chan struct{})}
		originalMountutil, originalLazy, originalStatfs, originalTimeout := mountutil, lazyUnmount, statfsFn, statfsProbeTimeout
		t.Cleanup(func() {
			mountutil, lazyUnmount, statfsFn, statfsProbeTimeout = originalMountutil, originalLazy, originalStatfs, originalTimeout
		})
		mountutil = mounts
		statfsProbeTimeout = 50 * time.Millisecond
		statfsFn = func(string) error { <-mounts.hung; return nil }
		lazyUnmount = func(path string) error {
			defer close(mounts.hung)
			return mounts.Unmount(path)
		}

		ns := newTestNodeServer(t, &fakeMounter{})
		if tracked {
			vol := &Volume{VolumeId: stagedVolumeID, driver: ns.Driver}
			vol.AddPublishPath(target, false)
			ns.volumes.Store(stagedVolumeID, vol)
		}
		done := make(chan error, 1)
		go func() {
			_, err := ns.NodeUnpublishVolume(context.Background(), unpublishRequest(target))
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("tracked %v: unpublish: %v", tracked, err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("tracked %v: unpublish waits for a mount that does not answer", tracked)
			close(mounts.hung)
			<-done
		}
		if _, err := os.Lstat(target); !os.IsNotExist(err) {
			t.Errorf("tracked %v: the target is still there: %v", tracked, err)
		}
	}
}
