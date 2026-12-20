//go:build linux

package main

import (
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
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

// readPeerGroups retrieves the peer's supplementary GIDs via kernel SO_PEERGROUPS on the
// Unix socket (avoiding /proc PID-reuse races), falling back to /proc/<pid>/status only when
// SO_PEERGROUPS is unsupported. Always includes primaryGID when >= 0.
func readPeerGroups(conn *net.UnixConn, pid, primaryGID int) []int {
	seen := map[int]struct{}{}
	out := make([]int, 0, 8)
	addGroup := func(g int) {
		if g < 0 {
			return
		}
		if _, ok := seen[g]; !ok {
			seen[g] = struct{}{}
			out = append(out, g)
		}
	}
	addGroup(primaryGID)

	if conn != nil {
		if gids, ok := getPeerGroupsSockopt(conn); ok {
			for _, g := range gids {
				addGroup(g)
			}
			return out
		}
	}
	if pid <= 0 {
		return out
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(line, "Groups:") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "Groups:"))
		for _, f := range fields {
			if g, err := strconv.Atoi(f); err == nil {
				addGroup(g)
			}
		}
		break
	}
	return out
}

func getPeerGroupsSockopt(conn *net.UnixConn) ([]int, bool) {
	rawConn, err := conn.SyscallConn()
	if err != nil {
		return nil, false
	}
	var groups []int
	var supported bool
	_ = rawConn.Control(func(fd uintptr) {
		buf := make([]uint32, 64)
		for attempt := 0; attempt < 2; attempt++ {
			optLen := uint32(len(buf) * 4)
			_, _, errno := syscall.Syscall6(
				syscall.SYS_GETSOCKOPT,
				fd,
				syscall.SOL_SOCKET,
				unix.SO_PEERGROUPS,
				uintptr(unsafe.Pointer(&buf[0])),
				uintptr(unsafe.Pointer(&optLen)),
				0,
			)
			if errno == syscall.ERANGE && attempt == 0 && optLen > 0 && optLen <= 65536 {
				buf = make([]uint32, (optLen+3)/4)
				continue
			}
			if errno != 0 {
				return
			}
			count := int(optLen / 4)
			if count > len(buf) {
				count = len(buf)
			}
			groups = make([]int, 0, count)
			for i := 0; i < count; i++ {
				groups = append(groups, int(buf[i]))
			}
			supported = true
			return
		}
	})
	return groups, supported
}

func parsePosixACLXattr(buf []byte, n int) ([]posixACLEntry, bool) {
	if n < 4 {
		return nil, false
	}
	ver := binary.LittleEndian.Uint32(buf[0:4])
	if ver != 2 {
		return nil, false
	}
	rem := n - 4
	if rem <= 0 || rem%8 != 0 {
		return nil, false
	}
	count := rem / 8
	entries := make([]posixACLEntry, 0, count)
	for i := 0; i < count; i++ {
		off := 4 + i*8
		entries = append(entries, posixACLEntry{
			Tag:  binary.LittleEndian.Uint16(buf[off : off+2]),
			Perm: binary.LittleEndian.Uint16(buf[off+2 : off+4]),
			ID:   binary.LittleEndian.Uint32(buf[off+4 : off+8]),
		})
	}
	return entries, len(entries) > 0
}

// readPosixACLFile parses Linux's system.posix_acl_access xattr (POSIX_ACL_XATTR_VERSION == 2)
// directly from an open file descriptor via fgetxattr(2), avoiding path-based races.
func readPosixACLFile(f *os.File) ([]posixACLEntry, bool) {
	if f == nil {
		return nil, false
	}
	fd := int(f.Fd())
	buf := make([]byte, 512)
	n, err := unix.Fgetxattr(fd, "system.posix_acl_access", buf)
	if err == unix.ERANGE {
		sz, err2 := unix.Fgetxattr(fd, "system.posix_acl_access", nil)
		if err2 != nil || sz <= 4 || sz > 65536 {
			return nil, false
		}
		buf = make([]byte, sz)
		n, err = unix.Fgetxattr(fd, "system.posix_acl_access", buf)
	}
	if err != nil {
		return nil, false
	}
	return parsePosixACLXattr(buf, n)
}

// readPosixACLPath parses Linux's system.posix_acl_access xattr for trusted ancestor directories.
func readPosixACLPath(path string) ([]posixACLEntry, bool) {
	buf := make([]byte, 512)
	n, err := syscall.Getxattr(path, "system.posix_acl_access", buf)
	if err == syscall.ERANGE {
		sz, err2 := syscall.Getxattr(path, "system.posix_acl_access", nil)
		if err2 != nil || sz <= 4 || sz > 65536 {
			return nil, false
		}
		buf = make([]byte, sz)
		n, err = syscall.Getxattr(path, "system.posix_acl_access", buf)
	}
	if err != nil {
		return nil, false
	}
	return parsePosixACLXattr(buf, n)
}
