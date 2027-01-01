package driver

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/seaweedfs/seaweedfs-csi-driver/pkg/mountmanager"
	"github.com/seaweedfs/seaweedfs/weed/glog"
	"k8s.io/mount-utils"
)

var mountutil = mount.New("")

var lazyUnmount = mountmanager.LazyUnmount

var forceUnmount = mountmanager.ForceUnmount

var isLikelyNotMountPointFn = mountutil.IsLikelyNotMountPoint

// isMountedWritableFn is isMountedWritable, except in tests.
var isMountedWritableFn = isMountedWritable

// isMountedWritable reports whether path is a mount point and not a read-only
// one. It reads the mount table, which a dead FUSE mount cannot block.
func isMountedWritable(path string) (bool, error) {
	mounts, err := mountutil.List()
	if err != nil {
		return false, fmt.Errorf("listing mounts: %w", err)
	}
	// the last mount on a path is the one in use
	for _, m := range slices.Backward(mounts) {
		if unescapeMountField(m.Path) == path {
			return !slices.Contains(m.Opts, "ro"), nil
		}
	}
	return false, nil
}

// unescapeMountField decodes the octal escape sequences util-linux uses
// for the root and mountpoint fields of /proc/<pid>/mountinfo. Space
// (\040), tab (\011), newline (\012) and backslash (\134) are written as
// three-digit octal so each field stays whitespace-free and splittable, so
// any '\' in the field begins such a sequence. Unknown sequences are left
// verbatim. Unlike strconv.Unquote this never errors and never trips over
// an embedded quote, so a path that fails to decode cannot silently
// collapse to "" — which for the root field would drop the subPath offset
// and re-introduce the share-root bind this change exists to prevent.
func unescapeMountField(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) &&
			isOctalDigit(s[i+1]) && isOctalDigit(s[i+2]) && isOctalDigit(s[i+3]) {
			b.WriteByte((s[i+1]-'0')<<6 | (s[i+2]-'0')<<3 | (s[i+3] - '0'))
			i += 3
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isOctalDigit(c byte) bool { return c >= '0' && c <= '7' }

// statfsProbeTimeout bounds every statfs probe. statfs on a hung FUSE
// daemon can block in the kernel indefinitely, so no caller — a CSI
// request holding the per-volume mutex or a health-monitor sweep — may
// wait on it unbounded. A var so tests can shorten it.
var statfsProbeTimeout = defaultHealthCheckTimeout

// hungMountAfter is how long one statfs may go unanswered before the mount
// counts as hung. A var so tests can shorten it.
var hungMountAfter = 5 * time.Minute

// statfsProbe is one in-flight statfs syscall for a path. Callers that
// arrive while it is still blocked attach to it instead of spawning
// another syscall goroutine, so a permanently hung daemon cannot
// accumulate one blocked goroutine per sweep or CSI retry.
type statfsProbe struct {
	started time.Time
	done    chan struct{}
	err     error
}

var statfsProbes sync.Map // map[string]*statfsProbe

// probeStatfs returns the result of a statfs probe for path,
// deduplicated and bounded. (err, true) means the syscall produced a
// result; (nil, false) means the wait timed out — an inconclusive result
// that must never be treated as proof of a dead mount.
//
// A timed-out probe stays registered until its syscall returns, so later
// callers reuse it rather than pile up blocked goroutines. Once the
// mount at path is detached or replaced, callers must resetStatfsProbe:
// the in-flight result describes the old mount and must not be reused
// for the new one.
func probeStatfs(path string) (error, bool) {
	p, loaded := statfsProbes.LoadOrStore(path, &statfsProbe{started: time.Now(), done: make(chan struct{})})
	probe := p.(*statfsProbe)
	if !loaded {
		statfs := statfsFn
		go func() {
			defer func() {
				if r := recover(); r != nil {
					glog.Errorf("statfs probe for %s panicked: %v", path, r)
					probe.err = fmt.Errorf("statfs probe for %s panicked: %v", path, r)
				}
				// Drop the map entry before signalling completion: a
				// caller that LoadOrStores this finished probe after
				// done closes would reuse a result describing the old
				// mount. CompareAndDelete so a probe orphaned by
				// resetStatfsProbe cannot remove a newer probe's entry.
				statfsProbes.CompareAndDelete(path, probe)
				close(probe.done)
			}()
			probe.err = statfs(path)
		}()
	}
	select {
	case <-probe.done:
		return probe.err, true
	case <-time.After(statfsProbeTimeout):
		return nil, false
	}
}

// resetStatfsProbe forgets an in-flight probe for path after the mount
// there was detached or replaced. The orphaned goroutine still exits on
// its own when the syscall returns; it just stops absorbing new callers.
func resetStatfsProbe(path string) {
	statfsProbes.Delete(path)
}

// daemonState is what a statfs probe of a mount says about its daemon.
type daemonState int

const (
	daemonAnswers daemonState = iota // or nothing is mounted at the path
	daemonGone
	daemonSlow // a probe that timed out does not tell it from a hung one
	daemonHung // a statfs is unanswered for hungMountAfter
)

func probeDaemon(path string) daemonState {
	err, probed := probeStatfs(path)
	if probed && mount.IsCorruptedMnt(err) {
		return daemonGone
	}
	if probed {
		return daemonAnswers
	}
	if p, pending := statfsProbes.Load(path); pending && time.Since(p.(*statfsProbe).started) >= hungMountAfter {
		return daemonHung
	}
	return daemonSlow
}

// cleanupPublishPath unmounts the publish path of a pod that is gone and removes
// it. The stat and the umount of a mount whose daemon does not answer wait for
// the daemon, and the caller holds the volume lock, which the recovery of such a
// mount needs as well. So that bind is detached first, which asks no daemon and
// leaves the other mounts of the volume alone.
func cleanupPublishPath(path string) error {
	if _, answered := probeStatfs(path); !answered {
		glog.Warningf("the mount at %s does not answer, detaching it", path)
		// EINVAL: it is detached already, and only the old probe still waits.
		if err := lazyUnmount(path); err != nil && !errors.Is(err, syscall.EINVAL) && !os.IsNotExist(err) {
			return fmt.Errorf("detaching %s: %w", path, err)
		}
		resetStatfsProbe(path)
	}
	if err := mount.CleanupMountPoint(path, mountutil, true); err != nil {
		return err
	}
	// The bind mount was removed; an in-flight probe's result describes
	// the old mount and must not be reused for its replacement.
	resetStatfsProbe(path)
	return nil
}

// isStagingPathHealthy checks if the staging path has a healthy FUSE mount.
// It returns true if the path is mounted and accessible, false otherwise.
func isStagingPathHealthy(stagingPath string) bool {
	// Check if path exists
	info, err := os.Stat(stagingPath)
	if err != nil {
		if os.IsNotExist(err) {
			glog.V(4).Infof("staging path %s does not exist", stagingPath)
			return false
		}
		// "Transport endpoint is not connected" or similar FUSE errors
		if mount.IsCorruptedMnt(err) {
			glog.Warningf("staging path %s has corrupted mount: %v", stagingPath, err)
			return false
		}
		glog.V(4).Infof("staging path %s stat error: %v", stagingPath, err)
		return false
	}

	// Check if it's a directory
	if !info.IsDir() {
		glog.Warningf("staging path %s is not a directory", stagingPath)
		return false
	}

	// Check if it's a mount point
	isMnt, err := mountutil.IsMountPoint(stagingPath)
	if err != nil {
		if mount.IsCorruptedMnt(err) {
			glog.Warningf("staging path %s has corrupted mount point: %v", stagingPath, err)
			return false
		}
		glog.V(4).Infof("staging path %s mount point check error: %v", stagingPath, err)
		return false
	}

	if !isMnt {
		glog.V(4).Infof("staging path %s is not a mount point", stagingPath)
		return false
	}

	// The checks above can be answered from the inode-attribute cache even
	// after the daemon is gone; statfs reaches the daemon, so a
	// corrupted-mount errno here proves the mount is dead. The probe is
	// bounded: a hung daemon is not a usable mount either, so a timeout
	// reports unhealthy — the guards downstream still refuse to stop or
	// remove a live mount.
	statfsErr, probed := probeStatfs(stagingPath)
	if !probed {
		glog.Warningf("staging path %s statfs probe timed out; treating the mount as unhealthy", stagingPath)
		return false
	}
	if mount.IsCorruptedMnt(statfsErr) {
		glog.Warningf("staging path %s mount is dead: %v", stagingPath, statfsErr)
		return false
	}

	// Deliberately not calling os.ReadDir(stagingPath) here. It used to be a
	// "FUSE is responsive" probe, but ReadDir enumerates the *entire* root
	// directory, and seaweedfs mount answers a readdir by fetching the whole
	// listing from the filer before returning anything to the kernel — on a
	// bucket with a large root this can legitimately take many minutes even
	// though the mount is perfectly healthy. checkHealth's 5s timeout then
	// marks it unhealthy and triggers a remount, which restarts that same
	// slow listing from scratch: the mount can never finish enumerating and
	// gets stuck in a permanent recovery loop.
	//
	// The statfs probe above is cheap (cost independent of directory size)
	// and catches a dead/disconnected daemon via IsCorruptedMnt (ENOTCONN).
	// That's sufficient liveness evidence without paying for a full
	// directory scan.
	glog.V(4).Infof("staging path %s is healthy", stagingPath)
	return true
}

// cleanupCorruptedStagingPath force-cleans a staging path whose FUSE
// daemon is already dead (ENOTCONN / IsCorruptedMnt). Safe because the
// kernel will reject reads/writes through a corrupted mount, so cleanup
// cannot propagate deletes through a live FUSE.
func cleanupCorruptedStagingPath(stagingPath string) error {
	if err := mount.CleanupMountPoint(stagingPath, mountutil, true); err != nil {
		glog.Warningf("standard cleanup of corrupted staging path %s failed: %v; trying lazy unmount", stagingPath, err)
		if lazyErr := lazyUnmount(stagingPath); lazyErr != nil {
			return fmt.Errorf("cleanup corrupted mount %s: cleanup %v, lazy unmount %v", stagingPath, err, lazyErr)
		}
		if err := os.RemoveAll(stagingPath); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	// The mount here was detached; a still-blocked probe's result
	// describes the old mount and must not be reused for its replacement.
	resetStatfsProbe(stagingPath)
	glog.Infof("successfully cleaned up corrupted staging path %s", stagingPath)
	return nil
}

// cleanupStaleStagingPath cleans up a stale or corrupted staging mount point.
// It attempts to unmount and remove the directory.
//
// Safety invariant: this function MUST NOT call os.RemoveAll on a path that
// is still a live mount point. If the staging path is still a working FUSE
// mount, RemoveAll would walk into the mount and recursively unlink user
// data through it. Callers (health monitor recovery, NodeStage/NodePublish
// re-stage) must treat a refusal as a hard failure rather than re-staging
// over an undeleted mount.
func cleanupStaleStagingPath(stagingPath string) error {
	glog.Infof("cleaning up stale staging path %s", stagingPath)

	// Surface unmount errors. A failed unmount almost always means the
	// FUSE mount is still alive (EBUSY because pods or bind mounts still
	// pin it), and silently dropping the error is what lets the
	// post-unmount RemoveAll below recurse into a live mount.
	//
	// A staging path that is only a directory, or is gone, has nothing to
	// unmount, and umount would just fail there. Any other state, a mount, a
	// dead FUSE mount or one that cannot be checked, is unmounted.
	var unmountErr error
	if isMnt, err := mountutil.IsMountPoint(stagingPath); isMnt || (err != nil && !os.IsNotExist(err)) {
		unmountErr = mountutil.Unmount(stagingPath)
		if unmountErr != nil {
			glog.Warningf("unmount staging path %s failed: %v", stagingPath, unmountErr)
		}
	}

	// Use Lstat so a leftover dangling symlink at stagingPath is still
	// discoverable (and removable) instead of being mis-classified by
	// stat-following ENOENT.
	_, statErr := os.Lstat(stagingPath)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			// Nothing mounted here; any in-flight probe's result is stale.
			resetStatfsProbe(stagingPath)
			glog.Infof("successfully cleaned up staging path %s", stagingPath)
			return nil
		}
		if mount.IsCorruptedMnt(statErr) {
			return cleanupCorruptedStagingPath(stagingPath)
		}
		glog.Warningf("stat on staging path %s failed during cleanup: %v", stagingPath, statErr)
		return statErr
	}

	// Re-check whether the path is still a mount point AFTER unmount.
	// If it is, the unmount failed (or completed only as a lazy detach
	// while the kernel still routes I/O to the FUSE daemon) and
	// RemoveAll would walk a live FUSE mount.
	isMnt, mntErr := mountutil.IsMountPoint(stagingPath)
	if mntErr != nil {
		if mount.IsCorruptedMnt(mntErr) {
			return cleanupCorruptedStagingPath(stagingPath)
		}
		return fmt.Errorf("check mount point %s after unmount: %w", stagingPath, mntErr)
	}
	if isMnt {
		return fmt.Errorf("refuse to remove staging path %s: still a mount point after unmount (unmount err: %v); not deleting through a live FUSE", stagingPath, unmountErr)
	}

	if err := os.RemoveAll(stagingPath); err != nil {
		glog.Warningf("failed to remove staging path %s: %v", stagingPath, err)
		return err
	}

	resetStatfsProbe(stagingPath)
	glog.Infof("successfully cleaned up staging path %s", stagingPath)
	return nil
}

func waitForMount(path string, timeout time.Duration) error {
	var elapsed time.Duration
	var interval = 10 * time.Millisecond
	for {
		notMount, err := mountutil.IsLikelyNotMountPoint(path)
		if err != nil {
			return err
		}
		if !notMount {
			return nil
		}
		time.Sleep(interval)
		elapsed = elapsed + interval
		if elapsed >= timeout {
			return errors.New("timeout waiting for mount")
		}
	}
}
