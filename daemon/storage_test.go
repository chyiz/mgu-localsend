package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestIdentityAndRandomAlias(t *testing.T) {
	dir := t.TempDir()
	id1, err := LoadOrCreateIdentity(dir)
	if err != nil {
		t.Fatalf("LoadOrCreateIdentity: %v", err)
	}
	if len(id1.Fingerprint) != 64 || id1.Fingerprint != strings.ToUpper(id1.Fingerprint) {
		t.Fatalf("unexpected fingerprint: %q", id1.Fingerprint)
	}
	id2, err := LoadOrCreateIdentity(dir)
	if err != nil {
		t.Fatalf("reload identity: %v", err)
	}
	if id1.Fingerprint != id2.Fingerprint {
		t.Fatalf("fingerprint changed across reload: %s != %s", id1.Fingerprint, id2.Fingerprint)
	}

	alias := GenerateRandomAlias()
	if len(strings.Fields(alias)) != 2 {
		t.Fatalf("expected two-word alias, got %q", alias)
	}
}

func TestSettingsStorePerAppTrustAndGlobalAlias(t *testing.T) {
	dir := t.TempDir()
	s, err := LoadSettingsStore(dir)
	if err != nil {
		t.Fatalf("LoadSettingsStore: %v", err)
	}
	snap := s.Snapshot()
	if snap.MinFreeBytes != DefaultMinFreeBytes {
		t.Fatalf("unexpected MinFreeBytes: %+v", snap)
	}
	if len(strings.Fields(snap.Alias)) != 2 {
		t.Fatalf("expected random alias on init, got %q", snap.Alias)
	}

	nextAlias, err := s.RegenerateAlias()
	if err != nil || nextAlias == snap.Alias {
		t.Fatalf("RegenerateAlias: got %q (prev %q), err=%v", nextAlias, snap.Alias, err)
	}

	customAlias, changed, err := s.SetAlias("  BMW M340i  ")
	if err != nil || !changed || customAlias != "BMW M340i" {
		t.Fatalf("SetAlias: got %q changed=%v err=%v", customAlias, changed, err)
	}

	fp := strings.Repeat("AB", 32)
	if err := s.TrustDeviceForApp("localsend", fp, "My iPhone", "iPhone"); err != nil {
		t.Fatalf("TrustDeviceForApp: %v", err)
	}
	if err := s.SetAppAutoAccept("localsend", true); err != nil {
		t.Fatalf("SetAppAutoAccept: %v", err)
	}

	// Trust and auto-accept MUST be isolated per AppID.
	if !s.IsTrustedForApp("localsend", fp) {
		t.Fatalf("expected fp trusted for localsend")
	}
	if s.IsTrustedForApp("cluster_metrics", fp) {
		t.Fatalf("expected fp NOT trusted for cluster_metrics")
	}
	lsAuto, lsTrusted := s.AppSnapshot("localsend")
	cmAuto, cmTrusted := s.AppSnapshot("cluster_metrics")
	if !lsAuto || len(lsTrusted) != 1 || cmAuto || len(cmTrusted) != 0 {
		t.Fatalf("unexpected per-app snapshots: ls=(%v,%d) cm=(%v,%d)", lsAuto, len(lsTrusted), cmAuto, len(cmTrusted))
	}

	// Reload verifies persistence of both global alias and per-app trust scopes.
	s2, err := LoadSettingsStore(dir)
	if err != nil {
		t.Fatalf("reload settings: %v", err)
	}
	if s2.Snapshot().Alias != "BMW M340i" || !s2.IsTrustedForApp("localsend", fp) || s2.IsTrustedForApp("cluster_metrics", fp) {
		t.Fatalf("settings not persisted cleanly: %+v", s2.Snapshot())
	}

	if err := s2.ForgetDeviceForApp("localsend", fp); err != nil {
		t.Fatalf("ForgetDeviceForApp: %v", err)
	}
	if s2.IsTrustedForApp("localsend", fp) {
		t.Fatalf("expected forgotten device to be untrusted")
	}
}

