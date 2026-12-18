package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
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
	if freeB > 0 && freeB-neededBytes < minFree {
		return fmt.Errorf("not enough free disk space on head unit")
	}
	return nil
}

// DeliverIncomingFile verifies a staged file from incoming_tmp, atomically writes it into
// the receiving app's validated destDir (deduplicating collisions), chowns created folders
// and the file to owner.UID:owner.GID when running as root, and deletes the staging file.
func (s *Storage) DeliverIncomingFile(tmpSrcPath, destDir, originalName, mimeType, senderAlias, senderFP string, owner PeerIdentity) (DeliveredFile, error) {
	defer func() {
		_ = os.Remove(tmpSrcPath)
	}()

	info, err := os.Stat(tmpSrcPath)
	if err != nil {
		return DeliveredFile{}, err
	}
	if err := s.CheckSpace(destDir, info.Size()); err != nil {
		return DeliveredFile{}, err
	}

	if err := mkdirAllOwned(destDir, owner); err != nil {
		return DeliveredFile{}, fmt.Errorf("prepare app destination dir: %w", err)
	}

	safeName := sanitizeFileName(originalName)
	if strings.TrimSpace(mimeType) == "" {
		mimeType = guessMimeType(safeName)
	}
	finalPath := uniqueFilePath(destDir, safeName)
	partPath := finalPath + ".part." + randomID(4)

	srcFile, err := os.Open(tmpSrcPath)
	if err != nil {
		return DeliveredFile{}, err
	}
	defer srcFile.Close()

	dstFile, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return DeliveredFile{}, err
	}

	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(dstFile, hasher), srcFile)
	closeErr := dstFile.Close()
	if copyErr != nil {
		_ = os.Remove(partPath)
		return DeliveredFile{}, copyErr
	}
	if closeErr != nil {
		_ = os.Remove(partPath)
		return DeliveredFile{}, closeErr
	}

	if os.Geteuid() == 0 && owner.UID > 0 {
		// Keep delivered files owned by root:owner.GID (0640) inside the app-owned 0750
		// destination directory. BMW MGU sets a ~16 MB per-UID disk quota on /var/opt for
		// each OAP app; keeping file block ownership on root avoids blowing the app's own
		// quota (which would break its settings/logs with EDQUOT) while still letting the
		// app read, copy, rename, and delete (unlink) the file and blocking all other apps.
		gid := owner.GID
		if gid <= 0 {
			gid = owner.UID
		}
		_ = os.Chown(partPath, 0, gid)
	}
	if err := os.Rename(partPath, finalPath); err != nil {
		_ = os.Remove(partPath)
		return DeliveredFile{}, err
	}

	return DeliveredFile{
		FileName:          filepath.Base(finalPath),
		Path:              finalPath,
		Size:              written,
		MimeType:          mimeType,
		SHA256:            hex.EncodeToString(hasher.Sum(nil)),
		SenderAlias:       senderAlias,
		SenderFingerprint: strings.ToUpper(strings.TrimSpace(senderFP)),
		CreatedAt:         time.Now().UnixMilli(),
	}, nil
}

// mkdirAllOwned creates dir (and missing parent segments) with mode 0o750 and chowns any
// newly created directories to owner.UID:owner.GID when running as root so the unprivileged
// OAP app can manage/delete its own received files freely.
func mkdirAllOwned(dir string, owner PeerIdentity) error {
	clean := filepath.Clean(dir)
	var missing []string
	cur := clean
	for {
		if _, err := os.Stat(cur); err == nil {
			break
		}
		missing = append(missing, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	for i := len(missing) - 1; i >= 0; i-- {
		d := missing[i]
		if err := os.Mkdir(d, 0o750); err != nil && !os.IsExist(err) {
			return err
		}
		if os.Geteuid() == 0 && owner.UID > 0 {
			_ = os.Chown(d, owner.UID, owner.GID)
		}
	}
	return nil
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

func uniqueFilePath(dir, name string) string {
	candidate := filepath.Join(dir, name)
	if _, err := os.Stat(candidate); os.IsNotExist(err) {
		return candidate
	}
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for i := 1; i < 1000; i++ {
		c := filepath.Join(dir, fmt.Sprintf("%s (%d)%s", base, i, ext))
		if _, err := os.Stat(c); os.IsNotExist(err) {
			return c
		}
	}
	return filepath.Join(dir, fmt.Sprintf("%s_%s%s", base, randomID(4), ext))
}

func sanitizeFileName(name string) string {
	base := filepath.Base(strings.ReplaceAll(strings.TrimSpace(name), "\\", "/"))
	var b strings.Builder
	for _, r := range base {
		if r < 32 || r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|' {
			b.WriteRune('_')
		} else {
			b.WriteRune(r)
		}
	}
	out := strings.Trim(b.String(), " .")
	if out == "" || out == "." || out == ".." {
		out = "file_" + randomID(4)
	}
	if len(out) > 120 {
		ext := filepath.Ext(out)
		if len(ext) > 16 {
			ext = ext[:16]
		}
		out = out[:120-len(ext)] + ext
	}
	return out
}

func guessMimeType(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".json", ".jsonl":
		return "application/json"
	case ".gpx", ".xml":
		return "application/gpx+xml"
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
