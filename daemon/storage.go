package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// DeliveredFile describes a file received over LocalSend and atomically delivered
// directly into the receiving app's isolated OAP data directory.
type DeliveredFile struct {
	FileName          string `json:"fileName"`
	Path              string `json:"path"`
	Size              int64  `json:"size"`
	MimeType          string `json:"mimeType"`
	SHA256            string `json:"sha256"`
	SenderAlias       string `json:"senderAlias,omitempty"`
	SenderFingerprint string `json:"senderFingerprint,omitempty"`
	CreatedAt         int64  `json:"createdAt"`
}

// Storage manages ONLY the ephemeral incoming_tmp staging folder and direct atomic
// delivery + ownership transfer into the receiving app's private OAP data directory.
// Zero persistent central inbox/outbox spools exist in the daemon.
type Storage struct {
	dataDir  string
	settings *SettingsStore
}

// NewStorage creates the ephemeral incoming_tmp directory and clears any leftover partials.
func NewStorage(dataDir string, settings *SettingsStore) (*Storage, error) {
	st := &Storage{
		dataDir:  dataDir,
		settings: settings,
	}
	if err := os.MkdirAll(st.IncomingTmpDir(), 0o750); err != nil {
		return nil, fmt.Errorf("create incoming_tmp dir: %w", err)
	}
	st.CleanIncomingTmp()
	return st, nil
}

// IncomingTmpDir returns the ephemeral staging directory used by localgo during upload.
func (s *Storage) IncomingTmpDir() string {
	return filepath.Join(s.dataDir, "incoming_tmp")
}

// CleanIncomingTmp removes any leftover partial/staged incoming files.
func (s *Storage) CleanIncomingTmp() {
	dir := s.IncomingTmpDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		_ = os.RemoveAll(filepath.Join(dir, e.Name()))
	}
}

// CheckSpace verifies that storing neededBytes leaves at least MinFreeBytes headroom on disk.
func (s *Storage) CheckSpace(targetDir string, neededBytes int64) error {
	if neededBytes < 0 {
		return fmt.Errorf("invalid file size")
	}
	minFree := s.settings.Snapshot().MinFreeBytes
	if minFree <= 0 {
		return nil
	}
	probeDir := existingAncestor(targetDir)
	if probeDir == "" {
		probeDir = s.dataDir
	}
	freeB := freeSpaceBytes(probeDir)
	if freeB > 0 && (neededBytes > freeB || freeB-neededBytes < minFree) {
		return fmt.Errorf("not enough free disk space on head unit")
	}
	return nil
}

// doubleBytes returns 2*n or an error on int64 overflow. Used to budget disk space
// when staging (ext4) and app delivery (ecryptfs) share the same underlying partition.
func doubleBytes(n int64) (int64, error) {
	if n < 0 {
		return 0, fmt.Errorf("invalid file size")
	}
	if n > math.MaxInt64/2 {
		return 0, fmt.Errorf("not enough free disk space on head unit")
	}
	return n * 2, nil
}

