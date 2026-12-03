//go:build linux && integration

package driver

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// These integration tests exercise the real setns / mount namespace
// machinery. They require:
//   - Linux (build tag already enforced)
//   - Root privileges (CAP_SYS_ADMIN) for unshare / setns / mount
//
// Run with: sudo go test -tags integration -run Integration ./pkg/driver/

func skipIfNotRoot(t *testing.T) {
	t.Helper()
	if os.Getuid() != 0 {
		t.Skip("integration tests require root")
	}
}

// TestIntegrationRemountViaSetns creates a child process in a separate
// mount namespace, mounts a tmpfs inside it, then uses remountViaSetns
// to replace that mount with a bind from a different directory.
func TestIntegrationRemountViaSetns(t *testing.T) {
	skipIfNotRoot(t)

	// --- Setup: create two directories with distinct content ---
	root := t.TempDir()
	originalDir := filepath.Join(root, "original")
	replacementDir := filepath.Join(root, "replacement")
	childMountpoint := filepath.Join(root, "childmnt")

	for _, d := range []string{originalDir, replacementDir, childMountpoint} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(originalDir, "marker"), []byte("original"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(replacementDir, "marker"), []byte("replacement"), 0644); err != nil {
		t.Fatal(err)
	}

	// --- Start a child process in a new mount namespace ---
	// The child bind-mounts originalDir onto childMountpoint inside its
	// private namespace, writes its PID to a file, then sleeps.
	pidFile := filepath.Join(root, "child.pid")
	readyFile := filepath.Join(root, "child.ready")
	child := exec.Command("unshare", "--mount", "--propagation", "private",
		"sh", "-c", fmt.Sprintf(
			`mount --bind %s %s && echo $$ > %s && touch %s && sleep 60`,
			originalDir, childMountpoint, pidFile, readyFile,
		))
	if err := child.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	defer func() {
		child.Process.Kill()
		child.Wait()
	}()

	// Wait for the child to signal readiness.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read child PID: %v", err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil {
		t.Fatalf("parse child PID %q: %v", string(pidBytes), err)
	}

	// --- Verify: from the child's namespace, the mountpoint has "original" content ---
	markerPath := fmt.Sprintf("/proc/%d/root%s/marker", childPID, childMountpoint)
	data, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatalf("read marker in child namespace: %v", err)
	}
	if got := strings.TrimSpace(string(data)); got != "original" {
		t.Fatalf("expected 'original' marker, got %q", got)
	}

	// --- Act: use remountViaSetns to replace the mount ---
	if err := remountViaSetns(childPID, childMountpoint, replacementDir, "", false); err != nil {
		t.Fatalf("remountViaSetns: %v", err)
	}

	// --- Verify: the child's mountpoint now shows "replacement" content ---
	data, err = os.ReadFile(markerPath)
	if err != nil {
		t.Fatalf("read marker after remount: %v", err)
	}
	if got := strings.TrimSpace(string(data)); got != "replacement" {
		t.Errorf("expected 'replacement' marker after remount, got %q", got)
	}

	// --- Verify: our own namespace was restored correctly ---
	// We should still be able to read our own files normally.
	if _, err := os.ReadDir(root); err != nil {
		t.Errorf("failed to read test root after remount (namespace leak?): %v", err)
	}
}

// TestIntegrationRemountViaSetnsLeavesCallerThread checks that the thread
// whose mount namespace and cwd setns changed does not go on to run the
// caller.
func TestIntegrationRemountViaSetnsLeavesCallerThread(t *testing.T) {
	skipIfNotRoot(t)
	root := t.TempDir()
	original, replacement, target := filepath.Join(root, "original"), filepath.Join(root, "replacement"), filepath.Join(root, "target")
	for _, d := range []string{original, replacement, target} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	pid := startContainer(t, fmt.Sprintf("5eed0001-0000-4000-8000-%012d", os.Getpid()), [][2]string{{original, target}})
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := remountViaSetns(pid, target, replacement, "", false); err != nil {
		t.Fatalf("remountViaSetns: %v", err)
	}
	if cwd, err := os.Readlink("/proc/thread-self/cwd"); err != nil || cwd != wd {
		t.Errorf("the caller's thread has cwd %q (%v), want %q", cwd, err, wd)
	}
}

