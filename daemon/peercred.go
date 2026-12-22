package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

var errFileNotFound = errors.New("file not found")

const (
	aclTagUserObj  uint16 = 0x01
	aclTagUser     uint16 = 0x02
	aclTagGroupObj uint16 = 0x04
	aclTagGroup    uint16 = 0x08
	aclTagMask     uint16 = 0x10
	aclTagOther    uint16 = 0x20
)

type posixACLEntry struct {
	Tag  uint16
	Perm uint16
	ID   uint32
}

var defaultSharedRoots = []string{
	"/var/opt/hdshare",
	"/mnt/share",
}

var deniedSharedPrefixes = []string{
	"/proc",
	"/sys",
	"/dev",
	"/etc",
	"/root",
	"/boot",
	"/run",
}

// PeerIdentity describes the local OAP app (or root process) connected over the Unix socket.
type PeerIdentity struct {
	UID    int
	GID    int
	Groups []int
	PID    int
	AppID  string
}

// PeerResolver resolves Unix socket peer credentials and enforces file access sandboxing.
type PeerResolver struct {
	OAPRoot       string   // default /var/opt/public/oap
	MainAppUID    int      // default 12201
	USBRoot       string   // default /media
	DaemonDataDir string   // default /var/opt/mgu-localsend (always denied to non-root peers)
	SharedRoots   []string // default ["/var/opt/hdshare", "/mnt/share"] (requires POSIX DAC/ACL read check)
	getPeerCredFn func(*net.UnixConn) (int, int, int, error)
}

// Identify reads kernel peer credentials from a UnixConn and maps UID -> OAP AppID.
func (r *PeerResolver) Identify(conn *net.UnixConn) (PeerIdentity, error) {
	fn := r.getPeerCredFn
	if fn == nil {
		fn = getPeerCred
	}
	uid, gid, pid, err := fn(conn)
	if err != nil {
		return PeerIdentity{}, fmt.Errorf("read peer credentials: %w", err)
	}
	p := PeerIdentity{
		UID:    uid,
		GID:    gid,
		Groups: readPeerGroups(conn, pid, gid),
		PID:    pid,
	}
	if uid == 0 {
		p.AppID = "root"
		return p, nil
	}
	p.AppID = r.lookupAppID(uid)
	if p.AppID == "" {
		p.AppID = fmt.Sprintf("uid_%d", uid)
	}
	return p, nil
}

// lookupAppID scans MainApp's app registry (/var/opt/public/oap/oap_12201/data/apps/*.json)
// and uids.txt fallback to resolve numeric UID -> OAP app ID.
func (r *PeerResolver) lookupAppID(uid int) string {
	oapRoot := r.OAPRoot
	if oapRoot == "" {
		oapRoot = "/var/opt/public/oap"
	}
	mgrUID := r.MainAppUID
	if mgrUID <= 0 {
		mgrUID = DefaultMainAppUID
	}
	appsDir := filepath.Join(oapRoot, fmt.Sprintf("oap_%d", mgrUID), "data", "apps")
	entries, err := os.ReadDir(appsDir)
	if err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(appsDir, e.Name()))
			if err != nil {
				continue
			}
			var doc struct {
				UserID int    `json:"userId"`
				AppID  string `json:"appId"`
			}
			if json.Unmarshal(raw, &doc) == nil && doc.UserID == uid {
				if doc.AppID != "" {
					return doc.AppID
				}
				return strings.TrimSuffix(e.Name(), ".json")
			}
		}
	}
	// Fallback: security/uids.txt lines formatted as "<uid>=<appId>"
	uidsFile := filepath.Join(oapRoot, fmt.Sprintf("oap_%d", mgrUID), "security", "uids.txt")
	if raw, err := os.ReadFile(uidsFile); err == nil {
		prefix := strconv.Itoa(uid) + "="
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, prefix) {
				if name := strings.TrimSpace(strings.TrimPrefix(line, prefix)); name != "" {
					return name
				}
			}
		}
	}
	return ""
}

