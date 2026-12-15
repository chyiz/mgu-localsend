//go:build linux

package main

import "syscall"

func setReusePort(fd int) {
	// SO_REUSEPORT on Linux x86_64/arm64 is 15.
	_ = syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, 15, 1)
}
