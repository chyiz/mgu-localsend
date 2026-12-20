package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	DefaultReceiveSec   = 300               // 5 minutes default receive lease TTL
	DefaultDiscoverySec = 180               // 3 minutes default discovery lease TTL
	DefaultMaxFileBytes = 512 * 1024 * 1024 // 512 MiB default per-file cap
	DefaultMinFreeBytes = 500 * 1024 * 1024 // Always keep >= 500 MiB free on target filesystem
)

// TrustedDevice remembers a previously approved phone/laptop by verified TLS certificate fingerprint.
type TrustedDevice struct {
	Fingerprint string `json:"fingerprint"`
	Alias       string `json:"alias"`
	DeviceModel string `json:"deviceModel,omitempty"`
	AddedAt     int64  `json:"addedAt"`
}

// AppSettings holds per-app isolated trust preferences (keyed by kernel-verified OAP AppID).
type AppSettings struct {
	AutoAcceptTrusted bool                     `json:"autoAcceptTrusted"`
	Trusted           map[string]TrustedDevice `json:"trusted"`
}

// Settings holds persisted daemon preferences: one global car Alias + per-app trust scopes.
type Settings struct {
	Alias        string                 `json:"alias"`
	MinFreeBytes int64                  `json:"minFreeBytes"`
	DebugLog     bool                   `json:"debugLog"`
	Apps         map[string]AppSettings `json:"apps"`
}

// SettingsStore provides thread-safe persisted access to Settings.
type SettingsStore struct {
	mu   sync.RWMutex
	path string
	cur  Settings
}

// LoadSettingsStore loads settings.json or initializes defaults with a fresh random alias.
func LoadSettingsStore(dataDir string) (*SettingsStore, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	p := filepath.Join(dataDir, "settings.json")
	s := &SettingsStore{
		path: p,
		cur: Settings{
			Alias:        GenerateRandomAlias(),
			MinFreeBytes: DefaultMinFreeBytes,
			Apps:         map[string]AppSettings{},
		},
	}

	raw, err := os.ReadFile(p)
	if err == nil {
		var loaded Settings
		if uerr := json.Unmarshal(raw, &loaded); uerr == nil {
			if strings.TrimSpace(loaded.Alias) != "" {
				s.cur.Alias = sanitizeAlias(loaded.Alias)
			}
			if loaded.MinFreeBytes > 0 {
				s.cur.MinFreeBytes = loaded.MinFreeBytes
			}
			s.cur.DebugLog = loaded.DebugLog
			if loaded.Apps != nil {
				for appID, appCfg := range loaded.Apps {
					if appCfg.Trusted == nil {
						appCfg.Trusted = map[string]TrustedDevice{}
					}
					s.cur.Apps[appID] = appCfg
				}
			}
		} else {
			backup := fmt.Sprintf("%s.corrupt-%d", p, time.Now().Unix())
			_ = os.Rename(p, backup)
			dlog.Warnf("settings.json corrupt (%v); backed up to %s and reinitialized", uerr, backup)
			_ = s.saveLocked()
		}
	} else if os.IsNotExist(err) {
		_ = s.saveLocked()
	} else {
		return nil, fmt.Errorf("read settings.json: %w", err)
	}

	return s, nil
}

// isBidiControl reports whether r is a Unicode bidirectional override/isolate/mark character.
func isBidiControl(r rune) bool {
	return (r >= 0x202A && r <= 0x202E) ||
		(r >= 0x2066 && r <= 0x2069) ||
		r == 0x200E || r == 0x200F || r == 0x061C
}

// truncateUTF8 truncates s to at most maxBytes without splitting a multi-byte UTF-8 rune.
func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	i := maxBytes
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i]
}

// sanitizeDisplayLabel strips control chars (including DEL) and bidi overrides, trims spaces,
// and truncates cleanly on a UTF-8 rune boundary.
func sanitizeDisplayLabel(s string, maxBytes int) string {
	cleaned := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7F || isBidiControl(r) {
			return -1
		}
		return r
	}, s)
	cleaned = strings.TrimSpace(cleaned)
	return strings.TrimSpace(truncateUTF8(cleaned, maxBytes))
}

func sanitizeAlias(a string) string {
	out := sanitizeDisplayLabel(a, 40)
	if out == "" {
		return GenerateRandomAlias()
	}
	return out
}

// Snapshot returns a copy of global settings.
func (s *SettingsStore) Snapshot() Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.snapshotLocked()
}

func (s *SettingsStore) snapshotLocked() Settings {
	cp := Settings{
		Alias:        s.cur.Alias,
		MinFreeBytes: s.cur.MinFreeBytes,
		DebugLog:     s.cur.DebugLog,
		Apps:         make(map[string]AppSettings, len(s.cur.Apps)),
	}
	for appID, appCfg := range s.cur.Apps {
		trCopy := make(map[string]TrustedDevice, len(appCfg.Trusted))
		for fp, td := range appCfg.Trusted {
			trCopy[fp] = td
		}
		cp.Apps[appID] = AppSettings{
			AutoAcceptTrusted: appCfg.AutoAcceptTrusted,
			Trusted:           trCopy,
		}
	}
	return cp
}

