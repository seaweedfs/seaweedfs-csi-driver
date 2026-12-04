//go:build linux

package mountmanager

import (
	"errors"
	"net"
	"syscall"
	"time"
)

// handoverListenerPid connects to the handover socket and returns the pid of
// the process that listens on it, as seen from this pid namespace (0 for a
// process in another one). The connection is closed without a word, which a
// weed mount takes for a probe.
func handoverListenerPid(socket string) (int, error) {
	conn, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return 0, errors.New("not a unix connection")
	}
	raw, err := unixConn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	return int(cred.Pid), nil
}