// AppDataDir returns the private data directory for a given OAP UID.
func (r *PeerResolver) AppDataDir(uid int) string {
	oapRoot := r.OAPRoot
	if oapRoot == "" {
		oapRoot = "/var/opt/public/oap"
	}
	return filepath.Join(oapRoot, fmt.Sprintf("oap_%d", uid), "data")
}

// OpenReadableFile opens and validates requestedPath ONCE under os.Root confinement so the
// returned *os.File pins the validated inode across hashing and upload (eliminating TOCTOU
// symlink-swap races). Caller owns closing the returned *os.File on success.
// Rules:
//  1. Must be a regular file (never devices, FIFOs, or directories).
//  2. Allowed locations:
//     - If peer.UID == 0 (root / diagnostics): any regular file.
//     - Inside `/var/opt/public/oap/oap_<peer.UID>/data/` via os.OpenRoot.
//     - Under `/tmp` or `/dev/shm` via os.OpenRoot ONLY when f.Stat().Uid == peer.UID.
//     - Under USB root (`/media/<label>/...`) via os.OpenRoot when allowUSB is true.
//     - Under SharedRoots (default `/var/opt/hdshare`, `/mnt/share`) via os.OpenRoot ONLY
//     when the calling peer's kernel UID/GID/supplementary groups hold POSIX DAC/ACL
//     traverse (+x) on every ancestor directory fd and read (+r) on the opened file fd.
func (r *PeerResolver) OpenReadableFile(peer PeerIdentity, requestedPath string, allowUSB bool) (*os.File, string, os.FileInfo, error) {
	if strings.TrimSpace(requestedPath) == "" || strings.ContainsRune(requestedPath, '\x00') {
		return nil, "", nil, fmt.Errorf("empty file path")
	}
	abs, err := filepath.Abs(requestedPath)
	if err != nil {
		return nil, "", nil, fmt.Errorf("invalid path: %w", err)
	}

	if peer.UID == 0 {
		f, err := os.Open(abs)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, "", nil, fmt.Errorf("%w: %v", errFileNotFound, err)
			}
			return nil, "", nil, fmt.Errorf("open file: %w", err)
		}
		info, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, "", nil, fmt.Errorf("stat file: %w", err)
		}
		if !info.Mode().IsRegular() {
			_ = f.Close()
			return nil, "", nil, fmt.Errorf("not a regular file")
		}
		return f, abs, info, nil
	}

	if peer.UID < 0 {
		return nil, "", nil, fmt.Errorf("permission denied: unknown peer uid")
	}

	// Check 1: caller's own OAP data dir (confined via os.Root)
	if f, canon, info, matched, err := openWithinRoot(r.AppDataDir(peer.UID), abs); matched {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				dlog.Warnf("OpenReadableFile missing in app sandbox for app=%s uid=%d path=%q: %v", peer.AppID, peer.UID, abs, err)
				return nil, "", nil, fmt.Errorf("%w: %v", errFileNotFound, err)
			}
			dlog.Warnf("OpenReadableFile denied in app sandbox for app=%s uid=%d path=%q: %v", peer.AppID, peer.UID, abs, err)
			return nil, "", nil, err
		}
		return f, canon, info, nil
	}

	// Check 2: file in /tmp or /dev/shm owned by caller's UID (verified via f.Stat() on open fd)
	for _, tmpRoot := range []string{"/tmp", "/dev/shm"} {
		if f, canon, info, matched, err := openWithinRoot(tmpRoot, abs); matched {
			if err != nil {
				dlog.Warnf("OpenReadableFile denied in tmp sandbox for app=%s uid=%d path=%q: %v", peer.AppID, peer.UID, abs, err)
				return nil, "", nil, err
			}
			if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) == peer.UID {
				return f, canon, info, nil
			}
			_ = f.Close()
			// Fall through only if path is also inside a SharedRoot (e.g. unit tests under /tmp);
			// otherwise deny outside sandbox below.
			break
		}
	}

	// Check 3: USB drive under USBRoot (read-only, confined via os.Root)
	usbRoot := r.USBRoot
	if usbRoot == "" {
		usbRoot = "/media"
	}
	if allowUSB {
		if f, canon, info, matched, err := openWithinRoot(usbRoot, abs); matched {
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					dlog.Warnf("OpenReadableFile missing in USB sandbox for app=%s uid=%d path=%q: %v", peer.AppID, peer.UID, abs, err)
					return nil, "", nil, fmt.Errorf("%w: %v", errFileNotFound, err)
				}
				dlog.Warnf("OpenReadableFile denied in USB sandbox for app=%s uid=%d path=%q: %v", peer.AppID, peer.UID, abs, err)
				return nil, "", nil, err
			}
			return f, canon, info, nil
		}
	}

	// Check 4: shared head-unit media roots (e.g. /var/opt/hdshare, /mnt/share) guarded by
	// os.Root confinement + strict POSIX DAC/ACL traverse & read checks on opened fds.
	if f, canon, info, matched, err := r.openInSharedRoots(peer, abs, usbRoot, allowUSB); matched {
		if err != nil {
			dlog.Warnf("OpenReadableFile denied shared read for app=%s uid=%d path=%q: %v", peer.AppID, peer.UID, abs, err)
			return nil, "", nil, fmt.Errorf("permission denied: file not readable by app")
		}
		return f, canon, info, nil
	}

	dlog.Warnf("OpenReadableFile denied outside sandbox for app=%s uid=%d path=%q", peer.AppID, peer.UID, abs)
	return nil, "", nil, fmt.Errorf("permission denied: file outside app sandbox")
}

