//go:build linux

package driver

import (
	"context"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// recoveryLogEnv makes the test binary run one recovery and exit, so that
// TestRecoveryLogsContainerMountsItCouldNotReplace can read all it logged.
const recoveryLogEnv = "SWK_RECOVERY_LOG"

// TestRecoveryLogsContainerMountsItCouldNotReplace checks the end of a
// recovery of a dead staging mount bound at two pods. When the containers
// of both pods keep the dead mount, the recovery says how many container
// mounts still show it and does not claim success. Nor does it when the
// device of the dead mount is not known. Each recovery runs in a child
// process, whose log is read whole.
func TestRecoveryLogsContainerMountsItCouldNotReplace(t *testing.T) {
	if mode := os.Getenv(recoveryLogEnv); mode != "" {
		recoverForLog(t, mode)
		return
	}
	const success = "volume " + stagedVolumeID + " successfully recovered"
	for _, tc := range []struct {
		mode, want, notWant string
	}{
		{"replaced", success, "still show the dead mount"},
		{"unreplaced", "volume " + stagedVolumeID + " recovered on the node, but 2 container mount(s) still show the dead mount", success},
		{"unknown device", "container-side remount for volume " + stagedVolumeID + " could not run", success},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestRecoveryLogsContainerMountsItCouldNotReplace$")
			cmd.Env = append(os.Environ(), recoveryLogEnv+"="+tc.mode)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("the recovery failed: %v\n%s", err, out)
			}
			if !strings.Contains(string(out), tc.want) {
				t.Errorf("the recovery did not log %q:\n%s", tc.want, out)
			}
			if strings.Contains(string(out), tc.notWant) {
				t.Errorf("the recovery logged %q:\n%s", tc.notWant, out)
			}
		})
	}
}

// recoverForLog recovers the dead staging mount of a volume bound at two
// pods. Each pod's containers keep one dead mount if mode is "unreplaced",
// and the device of the dead mount is not known if it is "unknown device".
func recoverForLog(t *testing.T, mode string) {
	ctx := context.Background()
	endpoint, _ := startFakeMountService(t)
	stage, stateDir, _ := stagedThrough(t, endpoint)
	binds := []string{filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")}
	original := restartNodeServer(t, stateDir, endpoint, stage, &fakeMounter{})
	for _, bind := range binds {
		if _, err := original.NodePublishVolume(ctx, publishRequest(stage, bind)); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}
	ns := restartNodeServer(t, stateDir, endpoint, stage, &fakeMounter{}, binds...)
	fuseMounts := map[string]string{stage: "0:12", binds[0]: "0:12", binds[1]: "0:12"}
	if mode == "unknown device" {
		fuseMounts = nil
	}
	ns.fuseMountsFn = func() (map[string]string, error) { return maps.Clone(fuseMounts), nil }
	unreplaced := 0
	if mode == "unreplaced" {
		unreplaced = 1
	}
	originalRemount := remountInContainersFn
	remountInContainersFn = func(string, string, string, bool) int { return unreplaced }
	t.Cleanup(func() { remountInContainersFn = originalRemount })

	ns.isHealthyFn = func(path string) bool { return path != stage }
	ns.recoverVolume(stagedVolumeID)
}