// AppSnapshot returns the isolated trust settings and sorted trusted devices for one AppID.
func (s *SettingsStore) AppSnapshot(appID string) (bool, []TrustedDevice) {
	s.mu.RLock()
	appCfg, ok := s.cur.Apps[appID]
	if !ok {
		s.mu.RUnlock()
		return false, []TrustedDevice{}
	}
	list := make([]TrustedDevice, 0, len(appCfg.Trusted))
	for _, td := range appCfg.Trusted {
		list = append(list, td)
	}
	autoAcc := appCfg.AutoAcceptTrusted
	s.mu.RUnlock()

	sort.Slice(list, func(i, j int) bool { return list[i].AddedAt > list[j].AddedAt })
	return autoAcc, list
}

// SetAlias updates the car's global LocalSend alias (callable by any app).
// Returns (alias, changed, err) and skips persisting when unchanged.
func (s *SettingsStore) SetAlias(alias string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := sanitizeAlias(alias)
	if next == s.cur.Alias {
		return s.cur.Alias, false, nil
	}
	s.cur.Alias = next
	if err := s.saveLocked(); err != nil {
		return s.cur.Alias, true, err
	}
	return s.cur.Alias, true, nil
}

// RegenerateAlias assigns a new random LocalSend-style car name (different from the current one).
func (s *SettingsStore) RegenerateAlias() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.cur.Alias
	next := GenerateRandomAlias()
	for i := 0; i < 8 && next == prev; i++ {
		next = GenerateRandomAlias()
	}
	s.cur.Alias = next
	if err := s.saveLocked(); err != nil {
		return s.cur.Alias, err
	}
	return s.cur.Alias, nil
}

// SetDebugLog persists the daemon's verbose diagnostic logging preference.
func (s *SettingsStore) SetDebugLog(enabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cur.DebugLog = enabled
	return s.saveLocked()
}

// SetAppAutoAccept updates AutoAcceptTrusted strictly for the given AppID.
func (s *SettingsStore) SetAppAutoAccept(appID string, enabled bool) error {
	if strings.TrimSpace(appID) == "" {
		return fmt.Errorf("missing app identity")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	appCfg := s.cur.Apps[appID]
	if appCfg.Trusted == nil {
		appCfg.Trusted = map[string]TrustedDevice{}
	}
	appCfg.AutoAcceptTrusted = enabled
	s.cur.Apps[appID] = appCfg
	return s.saveLocked()
}

// TrustDeviceForApp records a verified TLS client certificate fingerprint as trusted strictly for appID.
func (s *SettingsStore) TrustDeviceForApp(appID, fingerprint, alias, model string) error {
	fp := strings.ToUpper(strings.TrimSpace(fingerprint))
	if fp == "" || strings.TrimSpace(appID) == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	appCfg := s.cur.Apps[appID]
	if appCfg.Trusted == nil {
		appCfg.Trusted = map[string]TrustedDevice{}
	}
	appCfg.Trusted[fp] = TrustedDevice{
		Fingerprint: fp,
		Alias:       strings.TrimSpace(alias),
		DeviceModel: strings.TrimSpace(model),
		AddedAt:     time.Now().UnixMilli(),
	}
	s.cur.Apps[appID] = appCfg
	return s.saveLocked()
}

// ForgetDeviceForApp removes a trusted device fingerprint (or "*" for all) strictly from appID's trust list.
func (s *SettingsStore) ForgetDeviceForApp(appID, fingerprint string) error {
	if strings.TrimSpace(appID) == "" {
		return fmt.Errorf("missing app identity")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	appCfg, ok := s.cur.Apps[appID]
	if !ok || appCfg.Trusted == nil {
		return nil
	}
	if fingerprint == "*" {
		appCfg.Trusted = map[string]TrustedDevice{}
	} else {
		delete(appCfg.Trusted, strings.ToUpper(strings.TrimSpace(fingerprint)))
	}
	s.cur.Apps[appID] = appCfg
	return s.saveLocked()
}

// IsTrustedForApp checks if a verified fingerprint is trusted specifically by appID.
func (s *SettingsStore) IsTrustedForApp(appID, fingerprint string) bool {
	fp := strings.ToUpper(strings.TrimSpace(fingerprint))
	if fp == "" || strings.TrimSpace(appID) == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	appCfg, ok := s.cur.Apps[appID]
	if !ok || appCfg.Trusted == nil {
		return false
	}
	_, trusted := appCfg.Trusted[fp]
	return trusted
}

func (s *SettingsStore) saveLocked() error {
	raw, err := json.MarshalIndent(s.cur, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(s.path, append(raw, '\n'), 0o640)
}
