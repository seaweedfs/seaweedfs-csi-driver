//go:build linux && integration

package mountmanager

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestIntegrationTakeoverMovesALiveMount takes a live mount over with a real
// weed. One manager mounts a volume and another takes the mount over while a
// file that was opened before is appended to through it. The first manager
// must leave the mount alone once its weed has exited, the mount must stay the
// same mount, and every line must arrive in order.
//
// It needs root (weed mounts directly), /dev/fuse, and a weed with the mount
// handover in WEED_BINARY.
//
// Run with: sudo WEED_BINARY=/path/to/weed go test -tags integration -run TestIntegrationTakeover ./pkg/mountmanager/
func TestIntegrationTakeoverMovesALiveMount(t *testing.T) {
	skipIfNotRoot(t)
	weed := os.Getenv("WEED_BINARY")
	if weed == "" {
		t.Skip("WEED_BINARY is not set: the test needs a weed with the mount handover")
	}
	if _, err := os.Stat("/dev/fuse"); err != nil {
		t.Skip("no /dev/fuse")
	}

	base := t.TempDir()
	// A unix socket path is limited to about 100 bytes; t.TempDir is long.
	sockDir, err := os.MkdirTemp("", "ho")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	filer := startWeedMini(t, weed, filepath.Join(base, "data"))

	target := filepath.Join(base, "mnt")
	socket := filepath.Join(sockDir, "seaweedfs-mount-test.sock")
	request := func(cache string) *MountRequest {
		return &MountRequest{
			VolumeID: "vol", TargetPath: target, CacheDir: cache, LocalSocket: socket,
			MountArgs: []string{
				"-logtostderr=true", "mount", "-filer=" + filer, "-dir=" + target,
				"-filer.path=/", "-dirAutoCreate", "-allowOthers=false",
				"-localSocket=" + socket, "-cacheDir=" + cache, "-cacheCapacityMB=64",
			},
		}
	}
	// Whatever happens, leave no mount behind.
	t.Cleanup(func() { exec.Command("umount", "-l", target).Run() })

	a := NewManager(Config{WeedBinary: weed})
	b := NewManager(Config{WeedBinary: weed})
	if _, err := a.Mount(request(filepath.Join(base, "cache-a"))); err != nil {
		t.Fatalf("mount through the first manager: %v", err)
	}
	before := mountID(t, target)

	// A file that is open across the takeover, appended to all along.
	f, err := os.OpenFile(filepath.Join(target, "log.txt"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	appendErr := make(chan error, 1)
	var lines atomic.Int64
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				appendErr <- nil
				return
			default:
			}
			if _, err := fmt.Fprintf(f, "line %d\n", i); err != nil {
				appendErr <- err
				return
			}
			lines.Add(1)
			time.Sleep(5 * time.Millisecond)
		}
	}()
	time.Sleep(500 * time.Millisecond)

	start := time.Now()
	if _, err := b.Takeover(request(filepath.Join(base, "cache-b"))); err != nil {
		close(stop)
		t.Fatalf("takeover through the second manager: %v", err)
	}
	t.Logf("takeover request took %v", time.Since(start))

	// The first weed exits, and its manager drops it without unmounting.
	deadline := time.Now().Add(20 * time.Second)
	for {
		resp, err := a.Mounted(&MountedRequest{VolumeID: "vol", TargetPath: target})
		if err == nil && !resp.Mounted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first manager still holds the mount after the takeover")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// The exit handling of the first manager runs after the process exit.
	time.Sleep(500 * time.Millisecond)

	close(stop)
	if err := <-appendErr; err != nil {
		t.Fatalf("append through the takeover: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close after the takeover: %v", err)
	}
	if after := mountID(t, target); after != before {
		t.Fatalf("mount id %d after the takeover, %d before: the mount was replaced", after, before)
	}
	if resp, err := b.Mounted(&MountedRequest{VolumeID: "vol", TargetPath: target}); err != nil || !resp.Mounted {
		t.Fatalf("the second manager does not hold the mount: %+v, %v", resp, err)
	}
	data, err := os.ReadFile(filepath.Join(target, "log.txt"))
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if int64(len(got)) != lines.Load() {
		t.Fatalf("%d lines in the file, %d appended", len(got), lines.Load())
	}
	for i, line := range got {
		if line != fmt.Sprintf("line %d", i) {
			t.Fatalf("line %d is %q", i, line)
		}
	}
	t.Logf("%d lines appended across the takeover", len(got))

	if _, err := b.Unmount(&UnmountRequest{VolumeID: "vol", TargetPath: target}); err != nil {
		t.Fatalf("unmount through the second manager: %v", err)
	}
	if _, err := mountIDOf(target); err == nil {
		t.Fatal("still mounted after the unmount")
	}
}

// startWeedMini starts weed mini with ports of its own and returns the filer
// address for weed mount.
func startWeedMini(t *testing.T, weed, dataDir string) string {
	t.Helper()
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ports := freePorts(t, 10)
	p := func(i int) string { return strconv.Itoa(ports[i]) }
	log, err := os.Create(filepath.Join(filepath.Dir(dataDir), "mini.log"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(weed, "-logtostderr=true", "mini", "-dir="+dataDir,
		"-ip=127.0.0.1", "-ip.bind=127.0.0.1",
		"-master.port="+p(0), "-master.port.grpc="+p(1),
		"-volume.port="+p(2), "-volume.port.grpc="+p(3),
		"-filer.port="+p(4), "-filer.port.grpc="+p(5),
		"-mq.broker.port="+p(6),
		"-admin.port="+p(7), "-admin.port.grpc="+p(8), "-admin.port.legacy=0",
		"-debug.port="+p(9),
		"-s3=false", "-webdav=false", "-admin.ui=false", "-vector=false",
		"-master.telemetry=false")
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
		log.Close()
	})
	client := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(60 * time.Second)
	for {
		resp, err := client.Get("http://127.0.0.1:" + p(4) + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return "127.0.0.1:" + p(4) + "." + p(5)
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("weed mini did not become healthy")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func freePorts(t *testing.T, n int) []int {
	t.Helper()
	var listeners []net.Listener
	var ports []int
	for range n {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listeners = append(listeners, l)
		ports = append(ports, l.Addr().(*net.TCPAddr).Port)
	}
	for _, l := range listeners {
		l.Close()
	}
	return ports
}

// mountID returns the id of the mount at path in /proc/self/mountinfo.
func mountID(t *testing.T, path string) int {
	t.Helper()
	id, err := mountIDOf(path)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func mountIDOf(path string) (int, error) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return 0, err
	}
	defer f.Close()
	id := -1
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) > 4 && fields[4] == path {
			id, _ = strconv.Atoi(fields[0]) // the last one is on top
		}
	}
	if id < 0 {
		return 0, fmt.Errorf("nothing is mounted at %s", path)
	}
	return id, nil
}