func TestDirectDeliveryDeduplicationAndDiskHeadroom(t *testing.T) {
	dataDir := t.TempDir()
	appDataDir := filepath.Join(t.TempDir(), "oap_12305", "data")
	if err := os.MkdirAll(appDataDir, 0o750); err != nil {
		t.Fatalf("mkdir appDataDir: %v", err)
	}

	settings, err := LoadSettingsStore(dataDir)
	if err != nil {
		t.Fatalf("LoadSettingsStore: %v", err)
	}
	settings.mu.Lock()
	settings.cur.MinFreeBytes = 0
	settings.mu.Unlock()

	st, err := NewStorage(dataDir, settings)
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}

	owner := PeerIdentity{UID: 12305, GID: 12305, AppID: "localsend"}

	stage1 := filepath.Join(st.IncomingTmpDir(), "tmp1")
	_ = os.WriteFile(stage1, []byte("hello bmw"), 0o640)
	d1, err := st.DeliverIncomingFile(stage1, appDataDir, "received", "trip.txt", "text/plain", "Phone", "ab12", owner)
	if err != nil {
		t.Fatalf("DeliverIncomingFile #1: %v", err)
	}
	if _, err := os.Stat(stage1); !os.IsNotExist(err) {
		t.Fatalf("expected staging file cleaned up")
	}
	if d1.FileName != "trip.txt" || d1.Size != 9 || d1.SenderFingerprint != "AB12" || len(d1.SHA256) != 64 {
		t.Fatalf("unexpected DeliveredFile #1: %+v", d1)
	}

	stage2 := filepath.Join(st.IncomingTmpDir(), "tmp2")
	_ = os.WriteFile(stage2, []byte("hello bmw 2"), 0o640)
	d2, err := st.DeliverIncomingFile(stage2, appDataDir, "received", "trip.txt", "", "Phone", "ab12", owner)
	if err != nil {
		t.Fatalf("DeliverIncomingFile #2: %v", err)
	}
	if d2.FileName != "trip (1).txt" || d1.Path == d2.Path {
		t.Fatalf("expected deduplicated filename trip (1).txt, got %+v", d2)
	}

	// Enforce MinFreeBytes headroom check.
	settings.mu.Lock()
	settings.cur.MinFreeBytes = 1 << 60 // 1 EiB -> impossible free space
	settings.mu.Unlock()
	if err := st.CheckSpace(appDataDir, 1024); err == nil {
		t.Fatalf("expected CheckSpace failure when MinFreeBytes exceeds free disk space")
	}
	stage3 := filepath.Join(st.IncomingTmpDir(), "tmp3")
	_ = os.WriteFile(stage3, []byte("blocked"), 0o640)
	if _, err := st.DeliverIncomingFile(stage3, appDataDir, "received", "blocked.txt", "text/plain", "Phone", "ab12", owner); err == nil {
		t.Fatalf("expected DeliverIncomingFile to fail when free space headroom is insufficient")
	}
}

func TestDeliverIncomingFileBlocksSymlinkSwapAndNoOverwrite(t *testing.T) {
	dataDir := t.TempDir()
	oapRoot := t.TempDir()
	outsideDir := t.TempDir()
	appDataDir := filepath.Join(oapRoot, "oap_12305", "data")
	if err := os.MkdirAll(appDataDir, 0o750); err != nil {
		t.Fatalf("mkdir appDataDir: %v", err)
	}

	settings, err := LoadSettingsStore(dataDir)
	if err != nil {
		t.Fatalf("LoadSettingsStore: %v", err)
	}
	settings.mu.Lock()
	settings.cur.MinFreeBytes = 0
	settings.mu.Unlock()
	st, err := NewStorage(dataDir, settings)
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}

	owner := PeerIdentity{UID: 12305, GID: 12305, AppID: "localsend"}
	resolver := &PeerResolver{OAPRoot: oapRoot, MainAppUID: 12201}

	// ValidateReceiveDir succeeds before swap.
	validatedRoot, cleanSub, err := resolver.ValidateReceiveDir(owner, "received")
	if err != nil || validatedRoot != appDataDir || cleanSub != "received" {
		t.Fatalf("ValidateReceiveDir failed: root=%q sub=%q err=%v", validatedRoot, cleanSub, err)
	}

	// Swap destination subdir to a symlink pointing outside appDataDir AFTER validation.
	swappedSub := filepath.Join(appDataDir, "received")
	if err := os.Symlink(outsideDir, swappedSub); err != nil {
		t.Fatalf("symlink swap: %v", err)
	}

	stage1 := filepath.Join(st.IncomingTmpDir(), "swap1")
	_ = os.WriteFile(stage1, []byte("payload"), 0o640)
	if _, err := st.DeliverIncomingFile(stage1, validatedRoot, cleanSub, "escape.txt", "text/plain", "Phone", "ab12", owner); err == nil {
		t.Fatalf("expected DeliverIncomingFile to fail after destination symlink swap")
	}
	// Nothing must be written outside appDataDir and staging must be removed.
	if entries, _ := os.ReadDir(outsideDir); len(entries) != 0 {
		t.Fatalf("expected outsideDir untouched, found %d entries", len(entries))
	}
	if _, err := os.Stat(stage1); !os.IsNotExist(err) {
		t.Fatalf("expected staging file removed after failed delivery")
	}

	// Replace symlink with a real directory, then pre-plant a symlink at target filename pointing outside.
	_ = os.Remove(swappedSub)
	if err := os.MkdirAll(swappedSub, 0o750); err != nil {
		t.Fatalf("mkdir received: %v", err)
	}
	victim := filepath.Join(outsideDir, "victim.txt")
	if err := os.WriteFile(victim, []byte("original-secret"), 0o640); err != nil {
		t.Fatalf("write victim: %v", err)
	}
	if err := os.Symlink(victim, filepath.Join(swappedSub, "trip.txt")); err != nil {
		t.Fatalf("symlink trip.txt: %v", err)
	}

	stage2 := filepath.Join(st.IncomingTmpDir(), "swap2")
	_ = os.WriteFile(stage2, []byte("new-upload"), 0o640)
	del, err := st.DeliverIncomingFile(stage2, validatedRoot, cleanSub, "trip.txt", "text/plain", "Phone", "ab12", owner)
	if err != nil {
		t.Fatalf("DeliverIncomingFile with colliding symlink failed: %v", err)
	}
	if del.FileName != "trip (1).txt" {
		t.Fatalf("expected deduplicated name trip (1).txt, got %+v", del)
	}
	rawVictim, _ := os.ReadFile(victim)
	if string(rawVictim) != "original-secret" {
		t.Fatalf("victim outside file was modified: %q", string(rawVictim))
	}
	// Verify no .part leftovers remain in swappedSub.
	entries, _ := os.ReadDir(swappedSub)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".part.") {
			t.Fatalf("leftover part file found: %s", e.Name())
		}
	}
}