// ValidateReadableFile verifies requestedPath is readable by peer without keeping the fd open.
func (r *PeerResolver) ValidateReadableFile(peer PeerIdentity, requestedPath string, allowUSB bool) (string, os.FileInfo, error) {
	f, canon, info, err := r.OpenReadableFile(peer, requestedPath, allowUSB)
	if err != nil {
		return "", nil, err
	}
	_ = f.Close()
	return canon, info, nil
}

// relWithinRoot returns (realRoot, slashRel, true) when abs lies syntactically inside rootDir
// (or its OS-resolved symlink root, e.g. /var -> /private/var on macOS).
func relWithinRoot(rootDir, abs string) (string, string, bool) {
	if rootDir == "" {
		return "", "", false
	}
	cleanRoot := filepath.Clean(rootDir)
	realRoot := cleanRoot
	if rr, err := filepath.EvalSymlinks(cleanRoot); err == nil {
		realRoot = rr
	}
	for _, base := range []string{cleanRoot, realRoot} {
		rel, err := filepath.Rel(base, abs)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			continue
		}
		return realRoot, filepath.ToSlash(rel), true
	}
	return "", "", false
}

// openWithinRoot checks whether abs falls under rootDir, opens it strictly via os.OpenRoot,
// and verifies via f.Stat() that the opened target is a regular file.
func openWithinRoot(rootDir, abs string) (*os.File, string, os.FileInfo, bool, error) {
	realRoot, rel, ok := relWithinRoot(rootDir, abs)
	if !ok {
		return nil, "", nil, false, nil
	}
	root, err := os.OpenRoot(realRoot)
	if err != nil {
		return nil, "", nil, true, fmt.Errorf("permission denied: sandbox root unavailable")
	}
	defer root.Close()

	f, err := root.Open(rel)
	if err != nil {
		return nil, "", nil, true, fmt.Errorf("permission denied: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, "", nil, true, fmt.Errorf("stat file: %w", err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, "", nil, true, fmt.Errorf("not a regular file")
	}
	return f, filepath.Join(realRoot, filepath.FromSlash(rel)), info, true, nil
}

func (r *PeerResolver) openInSharedRoots(peer PeerIdentity, abs, usbRoot string, allowUSB bool) (*os.File, string, os.FileInfo, bool, error) {
	roots := r.SharedRoots
	if roots == nil {
		roots = defaultSharedRoots
	}
	groups := peerGroupSet(peer)

	for _, sharedRoot := range roots {
		realRoot, rel, ok := relWithinRoot(sharedRoot, abs)
		if !ok {
			continue
		}
		canon := filepath.Join(realRoot, filepath.FromSlash(rel))
		if r.isDeniedSharedTarget(realRoot, usbRoot, allowUSB) || r.isDeniedSharedTarget(canon, usbRoot, allowUSB) {
			return nil, "", nil, false, nil
		}

		// Verify ancestor traverse (+x) from "/" down to realRoot using opened directory fds.
		if okPerm, why := checkAncestorsTraversable(realRoot, peer.UID, groups); !okPerm {
			return nil, "", nil, true, fmt.Errorf("%s", why)
		}

		root, err := os.OpenRoot(realRoot)
		if err != nil {
			return nil, "", nil, true, fmt.Errorf("open shared root: %w", err)
		}

		// Walk every segment inside shared root: reject symlinks and check +x on each directory fd.
		segs := strings.Split(rel, "/")
		cur := ""
		var walkErr error
		for i, seg := range segs {
			if cur == "" {
				cur = seg
			} else {
				cur = cur + "/" + seg
			}
			linfo, lerr := root.Lstat(cur)
			if lerr != nil {
				walkErr = fmt.Errorf("stat %q: %w", cur, lerr)
				break
			}
			if linfo.Mode()&os.ModeSymlink != 0 {
				walkErr = fmt.Errorf("symlinks not allowed in shared root (%q)", cur)
				break
			}
			if i < len(segs)-1 {
				df, oerr := root.Open(cur)
				if oerr != nil {
					walkErr = fmt.Errorf("open dir %q: %w", cur, oerr)
					break
				}
				okDir, why := checkFilePerm(df, peer.UID, groups, 0x1)
				_ = df.Close()
				if !okDir {
					walkErr = fmt.Errorf("dir %q not traversable (%s)", filepath.Join(realRoot, filepath.FromSlash(cur)), why)
					break
				}
			}
		}
		if walkErr != nil {
			_ = root.Close()
			return nil, "", nil, true, walkErr
		}

		f, err := root.Open(rel)
		_ = root.Close()
		if err != nil {
			return nil, "", nil, true, fmt.Errorf("open file: %w", err)
		}
		info, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, "", nil, true, fmt.Errorf("stat file: %w", err)
		}
		if !info.Mode().IsRegular() {
			_ = f.Close()
			return nil, "", nil, true, fmt.Errorf("not a regular file")
		}
		if okRead, why := checkFilePerm(f, peer.UID, groups, 0x4); !okRead {
			_ = f.Close()
			return nil, "", nil, true, fmt.Errorf("file %q not readable (%s)", canon, why)
		}
		return f, canon, info, true, nil
	}
	return nil, "", nil, false, nil
}

