package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	DefaultAutoOffSec    = 300               // 5 minutes
	DefaultMaxSpoolBytes = 200 * 1024 * 1024 // 200 MiB across inbox + outbox
	DefaultMinFreeBytes  = 500 * 1024 * 1024 // Always keep >= 500 MiB free on /var/opt
)

// TrustedDevice remembers a previously approved phone/laptop by certificate fingerprint.
type TrustedDevice struct {
	Fingerprint string `json:"fingerprint"`
	Alias       string `json:"alias"`
	DeviceModel string `json:"deviceModel,omitempty"`
	AddedAt     int64  `json:"addedAt"`
}

// Settings holds persisted user preferences for mgu-localsend.
type Settings struct {
	Alias             string                   `json:"alias"`
	AutoOffSec        int                      `json:"autoOffSec"`
	AutoAcceptTrusted bool                     `json:"autoAcceptTrusted"`
	Trusted           map[string]TrustedDevice `json:"trusted"`
	MaxSpoolBytes     int64                    `json:"maxSpoolBytes"`
	MinFreeBytes      int64                    `json:"minFreeBytes"`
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
			Alias:             GenerateRandomAlias(),
			AutoOffSec:        DefaultAutoOffSec,
			AutoAcceptTrusted: false,
			Trusted:           map[string]TrustedDevice{},
			MaxSpoolBytes:     DefaultMaxSpoolBytes,
			MinFreeBytes:      DefaultMinFreeBytes,
		},
	}

	raw, err := os.ReadFile(p)
	if err == nil {
		var loaded Settings
		if json.Unmarshal(raw, &loaded) == nil {
			if strings.TrimSpace(loaded.Alias) != "" {
				s.cur.Alias = sanitizeAlias(loaded.Alias)
			}
			if isAllowedAutoOff(loaded.AutoOffSec) {
				s.cur.AutoOffSec = loaded.AutoOffSec
			}
			s.cur.AutoAcceptTrusted = loaded.AutoAcceptTrusted
			if loaded.Trusted != nil {
				s.cur.Trusted = loaded.Trusted
			}
			if loaded.MaxSpoolBytes > 0 {
				s.cur.MaxSpoolBytes = loaded.MaxSpoolBytes
			}
			if loaded.MinFreeBytes > 0 {
				s.cur.MinFreeBytes = loaded.MinFreeBytes
			}
		}
	} else {
		// First boot: persist the generated random alias so it stays consistent.
		_ = s.saveLocked()
	}

	return s, nil
}

func isAllowedAutoOff(sec int) bool {
	return sec == 180 || sec == 300 || sec == 600
}

func sanitizeAlias(a string) string {
	a = strings.TrimSpace(a)
	if len(a) > 40 {
		a = a[:40]
	}
	if a == "" {
		return GenerateRandomAlias()
	}
	return a
}

// Snapshot returns a copy of current settings.
func (s *SettingsStore) Snapshot() Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := s.cur
	cp.Trusted = make(map[string]TrustedDevice, len(s.cur.Trusted))
	for k, v := range s.cur.Trusted {
		cp.Trusted[k] = v
	}
	return cp
}

// Update modifies settings fields if non-nil and persists atomically.
func (s *SettingsStore) Update(alias *string, autoOffSec *int, autoAcceptTrusted *bool) (Settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if alias != nil {
		s.cur.Alias = sanitizeAlias(*alias)
	}
	if autoOffSec != nil {
		if !isAllowedAutoOff(*autoOffSec) {
			return s.cur, fmt.Errorf("autoOffSec must be 180, 300, or 600")
		}
		s.cur.AutoOffSec = *autoOffSec
	}
	if autoAcceptTrusted != nil {
		s.cur.AutoAcceptTrusted = *autoAcceptTrusted
	}
	if err := s.saveLocked(); err != nil {
		return s.cur, err
	}
	return s.snapshotLocked(), nil
}

// RegenerateAlias assigns a new random LocalSend-style name (different from the current one).
func (s *SettingsStore) RegenerateAlias() (Settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.cur.Alias
	next := GenerateRandomAlias()
	for i := 0; i < 8 && next == prev; i++ {
		next = GenerateRandomAlias()
	}
	s.cur.Alias = next
	if err := s.saveLocked(); err != nil {
		return s.cur, err
	}
	return s.snapshotLocked(), nil
}

// TrustDevice records a peer fingerprint as trusted.
func (s *SettingsStore) TrustDevice(fingerprint, alias, model string) error {
	fp := strings.ToUpper(strings.TrimSpace(fingerprint))
	if fp == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur.Trusted == nil {
		s.cur.Trusted = map[string]TrustedDevice{}
	}
	s.cur.Trusted[fp] = TrustedDevice{
		Fingerprint: fp,
		Alias:       strings.TrimSpace(alias),
		DeviceModel: strings.TrimSpace(model),
		AddedAt:     time.Now().UnixMilli(),
	}
	return s.saveLocked()
}

// ForgetDevice removes a trusted device by fingerprint (or all if fingerprint == "*").
func (s *SettingsStore) ForgetDevice(fingerprint string) (Settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if fingerprint == "*" {
		s.cur.Trusted = map[string]TrustedDevice{}
	} else {
		delete(s.cur.Trusted, strings.ToUpper(strings.TrimSpace(fingerprint)))
	}
	if err := s.saveLocked(); err != nil {
		return s.cur, err
	}
	return s.snapshotLocked(), nil
}

// IsTrusted checks if a fingerprint is in the trusted list.
func (s *SettingsStore) IsTrusted(fingerprint string) bool {
	fp := strings.ToUpper(strings.TrimSpace(fingerprint))
	if fp == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.cur.Trusted[fp]
	return ok
}

func (s *SettingsStore) snapshotLocked() Settings {
	cp := s.cur
	cp.Trusted = make(map[string]TrustedDevice, len(s.cur.Trusted))
	for k, v := range s.cur.Trusted {
		cp.Trusted[k] = v
	}
	return cp
}

func (s *SettingsStore) saveLocked() error {
	data, err := json.MarshalIndent(s.cur, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeFileAtomic(s.path, data, 0o600)
}