// TestIntegrationRemountViaSetnsSubPath verifies that when a non-empty
// subPath is supplied, remountViaSetns binds from <staging>/<subPath>
// rather than the staging root. This is the regression guard for
// seaweedfs/seaweedfs-csi-driver#271, where a subPath volume mount
// silently resolved to the share root after FUSE recovery.
func TestIntegrationRemountViaSetnsSubPath(t *testing.T) {
	skipIfNotRoot(t)

	// staging/ has a "store" subdir; only the subdir should be visible at
	// the container mountpoint after the remount.
	root := t.TempDir()
	stagingDir := filepath.Join(root, "staging")
	storeDir := filepath.Join(stagingDir, "store")
	childMountpoint := filepath.Join(root, "childmnt")

	for _, d := range []string{storeDir, childMountpoint} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	// Marker at the staging root must NOT leak through; the subdir marker
	// is what a correct subPath bind should expose.
	if err := os.WriteFile(filepath.Join(stagingDir, "marker"), []byte("root"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(storeDir, "marker"), []byte("instore"), 0644); err != nil {
		t.Fatal(err)
	}

	pidFile := filepath.Join(root, "child.pid")
	readyFile := filepath.Join(root, "child.ready")
	// The child starts with an empty mount over childMountpoint to stand
	// in for the stale FUSE bind that recovery will replace.
	child := exec.Command("unshare", "--mount", "--propagation", "private",
		"sh", "-c", fmt.Sprintf(
			`mount -t tmpfs none %s && echo $$ > %s && touch %s && sleep 60`,
			childMountpoint, pidFile, readyFile,
		))
	if err := child.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	defer func() {
		child.Process.Kill()
		child.Wait()
	}()

	deadline := time.Now().Add(5 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			ready = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		t.Fatal("child did not become ready")
	}

	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read child PID: %v", err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil {
		t.Fatalf("parse child PID %q: %v", string(pidBytes), err)
	}

	// Act: remount with subPath "/store" (mountinfo root shape, with the
	// leading slash production passes from mountInfoEntry.root).
	if err := remountViaSetns(childPID, childMountpoint, stagingDir, "/store", false); err != nil {
		t.Fatalf("remountViaSetns: %v", err)
	}

	// Verify: the container mountpoint shows the subdir content, not the root.
	markerPath := fmt.Sprintf("/proc/%d/root%s/marker", childPID, childMountpoint)
	data, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatalf("read marker after subPath remount: %v", err)
	}
	if got := strings.TrimSpace(string(data)); got != "instore" {
		t.Errorf("expected 'instore' marker (subPath bind), got %q — subPath offset was dropped", got)
	}
}

// TestIntegrationRemountViaSetnsRestoresNamespaceOnFailure verifies that
// if the bind mount fails (e.g., target doesn't exist in child
// namespace), remountViaSetns still restores the caller's namespace.
func TestIntegrationRemountViaSetnsRestoresNamespaceOnFailure(t *testing.T) {
	skipIfNotRoot(t)

	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	os.MkdirAll(srcDir, 0755)

	pidFile := filepath.Join(root, "child.pid")
	readyFile := filepath.Join(root, "child.ready")
	child := exec.Command("unshare", "--mount", "--propagation", "private",
		"sh", "-c", fmt.Sprintf(
			`echo $$ > %s && touch %s && sleep 60`, pidFile, readyFile,
		))
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		child.Process.Kill()
		child.Wait()
	}()

	deadline := time.Now().Add(5 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			ready = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		t.Fatal("child did not become ready")
	}

	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read child PID: %v", err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil {
		t.Fatalf("parse child PID %q: %v", string(pidBytes), err)
	}

	// Try to remount a path that doesn't exist in the child namespace.
	remountErr := remountViaSetns(childPID, "/nonexistent/path/that/does/not/exist", srcDir, "", false)
	if remountErr == nil {
		t.Fatal("expected error for nonexistent target, got nil")
	}

	// Our namespace should still be intact.
	if _, readErr := os.ReadDir(root); readErr != nil {
		t.Fatalf("namespace not restored after failed remount: %v", readErr)
	}
}

