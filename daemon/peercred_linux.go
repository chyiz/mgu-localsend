//go:build linux

package main

import (
	"fmt"
	"net"
	"syscall"
)

func getPeerCred(conn *net.UnixConn) (uid, gid, pid int, err error) {
	rawConn, err := conn.SyscallConn()
	if err != nil {
		return -1, -1, -1, err
	}
	var ucred *syscall.Ucred
	var sockErr error
	if ctrlErr := rawConn.Control(func(fd uintptr) {
		ucred, sockErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); ctrlErr != nil {
		return -1, -1, -1, ctrlErr
	}
	if sockErr != nil {
		return -1, -1, -1, fmt.Errorf("SO_PEERCRED: %w", sockErr)
	}
	return int(ucred.Uid), int(ucred.Gid), int(ucred.Pid), nil
}
