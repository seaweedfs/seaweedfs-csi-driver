package mountmanager

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/mount-utils"
)

// logCapture collects what a logForwarder logs.
type logCapture struct {
	mu    sync.Mutex
	lines []string
}

func (c *logCapture) logf(format string, args ...interface{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append(c.lines, fmt.Sprintf(format, args...))
}

func (c *logCapture) get() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.lines...)
}

func capturedForwarder(stream string) (*logForwarder, *logCapture) {
	c := &logCapture{}
	f := newLogForwarder("vol", stream)
	f.logf = c.logf
	return f, c
}

func checkLines(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d lines, want %d: %q", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("line %d: got %q, want %q", i, got[i], want[i])
		}
	}
}

func TestLogForwarderSplitsLines(t *testing.T) {
	f, c := capturedForwarder("stderr")
	for _, s := range []string{"a\nb", "c\r\n", "", "\n", "d"} {
		if n, err := f.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", s, n, err)
		}
	}
	f.flush()
	f.flush() // nothing left to log
	checkLines(t, c.get(), []string{"[vol] stderr: a", "[vol] stderr: bc", "[vol] stderr: ", "[vol] stderr: d"})
}

func longLineLog(line string) string {
	if len(line) <= logLineHead+logLineTail {
		return "[vol] stderr: " + line
	}
	return fmt.Sprintf("[vol] stderr: %s ...[%d bytes not logged]... %s",
		line[:logLineHead], len(line)-logLineHead-logLineTail, line[len(line)-logLineTail:])
}

// A line over the cap keeps its head and tail (where glog puts a fatal error),
// whatever pieces it arrives in, and the lines after it are logged as usual.
func TestLogForwarderKeepsHeadAndTailOfLongLines(t *testing.T) {
	cases := []string{
		strings.Repeat("a", logLineHead+logLineTail),   // exactly at the cap: whole
		strings.Repeat("b", logLineHead+logLineTail+1), // one byte over
		"F1130 filer_pb_tail.go:127 process " + strings.Repeat("c", 300<<10) + ": metadata cache is shut down",
	}
	for _, piece := range []int{1 << 20, 32 << 10, 7777, 1000} {
		f, c := capturedForwarder("stderr")
		var data []byte
		var want []string
		for _, line := range cases {
			data = append(data, line+"\n"...)
			want = append(want, longLineLog(line))
		}
		data = append(data, "next\n"...)
		want = append(want, "[vol] stderr: next")
		for len(data) > 0 {
			k := piece
			if k > len(data) {
				k = len(data)
			}
			if n, err := f.Write(data[:k]); n != k || err != nil {
				t.Fatalf("Write = %d, %v", n, err)
			}
			data = data[k:]
		}
		got := c.get()
		if len(got) != len(want) {
			t.Fatalf("pieces of %d: got %d lines, want %d", piece, len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("pieces of %d, line %d: got %d bytes ending %q, want %d bytes ending %q",
					piece, i, len(got[i]), got[i][len(got[i])-40:], len(want[i]), want[i][len(want[i])-40:])
			}
		}
		if !strings.HasSuffix(got[2], ": metadata cache is shut down") {
			t.Fatalf("the end of the long fatal line is lost: %q", got[2][len(got[2])-60:])
		}
	}
}

// runWeedCommand runs a shell script through newWeedCommand, as
// startWeedMountProcess and weedMountProcess.wait do, and returns what it logged.
func runWeedCommand(t *testing.T, script string, timeout time.Duration) (stdout, stderr []string, took time.Duration, err error) {
	t.Helper()
	cmd, output := newWeedCommand("sh", []string{"-c", script}, "vol")
	outCap, errCap := &logCapture{}, &logCapture{}
	output[0].logf, output[1].logf = outCap.logf, errCap.logf
	start := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	select {
	case err = <-waited:
	case <-time.After(timeout):
		_ = cmd.Process.Kill()
		t.Fatalf("the process did not finish within %v: blocked on its output? stdout has %d lines",
			timeout, len(outCap.get()))
	}
	took = time.Since(start)
	for _, f := range output {
		f.flush()
	}
	return outCap.get(), errCap.get(), took, err
}

