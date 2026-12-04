//go:build !linux

package mountmanager

import "errors"

func handoverListenerPid(socket string) (int, error) {
	return 0, errors.New("mount takeover needs Linux")
}