func (r *PeerResolver) isDeniedSharedTarget(realPath, usbRoot string, allowUSB bool) bool {
	oapRoot := r.OAPRoot
	if oapRoot == "" {
		oapRoot = "/var/opt/public/oap"
	}
	if withinResolved(realPath, oapRoot) {
		return true
	}
	daemonDir := r.DaemonDataDir
	if daemonDir == "" {
		daemonDir = "/var/opt/mgu-localsend"
	}
	if withinResolved(realPath, daemonDir) {
		return true
	}
	if !allowUSB && withinResolved(realPath, usbRoot) {
		return true
	}
	for _, p := range deniedSharedPrefixes {
		if withinResolved(realPath, p) {
			return true
		}
	}
	return false
}

func withinResolved(realPath, dir string) bool {
	if realDir, err := filepath.EvalSymlinks(dir); err == nil {
		if pathWithinDir(realPath, realDir) || filepath.Clean(realPath) == filepath.Clean(realDir) {
			return true
		}
	}
	return pathWithinDir(realPath, dir) || filepath.Clean(realPath) == filepath.Clean(dir)
}

func peerGroupSet(peer PeerIdentity) map[int]struct{} {
	set := make(map[int]struct{}, len(peer.Groups)+1)
	if peer.GID >= 0 {
		set[peer.GID] = struct{}{}
	}
	for _, g := range peer.Groups {
		if g >= 0 {
			set[g] = struct{}{}
		}
	}
	return set
}

