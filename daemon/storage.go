package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// SpoolItem represents a file stored in either the Inbox (received from phone) or Outbox (queued by an app).
type SpoolItem struct {
	ID          string `json:"id"`
	Bucket      string `json:"bucket"` // "inbox" or "outbox"
	FileName    string `json:"fileName"`
	Title       string `json:"title,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256,omitempty"`
	SourceApp   string `json:"sourceApp,omitempty"`   // for outbox items
	SenderAlias string `json:"senderAlias,omitempty"` // for inbox items
	SenderFP    string `json:"senderFingerprint,omitempty"`
	CreatedAt   int64  `json:"createdAt"`
	StoredRel   string `json:"storedRel"`            // relative path inside bucket dir
	StoredPath  string `json:"storedPath,omitempty"` // absolute path on head unit (populated on read)
}

// StorageStats summarizes disk usage and caps for the UI Settings screen.
type StorageStats struct {
	UsedBytes     int64 `json:"usedBytes"`
	InboxBytes    int64 `json:"inboxBytes"`
	OutboxBytes   int64 `json:"outboxBytes"`
	InboxCount    int   `json:"inboxCount"`
	OutboxCount   int   `json:"outboxCount"`
	MaxSpoolBytes int64 `json:"maxSpoolBytes"`
	FreeBytes     int64 `json:"freeBytes"`
}

// USBDrive describes a mounted removable drive under /media/<label>.
type USBDrive struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	FreeBytes int64  `json:"freeBytes"`
}

// USBEntry describes a file or folder inside a mounted USB drive.
type USBEntry struct {
	Name    string `json:"name"`
	RelPath string `json:"relPath"`
	IsDir   bool   `json:"isDir"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"modTime"`
}

// Storage manages capped inbox & outbox spools plus safe USB reading/exporting.
type Storage struct {
	mu       sync.RWMutex
	dataDir  string
	usbRoot  string
	settings *SettingsStore
	inbox    map[string]SpoolItem
	outbox   map[string]SpoolItem
}

// NewStorage initializes the inbox & outbox spool directories and loads persisted indexes.
func NewStorage(dataDir, usbRoot string, settings *SettingsStore) (*Storage, error) {
	if usbRoot == "" {
		usbRoot = "/media"
	}
	st := &Storage{
		dataDir:  dataDir,
		usbRoot:  usbRoot,
		settings: settings,
		inbox:    map[string]SpoolItem{},
		outbox:   map[string]SpoolItem{},
	}
	for _, sub := range []string{"inbox", "outbox", "incoming_tmp"} {
		if err := os.MkdirAll(filepath.Join(dataDir, sub), 0o750); err != nil {
			return nil, fmt.Errorf("create spool dir %s: %w", sub, err)
		}
	}
	st.loadIndex("inbox", st.inbox)
	st.loadIndex("outbox", st.outbox)
	st.CleanIncomingTmp()
	return st, nil
}

// IncomingTmpDir returns the staging directory used by localgo's receive handler
// before files are atomically indexed into the capped inbox.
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

// RemainingQuotaBytes returns how many bytes remain under MaxSpoolBytes.
func (s *Storage) RemainingQuotaBytes() int64 {
	cfg := s.settings.Snapshot()
	if cfg.MaxSpoolBytes <= 0 {
		return 0
	}
	s.mu.RLock()
	used := s.usedBytesLocked()
	s.mu.RUnlock()
	rem := cfg.MaxSpoolBytes - used
	if rem < 0 {
		return 0
	}
	return rem
}

