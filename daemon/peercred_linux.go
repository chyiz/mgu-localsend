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

// readPeerGroups reads the caller process's supplementary GIDs from /proc/<pid>/status
// (always including primaryGID) so POSIX DAC & ACL read checks match kernel enforcement.
func readPeerGroups(pid, primaryGID int) []int {
	seen := map[int]struct{}{}
	out := make([]int, 0, 8)
	if primaryGID >= 0 {
		seen[primaryGID] = struct{}{}
		out = append(out, primaryGID)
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
			if g, err := strconv.Atoi(f); err == nil && g >= 0 {
				if _, ok := seen[g]; !ok {
					seen[g] = struct{}{}
					out = append(out, g)
				}
			}
		}
		break
	}
	return out
}

// readPosixACL parses Linux's system.posix_acl_access xattr (POSIX_ACL_XATTR_VERSION == 2)
// if present on path. Returns (nil, false) when the filesystem entry uses standard mode bits only.
func readPosixACL(path string) ([]posixACLEntry, bool) {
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
	if err != nil || n < 4 {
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
