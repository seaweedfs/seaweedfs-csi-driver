//go:build !linux

package driver

// remountInContainers is a no-op on non-Linux platforms.
// Container mount namespace manipulation requires Linux-specific
// setns(2) and /proc filesystem support.
func remountInContainers(publishPath, stagingPath, oldDevice string, readOnly bool) int { return 0 }

func currentFuseMounts() (map[string]string, error) {
	return nil, nil
}