// IngestInboxFile atomically moves a file received by localgo into the capped inbox spool
// and records its metadata (sender, hash, storage path) in inbox/index.json.
func (s *Storage) IngestInboxFile(srcPath, originalName, mimeType, senderAlias, senderFP string) (SpoolItem, error) {
	info, err := os.Stat(srcPath)
	if err != nil {
		return SpoolItem{}, err
	}
	if err := s.CheckSpace(info.Size()); err != nil {
		_ = os.Remove(srcPath)
		return SpoolItem{}, err
	}

	// Compute SHA-256 of the received file.
	f, err := os.Open(srcPath)
	if err != nil {
		return SpoolItem{}, err
	}
	h := sha256.New()
	_, copyErr := io.Copy(h, f)
	_ = f.Close()
	if copyErr != nil {
		_ = os.Remove(srcPath)
		return SpoolItem{}, copyErr
	}

	safeName := sanitizeFileName(originalName)
	if strings.TrimSpace(mimeType) == "" {
		mimeType = guessMimeType(safeName)
	}
	id := randomID(8)
	storedRel := id + "_" + safeName
	finalPath := filepath.Join(s.dataDir, "inbox", storedRel)
	if err := os.Rename(srcPath, finalPath); err != nil {
		if cerr := copyFileAtomic(srcPath, finalPath, 0o640); cerr != nil {
			_ = os.Remove(srcPath)
			return SpoolItem{}, cerr
		}
		_ = os.Remove(srcPath)
	} else {
		_ = os.Chmod(finalPath, 0o640)
	}

	item := SpoolItem{
		ID:          id,
		Bucket:      "inbox",
		FileName:    safeName,
		Title:       safeName,
		MimeType:    mimeType,
		Size:        info.Size(),
		SHA256:      hex.EncodeToString(h.Sum(nil)),
		SenderAlias: senderAlias,
		SenderFP:    strings.ToUpper(strings.TrimSpace(senderFP)),
		CreatedAt:   time.Now().UnixMilli(),
		StoredRel:   storedRel,
		StoredPath:  finalPath,
	}

	s.mu.Lock()
	s.inbox[id] = item
	err = s.saveIndexLocked("inbox", s.inbox)
	s.mu.Unlock()
	if err != nil {
		return SpoolItem{}, err
	}
	return item, nil
}

func (s *Storage) indexPath(bucket string) string {
	return filepath.Join(s.dataDir, bucket, "index.json")
}

func (s *Storage) loadIndex(bucket string, dst map[string]SpoolItem) {
	raw, err := os.ReadFile(s.indexPath(bucket))
	if err != nil {
		return
	}
	var items []SpoolItem
	if json.Unmarshal(raw, &items) != nil {
		return
	}
	for _, it := range items {
		full := filepath.Join(s.dataDir, bucket, it.StoredRel)
		if info, err := os.Stat(full); err == nil && info.Mode().IsRegular() {
			it.Size = info.Size()
			dst[it.ID] = it
		}
	}
}

func (s *Storage) saveIndexLocked(bucket string, src map[string]SpoolItem) error {
	items := make([]SpoolItem, 0, len(src))
	for _, it := range src {
		items = append(items, it)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].CreatedAt > items[j].CreatedAt })
	raw, err := json.MarshalIndent(items, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return writeFileAtomic(s.indexPath(bucket), raw, 0o600)
}

// CheckSpace verifies adding `incomingBytes` will not exceed the spool cap or drop partition free space below MinFreeBytes.
func (s *Storage) CheckSpace(incomingBytes int64) error {
	if incomingBytes < 0 {
		return fmt.Errorf("invalid file size")
	}
	cfg := s.settings.Snapshot()
	s.mu.RLock()
	used := s.usedBytesLocked()
	s.mu.RUnlock()

	if cfg.MaxSpoolBytes > 0 && used+incomingBytes > cfg.MaxSpoolBytes {
		return fmt.Errorf("storage limit reached (%d MB max)", cfg.MaxSpoolBytes/(1024*1024))
	}
	free := freeSpaceBytes(s.dataDir)
	if free > 0 && cfg.MinFreeBytes > 0 && free-incomingBytes < cfg.MinFreeBytes {
		return fmt.Errorf("not enough free space on head unit")
	}
	return nil
}

func (s *Storage) usedBytesLocked() int64 {
	var total int64
	for _, it := range s.inbox {
		total += it.Size
	}
	for _, it := range s.outbox {
		total += it.Size
	}
	return total
}

// Stats returns current inbox/outbox counts, bytes, and partition headroom.
func (s *Storage) Stats() StorageStats {
	cfg := s.settings.Snapshot()
	s.mu.RLock()
	defer s.mu.RUnlock()
	var inboxB, outboxB int64
	for _, it := range s.inbox {
		inboxB += it.Size
	}
	for _, it := range s.outbox {
		outboxB += it.Size
	}
	return StorageStats{
		UsedBytes:     inboxB + outboxB,
		InboxBytes:    inboxB,
		OutboxBytes:   outboxB,
		InboxCount:    len(s.inbox),
		OutboxCount:   len(s.outbox),
		MaxSpoolBytes: cfg.MaxSpoolBytes,
		FreeBytes:     freeSpaceBytes(s.dataDir),
	}
}

