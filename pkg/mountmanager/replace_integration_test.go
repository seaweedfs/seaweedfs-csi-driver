//go:build linux && integration

package mountmanager

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestIntegrationReplaceMovesALiveMountToAnotherWeed moves a live mount to
// another weed binary inside one manager with a real weed. The manager runs a
// symlink that points at a copy A of weed; the link is pointed at a copy B,
// and passes of the replacement loop run until the mount is served by B. A
// file that was opened before is appended to, and read, all along. The mount
// must stay the same mount, every line must arrive in order, the old weed must
// exit with status 0, and only the new weed's cache directory may be left.
//
// It needs root (weed mounts directly), /dev/fuse, and a weed with the mount
// handover in WEED_BINARY.
//
// Run with: sudo WEED_BINARY=/path/to/weed go test -tags integration -run TestIntegrationReplace ./pkg/mountmanager/
func TestIntegrationReplaceMovesALiveMountToAnotherWeed(t *testing.T) {
	skipIfNotRoot(t)
	weed := os.Getenv("WEED_BINARY")
	if weed == "" {
		t.Skip("WEED_BINARY is not set: the test needs a weed with the mount handover")
	}
	if _, err := os.Stat("/dev/fuse"); err != nil {
		t.Skip("no /dev/fuse")
	}

	base := t.TempDir()
	sockDir, err := os.MkdirTemp("", "ho")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	filer := startWeedMini(t, weed, filepath.Join(base, "data"))

	// Two files of their own: copies, not links.
	copyWeed := func(name string) string {
		dst := filepath.Join(base, name)
		in, err := os.Open(weed)
		if err != nil {
			t.Fatal(err)
		}
		defer in.Close()
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o755)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(out, in); err != nil {
			t.Fatal(err)
		}
		if err := out.Close(); err != nil {
			t.Fatal(err)
		}
		return dst
	}
	weedA, weedB := copyWeed("weed-a"), copyWeed("weed-b")
	link := filepath.Join(base, "weed")
	flip := func(to string) {
		tmp := link + ".new"
		os.Remove(tmp)
		if err := os.Symlink(to, tmp); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, link); err != nil {
			t.Fatal(err)
		}
	}
	flip(weedA)

	target := filepath.Join(base, "mnt")
	socket := filepath.Join(sockDir, "seaweedfs-mount-test.sock")
	cache := filepath.Join(base, "cache")
	req := &MountRequest{
		VolumeID: "vol", TargetPath: target, CacheDir: cache, LocalSocket: socket,
		MountArgs: []string{
			"-logtostderr=true", "mount", "-filer=" + filer, "-dir=" + target,
			"-filer.path=/", "-dirAutoCreate", "-allowOthers=false",
			"-localSocket=" + socket, "-cacheDir=" + cache, "-cacheCapacityMB=64",
		},
	}
	t.Cleanup(func() { exec.Command("umount", "-l", target).Run() })

	m := NewManager(Config{WeedBinary: link})
	if _, err := m.Mount(req); err != nil {
		t.Fatalf("mount: %v", err)
	}
	before := mountID(t, target)
	old := m.getMount(target).process
	oldPid := old.cmd.Process.Pid
	exeOf := func(pid int) string {
		exe, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe")
		if err != nil {
			t.Fatal(err)
		}
		return exe
	}
	if exe := exeOf(oldPid); exe != weedA {
		t.Fatalf("the first weed (pid %d) runs %s, want %s", oldPid, exe, weedA)
	}
	t.Logf("mount id %d, first weed pid %d runs %s; cache dir: %s", before, oldPid, exeOf(oldPid), listDir(t, cache))

	f, err := os.OpenFile(filepath.Join(target, "log.txt"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	appendErr := make(chan error, 1)
	var lines, maxGapNs atomic.Int64
	go func() {
		last := time.Now()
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
			if gap := time.Since(last).Nanoseconds(); gap > maxGapNs.Load() {
				maxGapNs.Store(gap)
			}
			last = time.Now()
			time.Sleep(5 * time.Millisecond)
		}
	}()
	var readErrors, reads atomic.Int64
	readStop := make(chan struct{})
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			select {
			case <-readStop:
				return
			default:
			}
			data, err := os.ReadFile(filepath.Join(target, "log.txt"))
			reads.Add(1)
			if err != nil {
				readErrors.Add(1)
			} else if len(data) > 0 && !strings.HasPrefix(string(data), "line 0\n") {
				readErrors.Add(1)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	time.Sleep(500 * time.Millisecond)

	// Nothing moves while the link names the running file.
	if target, err := m.replaceOne(); target != "" || err != nil {
		close(stop)
		close(readStop)
		t.Fatalf("a pass with an unchanged binary: %q, %v", target, err)
	}
	flip(weedB)
	start := time.Now()
	deadline := start.Add(30 * time.Second)
	for {
		list, err := m.List(&ListRequest{})
		if err == nil && len(list.Mounts) == 1 && list.Mounts[0].WeedBinary == weedB && !list.Mounts[0].Replacing {
			break
		}
		if time.Now().After(deadline) {
			close(stop)
			close(readStop)
			t.Fatalf("the mount is not served by %s after 30 s: %+v", weedB, list)
		}
		if moved, err := m.replaceOne(); err != nil {
			close(stop)
			close(readStop)
			t.Fatalf("pass moved %q: %v", moved, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("the replacement took %v", time.Since(start))

	newProc := m.getMount(target).process
	newPid := newProc.cmd.Process.Pid
	if newPid == oldPid {
		t.Fatal("the process did not change")
	}
	if exe := exeOf(newPid); exe != weedB {
		t.Errorf("the new weed (pid %d) runs %s, want %s", newPid, exe, weedB)
	}
	select {
	case <-old.done:
	case <-time.After(20 * time.Second):
		t.Fatal("the old weed did not exit")
	}
	if old.exitErr != nil {
		t.Errorf("the old weed exited with %v, want status 0", old.exitErr)
	}
	time.Sleep(500 * time.Millisecond)

	close(stop)
	close(readStop)
	<-readDone
	if err := <-appendErr; err != nil {
		t.Fatalf("append through the replacement: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close after the replacement: %v", err)
	}
	if after := mountID(t, target); after != before {
		t.Fatalf("mount id %d after the replacement, %d before: the mount was replaced", after, before)
	}
	if resp, err := m.Mounted(&MountedRequest{VolumeID: "vol", TargetPath: target}); err != nil || !resp.Mounted {
		t.Fatalf("the manager does not hold the mount: %+v, %v", resp, err)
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
	if n := readErrors.Load(); n != 0 {
		t.Errorf("%d of %d reads failed or saw a file that does not start at line 0", n, reads.Load())
	}
	entries, err := os.ReadDir(cache)
	if err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		}
	}
	if len(dirs) != 1 || !strings.Contains(dirs[0], ".t"+strconv.Itoa(newPid)+"-") {
		t.Errorf("cache dir %s holds %v, want only the instance dir of pid %d", cache, dirs, newPid)
	}
	t.Logf("mount id %d before and after; old weed pid %d (%s) exited with status 0, new weed pid %d runs %s",
		before, oldPid, weedA, newPid, exeOf(newPid))
	t.Logf("%d lines appended and %d reads across the replacement, 0 errors; the longest gap between two appends was %v",
		len(got), reads.Load(), time.Duration(maxGapNs.Load()))
	t.Logf("cache dir after: %s", listDir(t, cache))

	if _, err := m.Unmount(&UnmountRequest{VolumeID: "vol", TargetPath: target}); err != nil {
		t.Fatalf("unmount: %v", err)
	}
	if _, err := mountIDOf(target); err == nil {
		t.Fatal("still mounted after the unmount")
	}
	if _, err := os.Stat(cache); err == nil {
		t.Errorf("the cache dir is still there after the unmount: %s", listDir(t, cache))
	}
	if _, err := os.Stat("/proc/" + strconv.Itoa(newPid)); err == nil {
		t.Errorf("weed pid %d is still there after the unmount", newPid)
	}
}

// listDir returns the names in dir, space separated.
func listDir(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err.Error()
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return strings.Join(names, " ")
}