// DeliverIncomingFile verifies a staged file from incoming_tmp, writes it strictly inside
// os.OpenRoot(appDataDir)/destSubdir (never following symlinks outside appDataDir and never
// overwriting an existing file), chowns newly created subdirectories and the open file fd
// when running as root, fsyncs both file and directory, and deletes the staging file.
func (s *Storage) DeliverIncomingFile(tmpSrcPath, appDataDir, destSubdir, originalName, mimeType, senderAlias, senderFP string, owner PeerIdentity) (DeliveredFile, error) {
	defer func() {
		_ = os.Remove(tmpSrcPath)
	}()

	cleanSub, err := validateCleanRelSubdir(destSubdir, "")
	if err != nil {
		return DeliveredFile{}, err
	}

	info, err := os.Stat(tmpSrcPath)
	if err != nil {
		return DeliveredFile{}, err
	}
	if err := s.CheckSpace(appDataDir, info.Size()); err != nil {
		return DeliveredFile{}, err
	}

	st, err := os.Lstat(appDataDir)
	if err != nil {
		return DeliveredFile{}, fmt.Errorf("open app data dir: %w", err)
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return DeliveredFile{}, fmt.Errorf("app data directory is not a real directory")
	}

	root, err := os.OpenRoot(appDataDir)
	if err != nil {
		return DeliveredFile{}, fmt.Errorf("open app data root: %w", err)
	}
	defer root.Close()

	if err := mkdirAllRootOwned(root, cleanSub, owner); err != nil {
		return DeliveredFile{}, fmt.Errorf("prepare app destination dir: %w", err)
	}

	destRoot, err := root.OpenRoot(cleanSub)
	if err != nil {
		return DeliveredFile{}, fmt.Errorf("open app destination root: %w", err)
	}
	defer destRoot.Close()

	safeName := sanitizeFileName(originalName)
	if strings.TrimSpace(mimeType) == "" {
		mimeType = guessMimeType(safeName)
	}

	srcFile, err := os.Open(tmpSrcPath)
	if err != nil {
		return DeliveredFile{}, err
	}
	defer srcFile.Close()

	partName := "." + safeName + ".part." + randomID(6)
	dstFile, err := destRoot.OpenFile(partName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return DeliveredFile{}, err
	}
	published := false
	defer func() {
		if !published {
			_ = destRoot.Remove(partName)
		}
	}()

	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(dstFile, hasher), srcFile)
	if copyErr != nil {
		_ = dstFile.Close()
		return DeliveredFile{}, copyErr
	}

	if os.Geteuid() == 0 && owner.UID > 0 {
		// Keep delivered files owned by root:owner.GID (0640) inside the app-owned 0750
		// destination directory. BMW MGU sets a ~16 MB per-UID disk quota on /var/opt for
		// each OAP app; keeping file block ownership on root avoids blowing the app's own
		// quota (which would break its settings/logs with EDQUOT) while still letting the
		// app read, copy, rename, and delete (unlink) the file and blocking all other apps.
		// Using fchown on the open fd avoids any path-based race.
		gid := owner.GID
		if gid <= 0 {
			gid = owner.UID
		}
		if cerr := dstFile.Chown(0, gid); cerr != nil {
			_ = dstFile.Close()
			return DeliveredFile{}, fmt.Errorf("chown delivered file: %w", cerr)
		}
	}

	if syncErr := dstFile.Sync(); syncErr != nil {
		_ = dstFile.Close()
		return DeliveredFile{}, fmt.Errorf("sync delivered file: %w", syncErr)
	}
	if closeErr := dstFile.Close(); closeErr != nil {
		return DeliveredFile{}, closeErr
	}

	finalName, err := publishUniqueInRoot(destRoot, partName, safeName)
	if err != nil {
		return DeliveredFile{}, err
	}
	published = true

	// Fsync destination directory entry so power loss cannot drop the newly linked filename.
	if dirF, derr := destRoot.Open("."); derr == nil {
		_ = dirF.Sync()
		_ = dirF.Close()
	}

	finalPath := filepath.Join(appDataDir, filepath.FromSlash(cleanSub), finalName)
	return DeliveredFile{
		FileName:          finalName,
		Path:              finalPath,
		Size:              written,
		MimeType:          mimeType,
		SHA256:            hex.EncodeToString(hasher.Sum(nil)),
		SenderAlias:       senderAlias,
		SenderFingerprint: strings.ToUpper(strings.TrimSpace(senderFP)),
		CreatedAt:         time.Now().UnixMilli(),
	}, nil
}

// RemoveDeliveredFile safely unlinks a delivered file inside appDataDir/destSubdir via os.Root.
func (s *Storage) RemoveDeliveredFile(appDataDir, destSubdir, fileName string) {
	cleanSub, err := validateCleanRelSubdir(destSubdir, "")
	if err != nil || fileName == "" || strings.ContainsAny(fileName, "/\\\x00") || fileName == "." || fileName == ".." {
		return
	}
	root, err := os.OpenRoot(appDataDir)
	if err != nil {
		return
	}
	defer root.Close()
	_ = root.Remove(path.Join(cleanSub, fileName))
}

// mkdirAllRootOwned creates cleanSub (and missing parent segments) inside root with mode 0o750
// and chowns newly created directories via their open directory fd to owner.UID:owner.GID when
// running as root so the unprivileged OAP app can manage/delete its own received files freely.
func mkdirAllRootOwned(root *os.Root, cleanSub string, owner PeerIdentity) error {
	segs := strings.Split(cleanSub, "/")
	cur := ""
	for _, seg := range segs {
		if cur == "" {
			cur = seg
		} else {
			cur = cur + "/" + seg
		}
		if info, err := root.Lstat(cur); err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("destination segment %q is a symlink", seg)
			}
			if !info.IsDir() {
				return fmt.Errorf("destination segment %q is not a directory", seg)
			}
			continue
		} else if !os.IsNotExist(err) {
			return err
		}

		created := false
		if err := root.Mkdir(cur, 0o750); err != nil {
			if !os.IsExist(err) {
				return err
			}
			info, lerr := root.Lstat(cur)
			if lerr != nil {
				return lerr
			}
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return fmt.Errorf("destination segment %q is not a directory", seg)
			}
		} else {
			created = true
		}

		if created && os.Geteuid() == 0 && owner.UID > 0 {
			gid := owner.GID
			if gid <= 0 {
				gid = owner.UID
			}
			df, oerr := root.Open(cur)
			if oerr != nil {
				return oerr
			}
			st, serr := df.Stat()
			if serr != nil || !st.IsDir() {
				_ = df.Close()
				return fmt.Errorf("destination segment %q is not a directory", seg)
			}
			cerr := df.Chown(owner.UID, gid)
			_ = df.Close()
			if cerr != nil {
				return fmt.Errorf("chown destination dir: %w", cerr)
			}
		}
	}
	return nil
}