// SaveInboxStream writes an incoming stream atomically into the inbox, verifies optional SHA-256,
// enforces size limits, and records metadata.
func (s *Storage) SaveInboxStream(r io.Reader, fileName, mimeType, expectedSHA256, senderAlias, senderFP string, maxBytes int64, onProgress func(int64)) (SpoolItem, error) {
	if err := s.CheckSpace(maxBytes); err != nil {
		return SpoolItem{}, err
	}
	safeName := sanitizeFileName(fileName)
	id := randomID(8)
	storedRel := id + "_" + safeName
	finalPath := filepath.Join(s.dataDir, "inbox", storedRel)
	partPath := finalPath + ".part"

	f, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return SpoolItem{}, fmt.Errorf("create inbox part file: %w", err)
	}

	hasher := sha256.New()
	var written int64
	buf := make([]byte, 32*1024)
	var copyErr error
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			if maxBytes > 0 && written+int64(n) > maxBytes {
				copyErr = fmt.Errorf("upload exceeded declared size")
				break
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				copyErr = werr
				break
			}
			_, _ = hasher.Write(buf[:n])
			written += int64(n)
			if onProgress != nil {
				onProgress(written)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			copyErr = rerr
			break
		}
	}
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(partPath)
		return SpoolItem{}, copyErr
	}
	if closeErr != nil {
		_ = os.Remove(partPath)
		return SpoolItem{}, closeErr
	}

	actualHash := hex.EncodeToString(hasher.Sum(nil))
	if expectedSHA256 != "" && !strings.EqualFold(expectedSHA256, actualHash) {
		_ = os.Remove(partPath)
		return SpoolItem{}, &ChecksumMismatchError{Expected: expectedSHA256, Actual: actualHash}
	}
	if err := s.CheckSpace(written); err != nil {
		_ = os.Remove(partPath)
		return SpoolItem{}, err
	}
	if err := os.Rename(partPath, finalPath); err != nil {
		_ = os.Remove(partPath)
		return SpoolItem{}, err
	}

	item := SpoolItem{
		ID:          id,
		Bucket:      "inbox",
		FileName:    safeName,
		Title:       safeName,
		MimeType:    mimeType,
		Size:        written,
		SHA256:      actualHash,
		SenderAlias: senderAlias,
		SenderFP:    strings.ToUpper(strings.TrimSpace(senderFP)),
		CreatedAt:   time.Now().UnixMilli(),
		StoredRel:   storedRel,
		StoredPath:  finalPath,
	}

	s.mu.Lock()
	s.inbox[id] = item
	err = s.saveIndexLocked("inbox", s.inbox)
	s.mu.Unlock()
	if err != nil {
		return SpoolItem{}, err
	}
	return item, nil
}

// ChecksumMismatchError signals LocalSend HTTP 422 on upload digest mismatch.
type ChecksumMismatchError struct {
	Expected string
	Actual   string
}

func (e *ChecksumMismatchError) Error() string {
	return fmt.Sprintf("sha256 mismatch (expected %s, got %s)", e.Expected, e.Actual)
}

// EnqueueOutbox copies a verified app file into the outbox spool so it can be sent later on demand.
func (s *Storage) EnqueueOutbox(srcPath, title, mimeType, sourceApp string) (SpoolItem, error) {
	info, err := os.Stat(srcPath)
	if err != nil {
		return SpoolItem{}, err
	}
	if err := s.CheckSpace(info.Size()); err != nil {
		return SpoolItem{}, err
	}
	srcFile, err := os.Open(srcPath)
	if err != nil {
		return SpoolItem{}, err
	}
	defer srcFile.Close()

	safeName := sanitizeFileName(filepath.Base(srcPath))
	id := randomID(8)
	storedRel := id + "_" + safeName
	finalPath := filepath.Join(s.dataDir, "outbox", storedRel)
	partPath := finalPath + ".part"

	dstFile, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return SpoolItem{}, err
	}
	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(dstFile, hasher), srcFile)
	closeErr := dstFile.Close()
	if err != nil {
		_ = os.Remove(partPath)
		return SpoolItem{}, err
	}
	if closeErr != nil {
		_ = os.Remove(partPath)
		return SpoolItem{}, closeErr
	}
	if err := os.Rename(partPath, finalPath); err != nil {
		_ = os.Remove(partPath)
		return SpoolItem{}, err
	}

	if strings.TrimSpace(title) == "" {
		title = safeName
	}
	if strings.TrimSpace(mimeType) == "" {
		mimeType = guessMimeType(safeName)
	}

	item := SpoolItem{
		ID:        id,
		Bucket:    "outbox",
		FileName:  safeName,
		Title:     strings.TrimSpace(title),
		MimeType:  mimeType,
		Size:      written,
		SHA256:    hex.EncodeToString(hasher.Sum(nil)),
		SourceApp: sourceApp,
		CreatedAt:  time.Now().UnixMilli(),
		StoredRel:  storedRel,
		StoredPath: finalPath,
	}

	s.mu.Lock()
	s.outbox[id] = item
	err = s.saveIndexLocked("outbox", s.outbox)
	s.mu.Unlock()
	if err != nil {
		return SpoolItem{}, err
	}
	return item, nil
}