func TestUTF8SafeFileNameAndAppNameSanitization(t *testing.T) {
	fileCases := []string{
		strings.Repeat("日本語", 25) + ".json",
		strings.Repeat("🚗", 40) + ".mp4",
		"invoice_\u202egnp.exe",
		"report\x00\x1f\x7f\u2066name.txt",
		strings.Repeat("a", 130) + "." + strings.Repeat("漢", 10),
		"...",
		"   \u202e\x7f  ",
	}
	for _, in := range fileCases {
		got := sanitizeFileName(in)
		if !utf8.ValidString(got) {
			t.Fatalf("sanitizeFileName(%q) produced invalid UTF-8: %q", in, got)
		}
		if len(got) == 0 || len(got) > 120 {
			t.Fatalf("sanitizeFileName(%q) length out of bounds: %d (%q)", in, len(got), got)
		}
		if strings.ContainsAny(got, "\x00\x1f\x7f\u202e\u2066") {
			t.Fatalf("sanitizeFileName(%q) kept control/bidi chars: %q", in, got)
		}
	}

	appCases := []string{
		strings.Repeat("行車記錄", 10),
		"Dashcam\x7f\u202eSender",
		strings.Repeat("🚙", 12),
	}
	for _, in := range appCases {
		got := sanitizeAppName(in)
		if !utf8.ValidString(got) {
			t.Fatalf("sanitizeAppName(%q) produced invalid UTF-8: %q", in, got)
		}
		if len(got) > 32 {
			t.Fatalf("sanitizeAppName(%q) exceeds 32 bytes: %d (%q)", in, len(got), got)
		}
		if strings.ContainsAny(got, "\x00\x1f\x7f\u202e") {
			t.Fatalf("sanitizeAppName(%q) kept control/bidi chars: %q", in, got)
		}
	}
}

func TestCorruptSettingsBackupAndIdentityPersistenceGuards(t *testing.T) {
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(settingsPath, []byte("{not-valid-json"), 0o640); err != nil {
		t.Fatalf("write corrupt settings: %v", err)
	}
	st, err := LoadSettingsStore(dir)
	if err != nil {
		t.Fatalf("LoadSettingsStore on corrupt json failed: %v", err)
	}
	if st.Snapshot().Alias == "" {
		t.Fatalf("expected reinitialized alias")
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "settings.json.corrupt-*"))
	if len(matches) != 1 {
		t.Fatalf("expected 1 corrupt backup file, got %v", matches)
	}

	// Corrupt cert.pem regenerates cleanly; unreadable cert.pem fails without regenerating (when non-root).
	idDir := t.TempDir()
	id1, err := LoadOrCreateIdentity(idDir)
	if err != nil {
		t.Fatalf("LoadOrCreateIdentity #1: %v", err)
	}
	certPath := filepath.Join(idDir, "cert.pem")
	if err := os.WriteFile(certPath, []byte("not-a-cert"), 0o600); err != nil {
		t.Fatalf("corrupt cert: %v", err)
	}
	id2, err := LoadOrCreateIdentity(idDir)
	if err != nil || id2.Fingerprint == id1.Fingerprint {
		t.Fatalf("expected corrupt cert to regenerate new identity, err=%v same=%v", err, id2 != nil && id2.Fingerprint == id1.Fingerprint)
	}
	if os.Geteuid() != 0 {
		_ = os.Chmod(certPath, 0o000)
		defer os.Chmod(certPath, 0o600)
		if _, err := LoadOrCreateIdentity(idDir); err == nil {
			t.Fatalf("expected unreadable cert.pem to return error rather than regenerating")
		}
	}
}