// publishUniqueInRoot atomically publishes partName under a non-colliding filename inside destRoot
// without ever overwriting an existing file or symlink (using Link + Remove).
func publishUniqueInRoot(destRoot *os.Root, partName, safeName string) (string, error) {
	ext := filepath.Ext(safeName)
	base := strings.TrimSuffix(safeName, ext)

	tryPublish := func(cand string) (bool, error) {
		err := destRoot.Link(partName, cand)
		if err == nil {
			_ = destRoot.Remove(partName)
			return true, nil
		}
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		if errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EXDEV) {
			if _, serr := destRoot.Lstat(cand); serr == nil {
				return false, nil
			} else if !os.IsNotExist(serr) {
				return false, serr
			}
			if rerr := destRoot.Rename(partName, cand); rerr != nil {
				return false, rerr
			}
			return true, nil
		}
		return false, err
	}

	if ok, err := tryPublish(safeName); err != nil {
		return "", err
	} else if ok {
		return safeName, nil
	}
	for i := 1; i < 1000; i++ {
		cand := fmt.Sprintf("%s (%d)%s", base, i, ext)
		if ok, err := tryPublish(cand); err != nil {
			return "", err
		} else if ok {
			return cand, nil
		}
	}
	for i := 0; i < 8; i++ {
		cand := fmt.Sprintf("%s_%s%s", base, randomID(4), ext)
		if ok, err := tryPublish(cand); err != nil {
			return "", err
		} else if ok {
			return cand, nil
		}
	}
	return "", fmt.Errorf("could not allocate unique filename")
}

func existingAncestor(p string) string {
	cur := filepath.Clean(p)
	for {
		if info, err := os.Stat(cur); err == nil && info.IsDir() {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

func sanitizeFileName(name string) string {
	base := filepath.Base(strings.ReplaceAll(strings.TrimSpace(name), "\\", "/"))
	var b strings.Builder
	for _, r := range base {
		if r < 0x20 || r == 0x7F || isBidiControl(r) {
			continue
		}
		if r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|' {
			b.WriteRune('_')
		} else {
			b.WriteRune(r)
		}
	}
	out := strings.Trim(b.String(), " .")
	if out == "" || out == "." || out == ".." {
		return "file_" + randomID(4)
	}
	if len(out) > 120 {
		ext := filepath.Ext(out)
		stem := strings.TrimSuffix(out, ext)
		if len(ext) > 16 {
			ext = truncateUTF8(ext, 16)
		}
		if ext == "." {
			ext = ""
		}
		maxStem := 120 - len(ext)
		if maxStem < 1 {
			maxStem = 1
		}
		stem = strings.TrimRight(truncateUTF8(stem, maxStem), " .")
		out = strings.Trim(stem+ext, " .")
		if out == "" || out == "." || out == ".." {
			return "file_" + randomID(4)
		}
	}
	return out
}

func guessMimeType(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".json", ".jsonl":
		return "application/json"
	case ".gpx":
		return "application/gpx+xml"
	case ".xml":
		return "application/xml"
	case ".txt", ".log", ".csv":
		return "text/plain"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".mp4":
		return "video/mp4"
	case ".ts":
		return "video/mp2t"
	case ".zip":
		return "application/zip"
	case ".tgz", ".gz":
		return "application/gzip"
	default:
		if ext != "" {
			if mt := mime.TypeByExtension(ext); mt != "" {
				if idx := strings.IndexByte(mt, ';'); idx > 0 {
					mt = strings.TrimSpace(mt[:idx])
				}
				return mt
			}
		}
		return "application/octet-stream"
	}
}

func freeSpaceBytes(dir string) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0
	}
	return int64(st.Bavail) * int64(st.Bsize)
}

func randomID(numBytes int) string {
	if numBytes <= 0 {
		numBytes = 6
	}
	b := make([]byte, numBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