// List returns inbox or outbox items sorted newest-first, optionally filtered by extension.
func (s *Storage) List(bucket, extFilter string) []SpoolItem {
	s.mu.RLock()
	defer s.mu.RUnlock()
	src := s.inbox
	if bucket == "outbox" {
		src = s.outbox
	}
	extFilter = strings.ToLower(strings.TrimSpace(extFilter))
	out := make([]SpoolItem, 0, len(src))
	for _, it := range src {
		if extFilter != "" && !strings.HasSuffix(strings.ToLower(it.FileName), extFilter) {
			continue
		}
		it.StoredPath = filepath.Join(s.dataDir, bucket, it.StoredRel)
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out
}

// GetPath looks up an item in inbox or outbox and returns its item metadata and full disk path.
func (s *Storage) GetPath(bucket, id string) (SpoolItem, string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	src := s.inbox
	if bucket == "outbox" {
		src = s.outbox
	}
	it, ok := src[id]
	if !ok {
		return SpoolItem{}, "", fmt.Errorf("file not found")
	}
	full := filepath.Join(s.dataDir, bucket, it.StoredRel)
	if _, err := os.Stat(full); err != nil {
		return SpoolItem{}, "", fmt.Errorf("stored file missing")
	}
	it.StoredPath = full
	return it, full, nil
}

// Delete removes one item from inbox or outbox.
func (s *Storage) Delete(bucket, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.inbox
	if bucket == "outbox" {
		src = s.outbox
	}
	it, ok := src[id]
	if !ok {
		return fmt.Errorf("file not found")
	}
	_ = os.Remove(filepath.Join(s.dataDir, bucket, it.StoredRel))
	delete(src, id)
	return s.saveIndexLocked(bucket, src)
}

// Clear removes all items in the specified bucket ("inbox", "outbox", or "all").
func (s *Storage) Clear(bucket string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	buckets := []string{bucket}
	if bucket == "all" {
		buckets = []string{"inbox", "outbox"}
	}
	for _, b := range buckets {
		src := s.inbox
		if b == "outbox" {
			src = s.outbox
		}
		for id, it := range src {
			_ = os.Remove(filepath.Join(s.dataDir, b, it.StoredRel))
			delete(src, id)
		}
		if err := s.saveIndexLocked(b, src); err != nil {
			return err
		}
	}
	return nil
}

// ClaimInboxToApp copies an inbox file into a calling OAP app's own data directory, setting ownership to peer UID/GID.
func (s *Storage) ClaimInboxToApp(id, destPath string, peer PeerIdentity, removeAfter bool) (SpoolItem, error) {
	it, srcPath, err := s.GetPath("inbox", id)
	if err != nil {
		return SpoolItem{}, err
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o750); err != nil {
		return SpoolItem{}, err
	}
	if err := copyFileAtomic(srcPath, destPath, 0o640); err != nil {
		return SpoolItem{}, err
	}
	if os.Geteuid() == 0 && peer.UID > 0 {
		_ = os.Chown(destPath, peer.UID, peer.GID)
	}
	if removeAfter {
		_ = s.Delete("inbox", id)
	}
	return it, nil
}

// ListUSBDrives returns mounted removable drives under usbRoot (default /media).
func (s *Storage) ListUSBDrives() []USBDrive {
	entries, err := os.ReadDir(s.usbRoot)
	if err != nil {
		return []USBDrive{}
	}
	drives := make([]USBDrive, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		full := filepath.Join(s.usbRoot, e.Name())
		// Skip empty/unmounted stubs if unreadable.
		if _, err := os.ReadDir(full); err != nil {
			continue
		}
		drives = append(drives, USBDrive{
			Name:      e.Name(),
			Path:      full,
			FreeBytes: freeSpaceBytes(full),
		})
	}
	sort.Slice(drives, func(i, j int) bool { return drives[i].Name < drives[j].Name })
	return drives
}

// BrowseUSB lists files/subdirectories inside a mounted USB drive (no symlinks followed).
func (s *Storage) BrowseUSB(driveName, relDir string) ([]USBEntry, error) {
	drivePath, err := s.resolveUSBDrive(driveName)
	if err != nil {
		return nil, err
	}
	target := drivePath
	cleanRel := filepath.Clean(strings.TrimLeft(strings.TrimSpace(relDir), "/"))
	if cleanRel != "" && cleanRel != "." {
		if strings.HasPrefix(cleanRel, "..") {
			return nil, fmt.Errorf("invalid folder path")
		}
		target = filepath.Join(drivePath, cleanRel)
		if !pathWithinDir(target, drivePath) {
			return nil, fmt.Errorf("path escapes USB drive")
		}
	}
	rawEntries, err := os.ReadDir(target)
	if err != nil {
		return nil, err
	}
	out := make([]USBEntry, 0, len(rawEntries))
	for _, e := range rawEntries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || name == "System Volume Information" || name == "$RECYCLE.BIN" {
			continue
		}
		info, err := os.Lstat(filepath.Join(target, name))
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			continue // Never follow symlinks on USB media
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			continue
		}
		rel := name
		if cleanRel != "" && cleanRel != "." {
			rel = filepath.ToSlash(filepath.Join(cleanRel, name))
		}
		out = append(out, USBEntry{
			Name:    name,
			RelPath: rel,
			IsDir:   info.IsDir(),
			Size:    info.Size(),
			ModTime: info.ModTime().UnixMilli(),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, nil
}

// ResolveUSBFile returns the validated absolute path of a regular file on a mounted USB drive.
func (s *Storage) ResolveUSBFile(driveName, relPath string) (string, os.FileInfo, error) {
	drivePath, err := s.resolveUSBDrive(driveName)
	if err != nil {
		return "", nil, err
	}
	cleanRel := filepath.Clean(strings.TrimLeft(strings.TrimSpace(relPath), "/"))
	if cleanRel == "" || cleanRel == "." || strings.HasPrefix(cleanRel, "..") {
		return "", nil, fmt.Errorf("invalid file path")
	}
	full := filepath.Join(drivePath, cleanRel)
	if !pathWithinDir(full, drivePath) {
		return "", nil, fmt.Errorf("path escapes USB drive")
	}
	info, err := os.Lstat(full)
	if err != nil {
		return "", nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", nil, fmt.Errorf("not a regular file")
	}
	return full, info, nil
}

// ExportInboxToUSB copies an inbox item into <usb>/LocalSend/<fileName> (deduplicated).
func (s *Storage) ExportInboxToUSB(id, driveName string) (string, error) {
	it, srcPath, err := s.GetPath("inbox", id)
	if err != nil {
		return "", err
	}
	drivePath, err := s.resolveUSBDrive(driveName)
	if err != nil {
		return "", err
	}
	destDir := filepath.Join(drivePath, "LocalSend")
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", fmt.Errorf("create LocalSend folder on USB: %w", err)
	}
	destPath := uniqueFilePath(destDir, it.FileName)
	if err := copyFileAtomic(srcPath, destPath, 0o644); err != nil {
		return "", err
	}
	return destPath, nil
}

func (s *Storage) resolveUSBDrive(driveName string) (string, error) {
	clean := strings.TrimSpace(driveName)
	if clean == "" || strings.Contains(clean, "/") || strings.Contains(clean, "..") {
		return "", fmt.Errorf("invalid USB drive name")
	}
	full := filepath.Join(s.usbRoot, clean)
	info, err := os.Lstat(full)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("USB drive not available")
	}
	return full, nil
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

func copyFileAtomic(srcPath, dstPath string, mode os.FileMode) error {
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dstPath + ".part"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dstPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func sanitizeFileName(raw string) string {
	// Strip any path separators (Unix or Windows) and control characters.
	raw = strings.ReplaceAll(raw, "\\", "/")
	base := filepath.Base(strings.TrimSpace(raw))
	var b strings.Builder
	for _, r := range base {
		if r < 0x20 || r == 0x7f || r == '/' {
			continue
		}
		b.WriteRune(r)
	}
	res := strings.TrimSpace(b.String())
	if res == "" || res == "." || res == ".." {
		return "file.bin"
	}
	if len(res) > 120 {
		ext := filepath.Ext(res)
		if len(ext) > 16 {
			ext = ""
		}
		res = res[:120-len(ext)] + ext
	}
	return res
}

func guessMimeType(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".txt", ".log", ".csv":
		return "text/plain"
	case ".json", ".jsonl":
		return "application/json"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".mp4":
		return "video/mp4"
	case ".ts":
		return "video/mp2t"
	case ".mp3":
		return "audio/mpeg"
	case ".flac":
		return "audio/flac"
	case ".pdf":
		return "application/pdf"
	case ".zip", ".tgz", ".gz":
		return "application/octet-stream"
	default:
		return "application/octet-stream"
	}
}

func randomID(numBytes int) string {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func freeSpaceBytes(dir string) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0
	}
	return int64(st.Bavail) * int64(st.Bsize)
}