// checkAncestorsTraversable checks POSIX DAC/ACL execute (+x) permission on every system
// ancestor directory from "/" down to dir inclusive.
func checkAncestorsTraversable(dir string, uid int, groups map[int]struct{}) (bool, string) {
	var dirs []string
	cur := filepath.Clean(dir)
	for {
		dirs = append(dirs, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		info, err := os.Stat(dirs[i])
		if err != nil {
			return false, fmt.Sprintf("dir %q stat failed (%v)", dirs[i], err)
		}
		entries, hasACL := readPosixACLPath(dirs[i])
		if ok, why := evalInfoPerm(info, entries, hasACL, uid, groups, 0x1); !ok {
			return false, fmt.Sprintf("dir %q not traversable (%s)", dirs[i], why)
		}
	}
	return true, ""
}

func checkFilePerm(f *os.File, uid int, groups map[int]struct{}, wantBit uint16) (bool, string) {
	info, err := f.Stat()
	if err != nil {
		return false, err.Error()
	}
	entries, hasACL := readPosixACLFile(f)
	return evalInfoPerm(info, entries, hasACL, uid, groups, wantBit)
}

func evalInfoPerm(info os.FileInfo, entries []posixACLEntry, hasACL bool, uid int, groups map[int]struct{}, wantBit uint16) (bool, string) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false, "missing stat_t"
	}
	fileUID := int(st.Uid)
	fileGID := int(st.Gid)
	mode := uint16(st.Mode & 0o777)

	if hasACL {
		if evalPosixACL(entries, fileUID, fileGID, uid, groups, wantBit) {
			return true, ""
		}
		return false, fmt.Sprintf("acl denied uid=%d owner=%d:%d mode=%04o", uid, fileUID, fileGID, mode)
	}

	if uid == fileUID {
		if ((mode >> 6) & wantBit) != 0 {
			return true, ""
		}
		return false, fmt.Sprintf("owner bits denied uid=%d mode=%04o", uid, mode)
	}
	if _, inGroup := groups[fileGID]; inGroup {
		if ((mode >> 3) & wantBit) != 0 {
			return true, ""
		}
		return false, fmt.Sprintf("group bits denied uid=%d gid=%d mode=%04o", uid, fileGID, mode)
	}
	if (mode & wantBit) != 0 {
		return true, ""
	}
	return false, fmt.Sprintf("other bits denied uid=%d owner=%d:%d mode=%04o", uid, fileUID, fileGID, mode)
}

