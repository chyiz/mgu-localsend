//go:build !linux

package main

import (
	"net"
	"os"
)

func getPeerCred(_ *net.UnixConn) (uid, gid, pid int, err error) {
	// On macOS/desktop tests, local clients run as the current user.
	return os.Getuid(), os.Getgid(), os.Getpid(), nil
}

func readPeerGroups(_ *net.UnixConn, _ int, primaryGID int) []int {
	if primaryGID >= 0 {
		return []int{primaryGID}
	}
	return nil
}

func readPosixACLFile(_ *os.File) ([]posixACLEntry, bool) {
	return nil, false
}

func readPosixACLPath(_ string) ([]posixACLEntry, bool) {
	return nil, false
}
