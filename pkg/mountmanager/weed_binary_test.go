//go:build linux

package mountmanager

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

var (
	weedCopiesOnce sync.Once
	weedCopiesDir  string
)

// weedCopy returns the path of the n-th copy of the test binary. A copy is a
// file of its own, which os.SameFile tells from the other copies; a hard link
// would be the same file. The copies are made once and run as the fake weed,
// whose mode the environment names.
func weedCopy(t *testing.T, n string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	weedCopiesOnce.Do(func() {
		// Resolved, as the code under test resolves the paths it records.
		if weedCopiesDir, err = os.MkdirTemp("", "wc"); err == nil {
			weedCopiesDir, err = filepath.EvalSymlinks(weedCopiesDir)
		}
	})
	if err != nil || weedCopiesDir == "" {
		t.Fatalf("creating the directory for the weed copies: %v", err)
	}
	dst := filepath.Join(weedCopiesDir, n)
	if _, err := os.Stat(dst); err == nil {
		return dst
	}
	in, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	// Written under another name and renamed, so that a copy that failed
	// half way is never taken for a complete one.
	out, err := os.CreateTemp(weedCopiesDir, n+".tmp")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(out.Name())
	_, err = io.Copy(out, in)
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Chmod(out.Name(), 0o755)
	}
	if err == nil {
		err = os.Rename(out.Name(), dst)
	}
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

func removeWeedCopies() {
	if weedCopiesDir != "" {
		os.RemoveAll(weedCopiesDir)
	}
}

// pointLink makes the symlink at link name target, by renaming a new link over
// it, as an operator is told to do.
func pointLink(t *testing.T, link, target string) {
	t.Helper()
	tmp := link + ".new"
	os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, link); err != nil {
		t.Fatal(err)
	}
}

// A weed mount runs the file that its command names after symlinks, under the
// name that was configured, and the process records that file.
func TestSpawnRunsTheResolvedFileUnderTheConfiguredName(t *testing.T) {
	t.Setenv(fakeWeedModeEnv, "hang")
	copyA := weedCopy(t, "a")
	link := filepath.Join(t.TempDir(), "weed")
	pointLink(t, link, copyA)

	p, err := spawnWeedMount(link, "", []string{"mount"}, t.TempDir(), "vol", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		p.takingOver.Store(true) // wait() leaves the target alone
		p.stop(weedQuickStopTimeout)
	}()

	if p.binary != copyA {
		t.Errorf("recorded binary %q, want %q", p.binary, copyA)
	}
	if p.cmd.Args[0] != link {
		t.Errorf("Args[0] = %q, want the configured %q", p.cmd.Args[0], link)
	}
	exe, err := os.Readlink("/proc/" + strconv.Itoa(p.cmd.Process.Pid) + "/exe")
	if err != nil || exe != copyA {
		t.Errorf("the process runs %q (%v), want %q", exe, err, copyA)
	}
	want, _ := os.Stat(copyA)
	if !os.SameFile(want, p.binaryInfo) {
		t.Error("the recorded file info is not that of the executed file")
	}
	// Pointing the link elsewhere does not change what the process recorded.
	pointLink(t, link, weedCopy(t, "b"))
	if p.binary != copyA {
		t.Errorf("recorded binary changed to %q", p.binary)
	}
}

// A bare name is looked up in PATH, as exec does.
func TestSpawnResolvesABareNameThroughPath(t *testing.T) {
	t.Setenv(fakeWeedModeEnv, "hang")
	copyA := weedCopy(t, "a")
	dir := t.TempDir()
	pointLink(t, filepath.Join(dir, "weedx"), copyA)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	p, err := spawnWeedMount("weedx", "", []string{"mount"}, t.TempDir(), "vol", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		p.takingOver.Store(true)
		p.stop(weedQuickStopTimeout)
	}()
	if p.binary != copyA || p.cmd.Args[0] != "weedx" {
		t.Errorf("binary %q, Args[0] %q; want %q and weedx", p.binary, p.cmd.Args[0], copyA)
	}
}

// A relative path runs the file it names from the working directory, not a
// file of the same name that PATH finds.
func TestSpawnRunsARelativePathFromTheWorkingDirectory(t *testing.T) {
	t.Setenv(fakeWeedModeEnv, "hang")
	copyA := weedCopy(t, "a")
	dir := t.TempDir()
	// A file, not a link: a link to an absolute path resolves to that path.
	if err := os.Link(copyA, filepath.Join(dir, "weed")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv("PATH", t.TempDir())

	p, err := spawnWeedMount("./weed", "", []string{"mount"}, t.TempDir(), "vol", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		p.takingOver.Store(true)
		p.stop(weedQuickStopTimeout)
	}()
	ran, errRan := os.Stat(p.binary)
	want, errWant := os.Stat(copyA)
	if !filepath.IsAbs(p.binary) || errRan != nil || errWant != nil || !os.SameFile(ran, want) || p.cmd.Args[0] != "./weed" {
		t.Errorf("binary %q, Args[0] %q; want an absolute path of %s and ./weed", p.binary, p.cmd.Args[0], copyA)
	}
}

// A binary that cannot be resolved fails the start.
func TestSpawnFailsWhenTheBinaryCannotBeResolved(t *testing.T) {
	dir := t.TempDir()
	dangling := filepath.Join(dir, "weed")
	if err := os.Symlink(filepath.Join(dir, "gone"), dangling); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{dangling, "weed-that-does-not-exist"} {
		p, err := spawnWeedMount(command, "", []string{"mount"}, t.TempDir(), "vol", "", false)
		if err == nil || !strings.Contains(err.Error(), "starting weed mount") {
			t.Errorf("spawn of %q = %v, %v; want a start error", command, p, err)
		}
	}
}

// List names the binary of each mount's process, and the one a new mount
// would run; it names none for a binary that cannot be found.
func TestListNamesTheWeedBinaries(t *testing.T) {
	t.Setenv(fakeWeedModeEnv, "hang")
	copyA := weedCopy(t, "a")
	link := filepath.Join(t.TempDir(), "weed")
	pointLink(t, link, copyA)
	p, err := spawnWeedMount(link, "", []string{"mount"}, t.TempDir(), "vol", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		p.takingOver.Store(true)
		p.stop(weedQuickStopTimeout)
	}()
	m := &Manager{weedBinary: link, mounts: map[string]*mountEntry{"/a": {volumeID: "v1", process: p}}}

	pointLink(t, link, weedCopy(t, "b"))
	list, err := m.List(&ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Mounts) != 1 || list.Mounts[0].WeedBinary != copyA {
		t.Errorf("mounts %+v, want the binary %q", list.Mounts, copyA)
	}
	if want := weedCopy(t, "b"); list.WeedBinary != want {
		t.Errorf("the binary of a new mount is %q, want %q", list.WeedBinary, want)
	}

	m.weedBinary = filepath.Join(t.TempDir(), "gone")
	if list, err = m.List(&ListRequest{}); err != nil || list.WeedBinary != "" {
		t.Errorf("list with a missing binary: %+v, %v; want no binary", list, err)
	}
}