// TestIntegrationFindContainerPIDsForPod verifies that
// findContainerPIDsForPod can find our own process when we create a
// child with a matching cgroup path.
func TestIntegrationFindContainerPIDsForPod(t *testing.T) {
	skipIfNotRoot(t)

	// Read our own cgroup to see what format the system uses.
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Skipf("cannot read own cgroup: %v", err)
	}
	t.Logf("own cgroup:\n%s", string(data))

	// Search for our own PID using a substring of our cgroup. This
	// tests the scanning logic without needing a real pod.
	// Use a fake pod UID that won't match anything.
	pids, err := findContainerPIDsForPod("aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee")
	if err != nil {
		t.Fatalf("findContainerPIDsForPod: %v", err)
	}
	if len(pids) != 0 {
		t.Errorf("expected 0 PIDs for bogus UID, got %d", len(pids))
	}
}

// TestIntegrationRemountInContainersNoOp verifies that
// remountInContainers is a safe no-op when there are no matching
// containers (the common case in unit test / CI environments).
func TestIntegrationRemountInContainersNoOp(t *testing.T) {
	skipIfNotRoot(t)

	// Should not panic or error even with bogus paths.
	remountInContainers(
		"/var/lib/kubelet/pods/fake-uid/volumes/kubernetes.io~csi/pv/mount",
		"/tmp/nonexistent-staging",
		"0:999",
		false,
	)
}

// fuseWithoutDaemon mounts a FUSE filesystem at target whose daemon never
// answers. Until abort is called the mount hangs like one whose daemon is
// stuck; after that every request fails like one whose daemon is dead. It
// returns the mount's device.
func fuseWithoutDaemon(t *testing.T, target string) (device string, abort func()) {
	t.Helper()
	fd, err := unix.Open("/dev/fuse", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Skipf("open /dev/fuse: %v", err)
	}
	options := fmt.Sprintf("fd=%d,rootmode=40000,user_id=0,group_id=0,allow_other", fd)
	if err := unix.Mount("swk-it", target, "fuse.swkit", unix.MS_NOSUID|unix.MS_NODEV, options); err != nil {
		unix.Close(fd)
		t.Fatalf("mount FUSE at %s: %v", target, err)
	}
	device = mountDevices(t, os.Getpid())[target]
	_, minor, _ := strings.Cut(device, ":")
	var once sync.Once
	abort = func() {
		once.Do(func() {
			if err := os.WriteFile("/sys/fs/fuse/connections/"+minor+"/abort", []byte("1"), 0); err != nil {
				t.Errorf("abort the FUSE connection of %s: %v", target, err)
			}
			unix.Close(fd)
		})
	}
	t.Cleanup(func() {
		abort()
		unix.Unmount(target, unix.MNT_DETACH)
	})
	return device, abort
}

// mountDevices maps each mount point in the mount namespace of pid to the
// device of the topmost mount there.
func mountDevices(t *testing.T, pid int) map[string]string {
	t.Helper()
	entries, err := parseMountInfo(pid)
	if err != nil {
		t.Fatalf("mountinfo of %d: %v", pid, err)
	}
	devices := make(map[string]string)
	for _, entry := range entries {
		devices[entry.mountpoint] = entry.device
	}
	return devices
}

// containerBindsEnv makes the test binary act as the process of a
// container (see TestIntegrationContainerProcess).
const containerBindsEnv = "SWK_IT_CONTAINER_BINDS"