// evalPosixACL implements the exact Linux kernel posix_acl_permission() evaluation order.
func evalPosixACL(entries []posixACLEntry, fileUID, fileGID, peerUID int, groups map[int]struct{}, wantBit uint16) bool {
	mask := uint16(0x7)
	hasMask := false
	for _, e := range entries {
		if e.Tag == aclTagMask {
			mask = e.Perm
			hasMask = true
			break
		}
	}
	if !hasMask {
		mask = 0x7
	}

	// 1. File owner (ACL_USER_OBJ) — never masked.
	if peerUID == fileUID {
		for _, e := range entries {
			if e.Tag == aclTagUserObj {
				return (e.Perm & wantBit) != 0
			}
		}
		return false
	}

	// 2. Named user (ACL_USER) — masked by ACL_MASK.
	for _, e := range entries {
		if e.Tag == aclTagUser && int(e.ID) == peerUID {
			return ((e.Perm & mask) & wantBit) != 0
		}
	}

	// 3. Owning group (ACL_GROUP_OBJ) + named groups (ACL_GROUP) — masked by ACL_MASK.
	// If any group entry matches, allow if at least one grants wantBit; otherwise deny (no fallthrough to OTHER).
	matchedGroup := false
	if _, ok := groups[fileGID]; ok {
		for _, e := range entries {
			if e.Tag == aclTagGroupObj {
				matchedGroup = true
				if ((e.Perm & mask) & wantBit) != 0 {
					return true
				}
			}
		}
	}
	for _, e := range entries {
		if e.Tag == aclTagGroup {
			if _, ok := groups[int(e.ID)]; ok {
				matchedGroup = true
				if ((e.Perm & mask) & wantBit) != 0 {
					return true
				}
			}
		}
	}
	if matchedGroup {
		return false
	}

	// 4. Other (ACL_OTHER).
	for _, e := range entries {
		if e.Tag == aclTagOther {
			return (e.Perm & wantBit) != 0
		}
	}
	return false
}

// validateCleanRelSubdir validates a relative subdirectory path without traversal,
// backslashes, or NUL bytes, returning its cleaned slash-separated form.
func validateCleanRelSubdir(destSubdir string, defaultSub string) (string, error) {
	sub := strings.TrimSpace(destSubdir)
	if sub == "" {
		sub = defaultSub
	}
	if sub == "" || strings.ContainsAny(sub, "\\\x00") || filepath.IsAbs(sub) || strings.HasPrefix(sub, "/") {
		return "", fmt.Errorf("invalid destination subdirectory")
	}
	cleanSub := filepath.Clean(sub)
	if cleanSub == "." || cleanSub == "" || cleanSub == ".." || strings.HasPrefix(cleanSub, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("invalid destination subdirectory")
	}
	slashSub := filepath.ToSlash(cleanSub)
	for _, seg := range strings.Split(slashSub, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("invalid destination subdirectory")
		}
	}
	return slashSub, nil
}

// ValidateReceiveDir validates a relative destination subdirectory inside the caller's own OAP data dir.
// Defaults destSubdir to "received" when empty. Rejects traversal or symlink escapes out of appData.
// Returns (appDataDir, cleanSubdir, nil) so callers can confine all filesystem I/O inside os.OpenRoot(appDataDir).
func (r *PeerResolver) ValidateReceiveDir(peer PeerIdentity, destSubdir string) (string, string, error) {
	if peer.UID < 0 {
		return "", "", fmt.Errorf("unknown peer uid")
	}
	cleanSub, err := validateCleanRelSubdir(destSubdir, "received")
	if err != nil {
		return "", "", err
	}
	appData := r.AppDataDir(peer.UID)
	st, err := os.Lstat(appData)
	if err != nil {
		return "", "", fmt.Errorf("app data directory unavailable: %w", err)
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return "", "", fmt.Errorf("app data directory is not a real directory")
	}
	root, err := os.OpenRoot(appData)
	if err != nil {
		return "", "", fmt.Errorf("open app data root: %w", err)
	}
	defer root.Close()

	// Walk existing path prefixes inside os.Root to reject symlinks or non-directories upfront.
	segs := strings.Split(cleanSub, "/")
	cur := ""
	for _, seg := range segs {
		if cur == "" {
			cur = seg
		} else {
			cur = cur + "/" + seg
		}
		info, lerr := root.Lstat(cur)
		if lerr != nil {
			if os.IsNotExist(lerr) {
				break
			}
			return "", "", fmt.Errorf("destination escapes app data directory")
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", "", fmt.Errorf("destination must not traverse symlinks")
		}
		if !info.IsDir() {
			return "", "", fmt.Errorf("destination path is not a directory")
		}
	}
	return appData, cleanSub, nil
}

func pathWithinDir(candidate, dir string) bool {
	rel, err := filepath.Rel(dir, candidate)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return false
	}
	return true
}