// A weed that prints a line over 64 KiB and then much more must neither block
// nor lose what follows (a bufio.Scanner stops reading at such a line, and the
// process then blocks on the full pipe).
func TestWeedOutputNeverBlocksTheProcess(t *testing.T) {
	script := `head -c 200000 /dev/zero | tr '\0' x; echo
i=0; while [ $i -lt 20000 ]; do echo "line $i"; i=$((i+1)); done
head -c 300000 /dev/zero | tr '\0' y >&2; echo ': the end' >&2
printf 'last line without a newline'
exit 3`
	stdout, stderr, _, err := runWeedCommand(t, script, 60*time.Second)
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
		t.Fatalf("Wait = %v, want exit status 3", err)
	}
	want := []string{longLineLog(strings.Repeat("x", 200000))[len("[vol] stderr: "):]}
	for i := 0; i < 20000; i++ {
		want = append(want, fmt.Sprintf("line %d", i))
	}
	want = append(want, "last line without a newline")
	for i := range want {
		want[i] = "[vol] stdout: " + want[i]
	}
	checkLines(t, stdout, want)
	checkLines(t, stderr, []string{longLineLog(strings.Repeat("y", 300000) + ": the end")})
}

// The last lines a dying weed prints (its fatal message) are logged once Wait
// returns (Wait closes StdoutPipe and StderrPipe when the process exits, which
// can drop what is still in them).
func TestWeedFinalOutputIsLoggedBeforeWaitReturns(t *testing.T) {
	script := `i=0; while [ $i -lt 5000 ]; do echo "line $i"; echo "warn $i" >&2; i=$((i+1)); done
echo "F1130 fatal: the last words" >&2
exit 255`
	for round := 0; round < 20; round++ {
		stdout, stderr, _, err := runWeedCommand(t, script, 60*time.Second)
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 255 {
			t.Fatalf("round %d: Wait = %v, want exit status 255", round, err)
		}
		if len(stdout) != 5000 || len(stderr) != 5001 {
			t.Fatalf("round %d: got %d stdout and %d stderr lines, want 5000 and 5001", round, len(stdout), len(stderr))
		}
		if last := stderr[len(stderr)-1]; last != "[vol] stderr: F1130 fatal: the last words" {
			t.Fatalf("round %d: last stderr line %q", round, last)
		}
	}
}

// Something the process started that keeps its output open (here a background
// sleep) delays Wait by at most weedOutputWaitDelay after the process exits.
func TestWeedOutputWaitIsBounded(t *testing.T) {
	stdout, _, took, err := runWeedCommand(t, "sleep 8 & echo started; exit 0", 20*time.Second)
	if !errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("Wait = %v, want ErrWaitDelay", err)
	}
	if took < weedOutputWaitDelay || took > weedOutputWaitDelay+3*time.Second {
		t.Fatalf("Wait took %v, want about %v", took, weedOutputWaitDelay)
	}
	checkLines(t, stdout, []string{"[vol] stdout: started"})
}

// A weed that ignores SIGTERM and leaves something holding its output stops
// once Wait gives up on the output, which is weedOutputWaitDelay after the kill.
func TestStopCoversTheOutputWaitDelayAfterKill(t *testing.T) {
	t.Cleanup(withFakeMounter("", mount.NewFakeMounter(nil), func(string) error { return nil }))
	cmd, output := newWeedCommand("sh", []string{"-c", "trap '' TERM; echo ready; sleep 9 & sleep 9"}, "vol")
	outCap := &logCapture{}
	output[0].logf, output[1].logf = outCap.logf, outCap.logf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &weedMountProcess{cmd: cmd, target: t.TempDir(), output: output, exited: make(chan struct{}), done: make(chan struct{})}
	go p.wait()
	t.Cleanup(func() { <-p.done })
	for len(outCap.get()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if err := p.stop(weedQuickStopTimeout); err != nil {
		t.Fatalf("stop: %v", err)
	}
}