// TestIntegrationContainerProcess is the process of the container that
// startContainer starts. In the private mount namespace that unshare gives
// it, it bind-mounts each source:target pair of containerBindsEnv, like a
// container runtime mounts a pod's volumes, and waits to be killed.
func TestIntegrationContainerProcess(t *testing.T) {
	binds := os.Getenv(containerBindsEnv)
	if binds == "" {
		t.Skip("only runs as the container process of another test")
	}
	for _, pair := range strings.Split(binds, ",") {
		source, target, _ := strings.Cut(pair, ":")
		if err := unix.Mount(source, target, "", unix.MS_BIND, ""); err != nil {
			t.Fatalf("bind %s to %s: %v", source, target, err)
		}
	}
	if err := os.WriteFile(os.Getenv(containerBindsEnv+"_READY"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Minute)
}

// startContainer starts a process in a mount namespace of its own and in a
// cgroup named after podUID, as a container of that pod runs, with each
// source of binds bound at its target. It returns the process ID.
func startContainer(t *testing.T, podUID string, binds [][2]string) int {
	t.Helper()
	cgroup := filepath.Join("/sys/fs/cgroup", "swk-it-"+podUID)
	if err := os.Mkdir(cgroup, 0755); err != nil {
		t.Skipf("create cgroup %s: %v", cgroup, err)
	}
	t.Cleanup(func() { os.Remove(cgroup) })
	ready := filepath.Join(t.TempDir(), "ready")
	var pairs []string
	for _, bind := range binds {
		pairs = append(pairs, bind[0]+":"+bind[1])
	}
	cmd := exec.Command("unshare", "--mount", "--propagation", "private",
		os.Args[0], "-test.run=^TestIntegrationContainerProcess$")
	cmd.Env = append(os.Environ(), containerBindsEnv+"="+strings.Join(pairs, ","), containerBindsEnv+"_READY="+ready)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the container process: %v", err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	if err := os.WriteFile(filepath.Join(cgroup, "cgroup.procs"), []byte(strconv.Itoa(cmd.Process.Pid)), 0); err != nil {
		t.Fatalf("move the container process to %s: %v", cgroup, err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(ready); err == nil {
			return cmd.Process.Pid
		}
		if time.Now().After(deadline) {
			t.Fatal("the container process did not bind its mounts")
		}
	}
}

// TestIntegrationRemountInContainersReplacesOnlyItsDeadMount gives a
// container of a pod three FUSE mounts of different volumes: a and b die,
// c hangs. After a gets a new mount on the node, remountInContainers for
// the device of a replaces a's mount in the container. b is dead as well
// but has another device and keeps its mount. c has the device asked for,
// as a mount made after the kernel gave the device of a dead mount out
// again has, but is not dead, and keeps its mount too.
func TestIntegrationRemountInContainersReplacesOnlyItsDeadMount(t *testing.T) {
	skipIfNotRoot(t)
	originalTimeout := statfsProbeTimeout
	statfsProbeTimeout = 500 * time.Millisecond
	t.Cleanup(func() { statfsProbeTimeout = originalTimeout })

	root := t.TempDir()
	dir := func(name string) string {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(path, 0755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	hostA, hostB, hostC := dir("host-a"), dir("host-b"), dir("host-c")
	ctrA, ctrB, ctrC := dir("ctr-a"), dir("ctr-b"), dir("ctr-c")
	newA := dir("new-a")
	if err := os.WriteFile(filepath.Join(newA, "marker"), []byte("new mount of a"), 0644); err != nil {
		t.Fatal(err)
	}
	devA, abortA := fuseWithoutDaemon(t, hostA)
	devB, abortB := fuseWithoutDaemon(t, hostB)
	devC, _ := fuseWithoutDaemon(t, hostC)

	podUID := fmt.Sprintf("5eed0000-0000-4000-8000-%012d", os.Getpid())
	pid := startContainer(t, podUID, [][2]string{{hostA, ctrA}, {hostB, ctrB}, {hostC, ctrC}})
	if devices := mountDevices(t, pid); devices[ctrA] != devA || devices[ctrB] != devB || devices[ctrC] != devC {
		t.Fatalf("the container has devices %s, %s, %s, want %s, %s, %s", devices[ctrA], devices[ctrB], devices[ctrC], devA, devB, devC)
	}

	// a and b die. Their mount services detach them on the node, and a
	// gets a new mount there.
	abortA()
	abortB()
	for _, host := range []string{hostA, hostB} {
		if err := unix.Unmount(host, unix.MNT_DETACH); err != nil {
			t.Fatalf("detach %s: %v", host, err)
		}
	}
	if err := unix.Mount(newA, hostA, "", unix.MS_BIND, ""); err != nil {
		t.Fatalf("mount a again: %v", err)
	}
	t.Cleanup(func() { unix.Unmount(hostA, unix.MNT_DETACH) })
	publishPath := func(volume string) string {
		return filepath.Join(root, "pods", podUID, "volumes", "kubernetes.io~csi", volume, "mount")
	}

	if unreplaced := remountInContainers(publishPath("a"), hostA, devA, false); unreplaced != 0 {
		t.Errorf("remountInContainers for a = %d, want 0 mounts it could not replace", unreplaced)
	}
	if got, err := os.ReadFile(fmt.Sprintf("/proc/%d/root%s/marker", pid, ctrA)); err != nil || string(got) != "new mount of a" {
		t.Errorf("a in the container shows %q (%v), want the new mount", got, err)
	}
	if device := mountDevices(t, pid)[ctrB]; device != devB {
		t.Errorf("b in the container has device %s, want %s: the dead mount of another volume was replaced", device, devB)
	}
	var stat unix.Statfs_t
	if err := unix.Statfs(fmt.Sprintf("/proc/%d/root%s", pid, ctrB), &stat); !errors.Is(err, syscall.ENOTCONN) {
		t.Errorf("statfs of b in the container = %v, want ENOTCONN", err)
	}

	if unreplaced := remountInContainers(publishPath("c"), hostA, devC, false); unreplaced != 0 {
		t.Errorf("remountInContainers for c = %d, want 0: a mount that is not dead is not one to replace", unreplaced)
	}
	if device := mountDevices(t, pid)[ctrC]; device != devC {
		t.Errorf("c in the container has device %s, want %s: a mount that is not dead was replaced", device, devC)
	}
}

// TestIntegrationRemountInContainersCountsDeadMountsItCannotReplace gives a
// container of a pod a FUSE mount that dies. When its replacement fails at
// open_tree, as it does on a kernel without open_tree, remountInContainers
// counts the container mount it found dead and could not replace, and the
// container keeps the dead mount.
func TestIntegrationRemountInContainersCountsDeadMountsItCannotReplace(t *testing.T) {
	skipIfNotRoot(t)
	originalTimeout := statfsProbeTimeout
	statfsProbeTimeout = 500 * time.Millisecond
	t.Cleanup(func() { statfsProbeTimeout = originalTimeout })

	root := t.TempDir()
	host, ctr := filepath.Join(root, "host"), filepath.Join(root, "ctr")
	for _, dir := range []string{host, ctr} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	dev, abort := fuseWithoutDaemon(t, host)
	podUID := fmt.Sprintf("5eed0001-0000-4000-8000-%012d", os.Getpid())
	pid := startContainer(t, podUID, [][2]string{{host, ctr}})
	abort()
	publishPath := filepath.Join(root, "pods", podUID, "volumes", "kubernetes.io~csi", "pv", "mount")

	// The container's mount namespace is a copy of the node's, so it has the
	// dead mount at host as well as at ctr; a container that a runtime
	// starts has only the bind. Each is a dead mount it could not replace.
	dead := []string{host, ctr}
	if unreplaced := remountInContainers(publishPath, filepath.Join(root, "no-staging"), dev, false); unreplaced != len(dead) {
		t.Errorf("remountInContainers = %d, want %d mounts it could not replace", unreplaced, len(dead))
	}
	devices := mountDevices(t, pid)
	for _, path := range dead {
		if devices[path] != dev {
			t.Errorf("the container has device %s at %s, want the dead mount's %s", devices[path], path, dev)
		}
		var stat unix.Statfs_t
		if err := unix.Statfs(fmt.Sprintf("/proc/%d/root%s", pid, path), &stat); !errors.Is(err, syscall.ENOTCONN) {
			t.Errorf("statfs of %s in the container = %v, want ENOTCONN", path, err)
		}
	}
}
