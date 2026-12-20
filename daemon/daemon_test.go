package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	lgmodel "github.com/bethropolis/localgo/pkg/model"
	lgsend "github.com/bethropolis/localgo/pkg/send"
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

func TestNFTFirewallEnableEnsureDisable(t *testing.T) {
	var mu sync.Mutex
	inChain := ""
	outChain := ""
	var inserted []string
	var deleted []string

	mockRunner := func(stdin string, args ...string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		joined := strings.Join(args, " ")
		switch {
		case joined == "list table ip filter":
			return "table ip filter {}", nil
		case joined == "-a list chain ip filter input":
			return inChain, nil
		case joined == "-a list chain ip filter output":
			return outChain, nil
		case joined == "-f -":
			for _, line := range strings.Split(strings.TrimSpace(stdin), "\n") {
				if strings.HasPrefix(line, "insert ") {
					inserted = append(inserted, line)
					if strings.Contains(line, " filter input ") {
						inChain += line + " # handle 101\n"
					}
					if strings.Contains(line, " filter output ") {
						outChain += line + " # handle 201\n"
					}
				} else if strings.HasPrefix(line, "delete ") {
					deleted = append(deleted, line)
					if strings.Contains(line, " filter input ") {
						inChain = ""
					}
					if strings.Contains(line, " filter output ") {
						outChain = ""
					}
				}
			}
			return "", nil
		}
		return "", nil
	}

	fw := NewNFTFirewall("wlan_bridge", 53317, mockRunner)
	if err := fw.Enable(); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if len(inserted) != 5 {
		t.Fatalf("expected 5 nft rules inserted, got %d: %v", len(inserted), inserted)
	}
	if err := fw.Ensure(); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if len(inserted) != 5 {
		t.Fatalf("Ensure unexpectedly re-inserted rules: %d", len(inserted))
	}

	inChain = ""
	outChain = ""
	if err := fw.Ensure(); err != nil {
		t.Fatalf("Ensure after reload: %v", err)
	}
	if len(inserted) != 10 {
		t.Fatalf("expected Ensure to re-insert 5 rules after reload, got total %d", len(inserted))
	}

	if err := fw.Disable(); err != nil {
		t.Fatalf("Disable: %v", err)
	}
	if len(deleted) == 0 || inChain != "" || outChain != "" {
		t.Fatalf("expected all rules deleted, deleted=%v in=%q out=%q", deleted, inChain, outChain)
	}
}

func TestParseARPTable(t *testing.T) {
	sample := `IP address       HW type     Flags       HW address            Mask     Device
160.48.199.16    0x1         0x2         02:00:00:00:00:01     *        vlan73
172.16.222.105   0x1         0x2         02:00:00:00:00:02     *        wlan_bridge
172.16.222.106   0x1         0x2         02:00:00:00:00:03     *        wlan_bridge
172.16.222.107   0x1         0x0         00:00:00:00:00:00     *        wlan_bridge
`
	ips := parseARPTable(sample, "wlan_bridge")
	if len(ips) != 2 || ips[0] != "172.16.222.105" || ips[1] != "172.16.222.106" {
		t.Fatalf("unexpected ARP parse result: %v", ips)
	}
}

func TestPeerSandboxValidation(t *testing.T) {
	oapRoot := t.TempDir()
	usbRoot := t.TempDir()

	appAData := filepath.Join(oapRoot, "oap_12301", "data")
	appBData := filepath.Join(oapRoot, "oap_12302", "data")
	usbDrive := filepath.Join(usbRoot, "BMW_USB")
	_ = os.MkdirAll(appAData, 0o755)
	_ = os.MkdirAll(appBData, 0o755)
	_ = os.MkdirAll(usbDrive, 0o755)

	fileA := filepath.Join(appAData, "capture.jsonl")
	fileB := filepath.Join(appBData, "secret.json")
	usbFile := filepath.Join(usbDrive, "route.gpx")
	_ = os.WriteFile(fileA, []byte("{}\n"), 0o644)
	_ = os.WriteFile(fileB, []byte("secret"), 0o644)
	_ = os.WriteFile(usbFile, []byte("<gpx/>"), 0o644)

	escapeLink := filepath.Join(appAData, "escape.json")
	_ = os.Symlink(fileB, escapeLink)
	escapeDirLink := filepath.Join(appAData, "linked_dir")
	_ = os.Symlink(appBData, escapeDirLink)

	resolver := &PeerResolver{OAPRoot: oapRoot, MainAppUID: 12201, USBRoot: usbRoot}
	peerA := PeerIdentity{UID: 12301, GID: 12301, AppID: "hybrid_capture"}

	if _, _, err := resolver.ValidateReadableFile(peerA, fileA, false); err != nil {
		t.Fatalf("expected own data file allowed, got: %v", err)
	}
	if _, _, err := resolver.ValidateReadableFile(peerA, usbFile, true); err != nil {
		t.Fatalf("expected USB file allowed when allowUSB=true, got: %v", err)
	}
	if _, _, err := resolver.ValidateReadableFile(peerA, usbFile, false); err == nil {
		t.Fatalf("expected USB file rejected when allowUSB=false")
	}
	if _, _, err := resolver.ValidateReadableFile(peerA, fileB, true); err == nil {
		t.Fatalf("expected other app's file to be rejected")
	}
	if _, _, err := resolver.ValidateReadableFile(peerA, escapeLink, true); err == nil {
		t.Fatalf("expected symlink escape to be rejected")
	}

	// ValidateReceiveDir tests
	defRoot, defSub, err := resolver.ValidateReceiveDir(peerA, "")
	if err != nil || defSub != "received" || !strings.HasSuffix(defRoot, filepath.Join("oap_12301", "data")) {
		t.Fatalf("expected default received subdir, got root=%q sub=%q err=%v", defRoot, defSub, err)
	}
	nestedRoot, nestedSub, err := resolver.ValidateReceiveDir(peerA, "imports/layouts")
	if err != nil || nestedSub != "imports/layouts" || !strings.HasSuffix(nestedRoot, filepath.Join("oap_12301", "data")) {
		t.Fatalf("expected valid nested receive dir, got root=%q sub=%q err=%v", nestedRoot, nestedSub, err)
	}
	for _, bad := range []string{"..", "../../etc", "/tmp/evil", "linked_dir", "linked_dir/sub", `foo\bar`} {
		if _, _, err := resolver.ValidateReceiveDir(peerA, bad); err == nil {
			t.Fatalf("expected ValidateReceiveDir to reject %q", bad)
		}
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

func TestSendFileFromPinnedFDResistsSymlinkSwap(t *testing.T) {
	mn := newMemNet()
	dirA := t.TempDir()
	dirB := t.TempDir()

	dA, cleanA := startTestDaemon(t, dirA, &spyFirewall{}, mn, 54081, 0, nil)
	defer cleanA()
	dB, cleanB := startTestDaemon(t, dirB, &spyFirewall{}, mn, 54082, 0, nil)
	defer cleanB()

	peerA := PeerIdentity{UID: 12301, GID: 12301, AppID: "sender_app"}
	peerB := PeerIdentity{UID: 12305, GID: 12305, AppID: "localsend"}
	eventsA := make(chan IPCResponse, 32)
	eventsB := make(chan IPCResponse, 32)
	connA := newTestRPCClientWithEvents(t, dA, peerA, eventsA)
	defer connA.Close()
	connB := newTestRPCClientWithEvents(t, dB, peerB, eventsB)
	defer connB.Close()

	// Create an authorized file in peerA's data dir and a secret file in another app's data dir.
	appAData := filepath.Join(dirA, "oap", "oap_12301", "data")
	otherData := filepath.Join(dirA, "oap", "oap_12399", "data")
	_ = os.MkdirAll(otherData, 0o750)
	safePath := filepath.Join(appAData, "public.txt")
	secretPath := filepath.Join(otherData, "secret.txt")
	if err := os.WriteFile(safePath, []byte("authorized-app-bytes"), 0o640); err != nil {
		t.Fatalf("write safe: %v", err)
	}
	if err := os.WriteFile(secretPath, []byte("OTHER-APP-SECRET-DO-NOT-LEAK"), 0o640); err != nil {
		t.Fatalf("write secret: %v", err)
	}

	if r := connA.call(t, IPCRequest{Op: "start_discovery", DurationSec: 60}); !r.OK {
		t.Fatalf("A start_discovery: %+v", r)
	}
	if r := connB.call(t, IPCRequest{Op: "start_receive", DurationSec: 60, DestSubdir: "received"}); !r.OK {
		t.Fatalf("B start_receive: %+v", r)
	}

	if err := dA.discovery.ProbePeer("https", "127.0.0.1", 54082); err != nil {
		t.Fatalf("ProbePeer A->B: %v", err)
	}
	peersA := dA.discovery.Peers()
	if len(peersA) != 1 {
		t.Fatalf("expected 1 peer on A, got %+v", peersA)
	}

	if r := connA.call(t, IPCRequest{Op: "send_file", PeerID: peersA[0].ID, Path: safePath}); !r.OK {
		t.Fatalf("A send_file: %+v", r)
	}

	// Wait until B receives the incoming prompt (transfer has NOT started uploading yet).
	var pendingID string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pend, _ := dB.proto.SnapshotStatus()
		if pend != nil {
			pendingID = pend.TransferID
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if pendingID == "" {
		t.Fatalf("B never received pending prompt")
	}

	// Swap safePath -> symlink to other app's secret file BEFORE receiver accepts!
	if err := os.Remove(safePath); err != nil {
		t.Fatalf("remove safePath: %v", err)
	}
	if err := os.Symlink(secretPath, safePath); err != nil {
		t.Fatalf("symlink swap: %v", err)
	}

	// Now B accepts the transfer.
	if r := connB.call(t, IPCRequest{Op: "respond_incoming", TransferID: pendingID, Accept: true}); !r.OK {
		t.Fatalf("B accept: %+v", r)
	}

	// Wait for B's transfer_done and verify delivered contents came from the original pinned fd.
	var delivered DeliveredFile
	waitDone := time.After(5 * time.Second)
	for delivered.Path == "" {
		select {
		case ev := <-eventsB:
			if ev.Type == "transfer_done" {
				if !ev.OK || len(ev.Files) != 1 {
					t.Fatalf("unexpected B transfer_done: %+v", ev)
				}
				delivered = ev.Files[0]
			}
		case <-waitDone:
			t.Fatalf("timed out waiting for B transfer_done")
		}
	}
	got, err := os.ReadFile(delivered.Path)
	if err != nil {
		t.Fatalf("read delivered file: %v", err)
	}
	if string(got) != "authorized-app-bytes" {
		t.Fatalf("S-2 regression: delivered bytes = %q, want %q", string(got), "authorized-app-bytes")
	}
}

type spyFirewall struct {
	mu           sync.Mutex
	enableCount  int
	disableCount int
	active       bool
}

func (f *spyFirewall) Enable() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enableCount++
	f.active = true
	return nil
}

func (f *spyFirewall) Ensure() error { return nil }

func (f *spyFirewall) Disable() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.disableCount++
	f.active = false
	return nil
}

func (f *spyFirewall) isActive() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.active
}

func TestDiscoveryOnlyRejectsInboundUploadsAndGlobalAliasWorksFromAnyApp(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	fwA := &spyFirewall{}
	fwB := &spyFirewall{}
	mn := newMemNet()

	daemonA, cleanupA := startTestDaemon(t, dirA, fwA, mn, 54005, 5*time.Second, nil)
	defer cleanupA()
	daemonB, cleanupB := startTestDaemon(t, dirB, fwB, mn, 54006, 5*time.Second, nil)
	defer cleanupB()

	senderEvs := make(chan IPCResponse, 32)
	connA := newTestRPCClientWithEvents(t, daemonA, PeerIdentity{UID: 12301, GID: 12301, PID: os.Getpid(), AppID: "dashcam_sender"}, senderEvs)
	defer connA.Close()
	connB := newTestRPCClientAs(t, daemonB, PeerIdentity{UID: 12302, GID: 12302, PID: os.Getpid(), AppID: "cluster_metrics"})
	defer connB.Close()

	// Non-localsend app CAN update global alias & random name.
	newName := "Track Day M2"
	aliasResp := connB.call(t, IPCRequest{Op: "set_alias", Alias: &newName})
	if !aliasResp.OK || aliasResp.State.Alias != "Track Day M2" {
		t.Fatalf("expected set_alias allowed from non-localsend app, got %+v", aliasResp)
	}
	randResp := connB.call(t, IPCRequest{Op: "new_random_name"})
	if !randResp.OK || randResp.State.Alias == "Track Day M2" {
		t.Fatalf("expected new_random_name allowed from non-localsend app, got %+v", randResp)
	}

	// Both start discovery ONLY (nobody holds a Receive Lease on B).
	stA := connA.call(t, IPCRequest{Op: "start_discovery", DurationSec: 120})
	stB := connB.call(t, IPCRequest{Op: "start_discovery", DurationSec: 120})
	if !stA.OK || !stA.State.Discovering || stA.State.Receiving || !stB.OK || stB.State.Receiving {
		t.Fatalf("start_discovery unexpected state: A=%+v B=%+v", stA, stB)
	}

	if err := daemonA.discovery.ProbePeer("https", "127.0.0.1", stB.State.Port); err != nil {
		t.Fatalf("ProbePeer A->B: %v", err)
	}
	peersA := daemonA.discovery.Peers()
	if len(peersA) != 1 || peersA[0].DeviceModel != "BMW iDrive" {
		t.Fatalf("expected B advertised as 'BMW iDrive' in discovery-only mode, got %+v", peersA)
	}

	appAData := filepath.Join(dirA, "oap", "oap_12301", "data")
	_ = os.MkdirAll(appAData, 0o755)
	sample := filepath.Join(appAData, "clip.mp4")
	_ = os.WriteFile(sample, []byte("video-bytes"), 0o644)

	if r := connA.call(t, IPCRequest{Op: "send_file", PeerID: peersA[0].ID, Path: sample}); !r.OK {
		t.Fatalf("send_file dispatch failed: %+v", r)
	}

	// B must auto-reject /prepare-upload with 403 since no Receive Lease is open!
	doneEv := waitTransferDoneEvent(t, senderEvs)
	if doneEv.OK || doneEv.Transfer == nil || doneEv.Transfer.State != "error" || !strings.Contains(doneEv.Transfer.Error, "Declined") {
		t.Fatalf("expected discovery-only B to reject upload with Declined, got %+v (tr=%+v)", doneEv, doneEv.Transfer)
	}
	sb := connB.call(t, IPCRequest{Op: "state"})
	if sb.State.PendingIncoming != nil {
		t.Fatalf("discovery-only daemon must never create PendingIncoming prompt: %+v", sb.State.PendingIncoming)
	}

	connA.call(t, IPCRequest{Op: "stop_discovery"})
	connB.call(t, IPCRequest{Op: "stop_discovery"})
	if fwA.isActive() || fwB.isActive() {
		t.Fatalf("expected firewalls disabled after stop_discovery")
	}
}

func TestEndToEndDirectAppReceivePerAppAutoAcceptAndLifecycle(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	fwA := &spyFirewall{}
	fwB := &spyFirewall{}

	idleExited := make(chan struct{}, 1)
	mn := newMemNet()
	daemonA, cleanupA := startTestDaemon(t, dirA, fwA, mn, 54001, 200*time.Millisecond, func() {
		select {
		case idleExited <- struct{}{}:
		default:
		}
	})
	defer cleanupA()

	daemonB, cleanupB := startTestDaemon(t, dirB, fwB, mn, 54002, 5*time.Second, nil)
	defer cleanupB()

	select {
	case <-idleExited:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected daemonA to trigger idle auto-exit with 0 clients")
	}

	cleanupA()
	daemonA, cleanupA = startTestDaemon(t, dirA, fwA, mn, 54001, 5*time.Second, nil)
	defer cleanupA()

	if fwA.isActive() || fwB.isActive() {
		t.Fatalf("firewalls must start off before any session lease")
	}

	appAData := filepath.Join(dirA, "oap", "oap_12301", "data")
	_ = os.MkdirAll(appAData, 0o755)
	samplePath := filepath.Join(appAData, "capture.jsonl")
	sampleData := []byte("{\"ts\":1,\"ice\":false,\"speed\":62}\n")
	_ = os.WriteFile(samplePath, sampleData, 0o644)

	evsB := make(chan IPCResponse, 64)
	connA := newTestRPCClientAs(t, daemonA, PeerIdentity{UID: 12301, GID: 12301, PID: os.Getpid(), AppID: "hybrid_capture"})
	defer connA.Close()
	connB := newTestRPCClientWithEvents(t, daemonB, PeerIdentity{UID: 12305, GID: 12305, PID: os.Getpid(), AppID: "localsend"}, evsB)
	defer connB.Close()

	stA := connA.call(t, IPCRequest{Op: "start_discovery", DurationSec: 180})
	stB := connB.call(t, IPCRequest{Op: "start_receive", DurationSec: 300, DestSubdir: "received", AppName: "LocalSend"})
	if !stA.OK || !stA.State.Active || !stB.OK || !stB.State.Receiving || stB.State.ReceiveOwner != "self" {
		t.Fatalf("session start failed: A=%+v B=%+v", stA, stB)
	}
	if !fwA.isActive() || !fwB.isActive() {
		t.Fatalf("expected firewalls active during session")
	}

	if err := daemonA.discovery.ProbePeer("https", "127.0.0.1", stB.State.Port); err != nil {
		t.Fatalf("mTLS /register A->B failed: %v", err)
	}
	peersA := daemonA.discovery.Peers()
	if len(peersA) != 1 || peersA[0].Fingerprint != daemonB.identity.Fingerprint || peersA[0].DeviceModel != "BMW · LocalSend" {
		t.Fatalf("expected B with DeviceModel 'BMW · LocalSend', got %+v", peersA)
	}

	// 1. Send file A -> B while B is in default "Always Ask" mode.
	drainEvents(evsB)
	if r := connA.call(t, IPCRequest{Op: "send_file", PeerID: peersA[0].ID, Path: samplePath}); !r.OK {
		t.Fatalf("send_file failed: %+v", r)
	}

	pendingID := waitPendingTransferID(t, connB)
	if r := connB.call(t, IPCRequest{Op: "respond_incoming", TransferID: pendingID, Accept: true}); !r.OK {
		t.Fatalf("respond_incoming accept failed: %+v", r)
	}

	doneB := waitTransferDoneEvent(t, evsB)
	if !doneB.OK || len(doneB.Files) != 1 {
		t.Fatalf("expected inbound transfer_done with 1 DeliveredFile on B, got %+v", doneB)
	}
	wantDir := filepath.Join(dirB, "oap", "oap_12305", "data", "received")
	if filepath.Dir(doneB.Files[0].Path) != wantDir {
		t.Fatalf("expected file delivered directly into %q, got %q", wantDir, doneB.Files[0].Path)
	}
	gotBytes, err := os.ReadFile(doneB.Files[0].Path)
	if err != nil || !bytes.Equal(gotBytes, sampleData) {
		t.Fatalf("delivered file mismatch: got %q want %q err=%v", gotBytes, sampleData, err)
	}
	if !daemonB.settings.IsTrustedForApp("localsend", daemonA.identity.Fingerprint) {
		t.Fatalf("expected A trusted for localsend after Accept")
	}
	if daemonB.settings.IsTrustedForApp("other_app", daemonA.identity.Fingerprint) {
		t.Fatalf("trust must NOT leak to other apps")
	}

	// 2. Enable per-app Auto-Accept on B -> second transfer delivers automatically without prompt!
	yes := true
	if r := connB.call(t, IPCRequest{Op: "set_auto_accept", AutoAccept: &yes}); !r.OK || !r.State.AutoAcceptTrusted {
		t.Fatalf("set_auto_accept(true) failed: %+v", r)
	}
	drainEvents(evsB)
	if r := connA.call(t, IPCRequest{Op: "send_file", PeerID: peersA[0].ID, Path: samplePath}); !r.OK {
		t.Fatalf("second send_file failed: %+v", r)
	}
	doneB2 := waitTransferDoneEvent(t, evsB)
	if !doneB2.OK || len(doneB2.Files) != 1 || doneB2.Files[0].FileName != "capture (1).jsonl" {
		t.Fatalf("expected auto-accepted deduplicated file capture (1).jsonl, got %+v", doneB2)
	}

	// 3. Disable Auto-Accept -> Decline leaves no 3rd file.
	no := false
	if r := connB.call(t, IPCRequest{Op: "set_auto_accept", AutoAccept: &no}); !r.OK {
		t.Fatalf("set_auto_accept(false) failed: %+v", r)
	}
	if r := connA.call(t, IPCRequest{Op: "send_file", PeerID: peersA[0].ID, Path: samplePath}); !r.OK {
		t.Fatalf("third send_file failed: %+v", r)
	}
	pendingID = waitPendingTransferID(t, connB)
	if r := connB.call(t, IPCRequest{Op: "respond_incoming", TransferID: pendingID, Accept: false}); !r.OK {
		t.Fatalf("decline failed: %+v", r)
	}
	time.Sleep(120 * time.Millisecond)
	entries, _ := os.ReadDir(wantDir)
	if len(entries) != 2 {
		t.Fatalf("expected still 2 files in %s after decline, got %d", wantDir, len(entries))
	}

	// 4. Stop leases -> firewalls disabled immediately.
	connA.call(t, IPCRequest{Op: "stop_discovery"})
	connB.call(t, IPCRequest{Op: "stop_receive"})
	waitCondition(t, 2*time.Second, "firewalls disabled", func() bool {
		return !fwA.isActive() && !fwB.isActive()
	})
}

func TestExclusiveReceivePreemptionLockoutDrainingAndDiagnostics(t *testing.T) {
	dirB := t.TempDir()
	fwB := &spyFirewall{}
	mn := newMemNet()

	daemonB, cleanupB := startTestDaemon(t, dirB, fwB, mn, 54032, 5*time.Second, nil)
	defer cleanupB()

	senderID, err := LoadOrCreateIdentity(t.TempDir())
	if err != nil {
		t.Fatalf("LoadOrCreateIdentity sender: %v", err)
	}
	senderHTTP := newMemMTLSClient(t, senderID, mn)

	evsApp1 := make(chan IPCResponse, 64)
	evsApp2 := make(chan IPCResponse, 64)
	evsLS := make(chan IPCResponse, 64)

	connApp1 := newTestRPCClientWithEvents(t, daemonB, PeerIdentity{UID: 12301, GID: 12301, PID: 101, AppID: "cluster_metrics"}, evsApp1)
	defer connApp1.Close()
	connApp2 := newTestRPCClientWithEvents(t, daemonB, PeerIdentity{UID: 12302, GID: 12302, PID: 102, AppID: "hybrid_capture"}, evsApp2)
	defer connApp2.Close()
	connLS := newTestRPCClientWithEvents(t, daemonB, PeerIdentity{UID: 12305, GID: 12305, PID: 105, AppID: "localsend"}, evsLS)
	defer connLS.Close()

	// 1. App1 acquires exclusive Receive Lease with extension filter [".json"].
	r1 := connApp1.call(t, IPCRequest{
		Op:               "start_receive",
		DurationSec:      300,
		DestSubdir:       "imports",
		AppName:          "Cluster Metrics",
		AcceptExtensions: []string{".json"},
	})
	if !r1.OK || !r1.State.Receiving || r1.State.ReceiveOwner != "self" {
		t.Fatalf("App1 start_receive failed: %+v", r1)
	}
	baseURL := fmt.Sprintf("https://127.0.0.1:%d", r1.State.Port)

	// Disallowed .mp4 extension MUST be auto-rejected with HTTP 403 and no prompt!
	statusMP4, _, _ := postPrepareUpload(t, senderHTTP, baseURL, "Phone", senderID.Fingerprint, "clip.mp4", 128, "video/mp4")
	if statusMP4 != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed .mp4 extension, got %d", statusMP4)
	}
	if s := connApp1.call(t, IPCRequest{Op: "state"}); s.State.PendingIncoming != nil {
		t.Fatalf("disallowed extension must not create prompt: %+v", s.State.PendingIncoming)
	}

	// Allowed .json creates a pending prompt ONLY visible to App1.
	prepErrCh := make(chan int, 1)
	go func() {
		code, _, _ := postPrepareUpload(t, senderHTTP, baseURL, "Phone", senderID.Fingerprint, "layout.json", 16, "application/json")
		prepErrCh <- code
	}()
	pendID1 := waitPendingTransferID(t, connApp1)

	// Privacy & ownership enforcement: App2 must NOT see App1's PendingIncoming and gets 403 on respond/cancel.
	sApp2 := connApp2.call(t, IPCRequest{Op: "state"})
	if sApp2.State.PendingIncoming != nil || sApp2.State.ReceiveOwner != "other" {
		t.Fatalf("App2 must not see App1 pending prompt: %+v", sApp2.State)
	}
	if bad := connApp2.call(t, IPCRequest{Op: "respond_incoming", TransferID: pendID1, Accept: true}); bad.OK || bad.Status != 403 {
		t.Fatalf("expected 403 when non-owner calls respond_incoming, got %+v", bad)
	}
	if bad := connApp2.call(t, IPCRequest{Op: "cancel_transfer"}); bad.OK || bad.Status != 403 {
		t.Fatalf("expected 403 when non-owner calls cancel_transfer on pending prompt, got %+v", bad)
	}

	// 2. While App1 has a waiting incoming prompt, App2 must NOT preempt (409).
	if blocked := connApp2.call(t, IPCRequest{
		Op:          "start_receive",
		DurationSec: 300,
		DestSubdir:  "traces",
		AppName:     "Hybrid Capture",
	}); blocked.OK || blocked.Status != 409 {
		t.Fatalf("expected 409 when App2 tries to preempt App1's pending prompt, got %+v", blocked)
	}
	// Empty transferId in respond_incoming must be rejected with 400.
	if emptyRes := connApp1.call(t, IPCRequest{Op: "respond_incoming", Accept: false}); emptyRes.OK || emptyRes.Status != 400 {
		t.Fatalf("expected 400 for empty transferId, got %+v", emptyRes)
	}
	// Once App1 declines the pending prompt (window is idle again), App2 can preempt App1!
	if dec := connApp1.call(t, IPCRequest{Op: "respond_incoming", TransferID: pendID1, Accept: false}); !dec.OK {
		t.Fatalf("App1 decline failed: %+v", dec)
	}
	if code := <-prepErrCh; code != http.StatusForbidden {
		t.Fatalf("expected declined pending /prepare-upload to return 403, got %d", code)
	}
	drainEvents(evsApp1)
	r2 := connApp2.call(t, IPCRequest{
		Op:          "start_receive",
		DurationSec: 300,
		DestSubdir:  "traces",
		AppName:     "Hybrid Capture",
	})
	if !r2.OK || !r2.State.Receiving || r2.State.ReceiveOwner != "self" {
		t.Fatalf("App2 preemptive start_receive failed: %+v", r2)
	}
	waitRevokedEvent(t, evsApp1, "preempted")

	// 3. Active inbound transfer -> 409 lockout + Busy projection + Diagnostics + DRAINING background continuation!
	payload := []byte("{\"hybrid\":true,\"soc\":74.5}\n")
	type prepRes struct {
		code      int
		sessionID string
		token     string
	}
	prepCh := make(chan prepRes, 1)
	go func() {
		code, sid, tok := postPrepareUpload(t, senderHTTP, baseURL, "Driver iPhone", senderID.Fingerprint, "trace.jsonl", int64(len(payload)), "application/json")
		prepCh <- prepRes{code: code, sessionID: sid, token: tok}
	}()

	pendID2 := waitPendingTransferID(t, connApp2)
	drainEvents(evsApp1)
	drainEvents(evsApp2)
	drainEvents(evsLS)
	if acc := connApp2.call(t, IPCRequest{Op: "respond_incoming", TransferID: pendID2, Accept: true}); !acc.OK {
		t.Fatalf("App2 accept failed: %+v", acc)
	}
	pr := <-prepCh
	if pr.code != http.StatusOK || pr.sessionID == "" || pr.token == "" {
		t.Fatalf("expected accepted prepare-upload 200 OK, got %+v", pr)
	}

	// Stream the upload body via an io.Pipe so we can deterministically pause mid-upload!
	bodyRd, bodyWr := io.Pipe()
	uploadDoneCh := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/localsend/v2/upload?sessionId=%s&fileId=f1&token=%s", baseURL, pr.sessionID, pr.token), bodyRd)
		req.ContentLength = int64(len(payload))
		resp, err := senderHTTP.Do(req)
		if err != nil {
			uploadDoneCh <- -1
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		uploadDoneCh <- resp.StatusCode
	}()

	// Write first 10 bytes so the upload is actively mid-stream.
	if _, err := bodyWr.Write(payload[:10]); err != nil {
		t.Fatalf("pipe write first chunk: %v", err)
	}

	// Mid-transfer lockout checks:
	// - App1 calling start_receive MUST get 409!
	if lockRcv := connApp1.call(t, IPCRequest{Op: "start_receive"}); lockRcv.OK || lockRcv.Status != 409 {
		t.Fatalf("expected 409 when App1 calls start_receive during App2 transfer, got %+v", lockRcv)
	}
	// - App1 calling send_file MUST get 409!
	app1Data := filepath.Join(dirB, "oap", "oap_12301", "data")
	_ = os.MkdirAll(app1Data, 0o755)
	app1File := filepath.Join(app1Data, "lap.json")
	_ = os.WriteFile(app1File, []byte("{}"), 0o644)
	if lockSend := connApp1.call(t, IPCRequest{Op: "send_file", PeerID: "ANY", Path: app1File}); lockSend.OK || lockSend.Status != 409 {
		t.Fatalf("expected 409 when App1 calls send_file during App2 transfer, got %+v", lockSend)
	}
	// - App1's projected state MUST report Busy=true, ActiveTransfer=nil (no filename leakage!).
	sApp1Busy := connApp1.call(t, IPCRequest{Op: "state"})
	if !sApp1Busy.State.Busy || sApp1Busy.State.ActiveTransfer != nil {
		t.Fatalf("expected App1 Busy=true and ActiveTransfer=nil, got %+v", sApp1Busy.State)
	}
	// - Non-localsend app calling debug_status / debug_force_reset MUST get 403!
	if badDbg := connApp1.call(t, IPCRequest{Op: "debug_status"}); badDbg.OK || badDbg.Status != 403 {
		t.Fatalf("expected 403 for non-localsend debug_status, got %+v", badDbg)
	}
	if badRst := connApp1.call(t, IPCRequest{Op: "debug_force_reset"}); badRst.OK || badRst.Status != 403 {
		t.Fatalf("expected 403 for non-localsend debug_force_reset, got %+v", badRst)
	}
	// - Standalone localsend app calling debug_status SUCCEEDS and sees session owner without filenames.
	dbgResp := connLS.call(t, IPCRequest{Op: "debug_status"})
	if !dbgResp.OK || dbgResp.Debug == nil || dbgResp.Debug.ReceiveLease == nil || dbgResp.Debug.ReceiveLease.OwnerApp != "hybrid_capture" || dbgResp.Debug.ActiveTransfer == nil || dbgResp.Debug.ActiveTransfer.OwnerApp != "hybrid_capture" {
		t.Fatalf("unexpected debug_status snapshot: %+v", dbgResp.Debug)
	}

	// Simulate driver switching from Hybrid Capture to BMW Navigation mid-transfer:
	// App2 calls stop_receive({ ifIdle: true }) -> lease transitions to DRAINING instead of aborting!
	stopIfIdle := connApp2.call(t, IPCRequest{Op: "stop_receive", IfIdle: true})
	if !stopIfIdle.OK || !stopIfIdle.State.Draining || stopIfIdle.State.Receiving {
		t.Fatalf("expected stop_receive(ifIdle=true) to enter Draining=true, got %+v", stopIfIdle.State)
	}
	dbgDrain := connLS.call(t, IPCRequest{Op: "debug_status"})
	if dbgDrain.Debug.ReceiveLease == nil || dbgDrain.Debug.ReceiveLease.State != "draining" {
		t.Fatalf("expected debug_status to report state=draining, got %+v", dbgDrain.Debug.ReceiveLease)
	}

	// Finish streaming the rest of the upload in the background!
	if _, err := bodyWr.Write(payload[10:]); err != nil {
		t.Fatalf("pipe write remaining chunk: %v", err)
	}
	_ = bodyWr.Close()

	if upCode := <-uploadDoneCh; upCode != http.StatusOK {
		t.Fatalf("expected streaming /upload to finish with 200 OK while draining, got %d", upCode)
	}

	// App2 MUST receive unicast transfer_done with the delivered file in oap_12302/data/traces/trace.jsonl.
	doneApp2 := waitTransferDoneEvent(t, evsApp2)
	if !doneApp2.OK || len(doneApp2.Files) != 1 {
		t.Fatalf("expected App2 transfer_done after background drain, got %+v", doneApp2)
	}
	wantTracePath := filepath.Join(dirB, "oap", "oap_12302", "data", "traces", "trace.jsonl")
	if doneApp2.Files[0].Path != wantTracePath {
		t.Fatalf("expected delivered path %q, got %q", wantTracePath, doneApp2.Files[0].Path)
	}
	gotTrace, err := os.ReadFile(wantTracePath)
	if err != nil || !bytes.Equal(gotTrace, payload) {
		t.Fatalf("drained file bytes mismatch: got %q want %q err=%v", gotTrace, payload, err)
	}

	// Neither App1 nor localsend may have received App2's inbound transfer_done event!
	assertNoTransferDone(t, evsApp1, "App1")
	assertNoTransferDone(t, evsLS, "localsend")

	// Once draining completes and no other leases exist, ReceiveLease is released and firewall turns off automatically!
	waitCondition(t, 2*time.Second, "draining lease released and firewall disabled", func() bool {
		st := connApp2.call(t, IPCRequest{Op: "state"})
		return !st.State.Draining && !st.State.Receiving && st.State.ReceiveOwner == "none" && !fwB.isActive()
	})

	// 4. Per-app Auto-Accept isolation:
	// Sender cert was accepted by App2 ("hybrid_capture"), NOT App1 ("cluster_metrics").
	// Even if BOTH enable Auto-Accept, when App1 acquires Receive, sender MUST still prompt App1!
	yes := true
	connApp2.call(t, IPCRequest{Op: "set_auto_accept", AutoAccept: &yes})
	connApp1.call(t, IPCRequest{Op: "set_auto_accept", AutoAccept: &yes})
	r1Again := connApp1.call(t, IPCRequest{Op: "start_receive", DurationSec: 180, DestSubdir: "imports", AppName: "Cluster Metrics"})
	if !r1Again.OK {
		t.Fatalf("App1 second start_receive failed: %+v", r1Again)
	}
	baseURL2 := fmt.Sprintf("https://127.0.0.1:%d", r1Again.State.Port)
	prepIsoCh := make(chan int, 1)
	go func() {
		code, _, _ := postPrepareUpload(t, senderHTTP, baseURL2, "Driver iPhone", senderID.Fingerprint, "dash.json", 4, "application/json")
		prepIsoCh <- code
	}()
	// Must wait in PendingIncoming on App1 rather than auto-accepting!
	_ = waitPendingTransferID(t, connApp1)

	// 5. Test debug_force_reset from standalone localsend app while App1 holds that stuck session!
	drainEvents(evsApp1)
	rst := connLS.call(t, IPCRequest{Op: "debug_force_reset"})
	if !rst.OK || rst.Debug == nil || rst.Debug.SharingActive || rst.Debug.ReceiveLease != nil {
		t.Fatalf("debug_force_reset failed: %+v", rst)
	}
	waitRevokedEvent(t, evsApp1, "reset")
	<-prepIsoCh
	if fwB.isActive() {
		t.Fatalf("expected firewall disabled after debug_force_reset")
	}
}

func TestOutboundMTLSWithMismatchedAcceptableCAs(t *testing.T) {
	dir := t.TempDir()
	settings, err := LoadSettingsStore(dir)
	if err != nil {
		t.Fatalf("LoadSettingsStore: %v", err)
	}
	id, err := LoadOrCreateIdentity(filepath.Join(dir, "identity"))
	if err != nil {
		t.Fatalf("LoadOrCreateIdentity: %v", err)
	}
	st, err := NewStorage(dir, settings)
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}

	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen server key: %v", err)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(42),
		Subject:               pkix.Name{CommonName: "LocalSend User"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, srvTmpl, &srvKey.PublicKey, srvKey)
	if err != nil {
		t.Fatalf("create server cert: %v", err)
	}
	srvLeaf, _ := x509.ParseCertificate(srvDER)
	caPool := x509.NewCertPool()
	caPool.AddCert(srvLeaf)

	mn := newMemNet()
	rawLn := mn.Listen("127.0.0.1:54317")
	tlsLn := tls.NewListener(rawLn, &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{srvDER}, PrivateKey: srvKey, Leaf: srvLeaf}},
		ClientAuth:   tls.RequireAnyClientCert,
		ClientCAs:    caPool,
		MinVersion:   tls.VersionTLS13,
	})
	defer tlsLn.Close()

	var gotClientFP string
	var gotUpload []byte
	mux := http.NewServeMux()
	mux.HandleFunc("/api/localsend/v2/prepare-upload", func(w http.ResponseWriter, r *http.Request) {
		gotClientFP = peerCertFingerprint(r)
		var req struct {
			Files map[string]LSFileMeta `json:"files"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		tokens := map[string]string{}
		for fid := range req.Files {
			tokens[fid] = "tok_" + fid
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"sessionId": "sess1", "files": tokens})
	})
	mux.HandleFunc("/api/localsend/v2/upload", func(w http.ResponseWriter, r *http.Request) {
		gotUpload, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(tlsLn) }()
	defer srv.Close()

	proto := NewProtocolEngine(id, settings, st, ProtocolHooks{})
	proto.SetDialContext(mn.DialContext)

	filePath := filepath.Join(dir, "hello.txt")
	want := []byte("hello from bmw mgu")
	_ = os.WriteFile(filePath, want, 0o644)

	tr, err := proto.SendFiles(context.Background(), PeerInfo{
		ID:       "REMOTE_FP",
		IP:       "127.0.0.1",
		Port:     54317,
		Protocol: "https",
		Alias:    "Clean Lemon",
	}, []SendSpec{{Path: filePath, FileName: "hello.txt", MimeType: "text/plain"}})
	if err != nil {
		t.Fatalf("SendFiles against mismatched AcceptableCAs server failed: %v (state=%+v)", err, tr)
	}
	if tr.State != "done" || gotClientFP != id.Fingerprint || !bytes.Equal(gotUpload, want) {
		t.Fatalf("unexpected mTLS upload outcome: tr=%+v fp=%q bytes=%q", tr, gotClientFP, gotUpload)
	}
}

func TestSendMultipleFilesIPCAndSandboxValidation(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	fwA := &spyFirewall{}
	fwB := &spyFirewall{}
	mn := newMemNet()

	daemonA, cleanupA := startTestDaemon(t, dirA, fwA, mn, 54011, 5*time.Second, nil)
	defer cleanupA()
	daemonB, cleanupB := startTestDaemon(t, dirB, fwB, mn, 54012, 5*time.Second, nil)
	defer cleanupB()

	evsB := make(chan IPCResponse, 32)
	connA := newTestRPCClientAs(t, daemonA, PeerIdentity{UID: 12302, GID: 12302, PID: os.Getpid(), AppID: "dashcam_sender"})
	defer connA.Close()
	connB := newTestRPCClientWithEvents(t, daemonB, PeerIdentity{UID: 12305, GID: 12305, PID: os.Getpid(), AppID: "localsend"}, evsB)
	defer connB.Close()

	stA := connA.call(t, IPCRequest{Op: "start_discovery", DurationSec: 180})
	stB := connB.call(t, IPCRequest{Op: "start_receive", DurationSec: 180, DestSubdir: "received", AppName: "LocalSend"})
	if !stA.OK || !stB.OK {
		t.Fatalf("session start failed: A=%+v B=%+v", stA, stB)
	}
	if err := daemonA.discovery.ProbePeer("https", "127.0.0.1", stB.State.Port); err != nil {
		t.Fatalf("ProbePeer A->B failed: %v", err)
	}
	peersA := daemonA.discovery.Peers()
	if len(peersA) != 1 {
		t.Fatalf("expected 1 peer on A, got %+v", peersA)
	}

	if r := connA.call(t, IPCRequest{Op: "send_multiple_files", PeerID: peersA[0].ID}); r.OK || r.Status != 400 {
		t.Fatalf("expected empty send_multiple_files to fail with 400, got %+v", r)
	}

	appDataA := filepath.Join(dirA, "oap", "oap_12302", "data")
	otherAppData := filepath.Join(dirA, "oap", "oap_99999", "data")
	_ = os.MkdirAll(appDataA, 0o755)
	_ = os.MkdirAll(otherAppData, 0o755)
	f1 := filepath.Join(appDataA, "clip1.mp4")
	f2 := filepath.Join(appDataA, "clip2.mp4")
	forbidden := filepath.Join(otherAppData, "secret.txt")
	d1 := []byte("clip-one-payload-data")
	d2 := []byte("clip-two-payload-data-longer")
	_ = os.WriteFile(f1, d1, 0o644)
	_ = os.WriteFile(f2, d2, 0o644)
	_ = os.WriteFile(forbidden, []byte("secret"), 0o644)

	if r := connA.call(t, IPCRequest{
		Op:     "send_multiple_files",
		PeerID: peersA[0].ID,
		Files: []IPCFileSpec{
			{Path: f1, Title: "DriveRecorder_1.mp4", MimeType: "video/mp4"},
			{Path: forbidden, Title: "secret.txt"},
		},
	}); r.OK || r.Status != 403 {
		t.Fatalf("expected sandbox violation in send_multiple_files to fail with 403, got %+v", r)
	}

	drainEvents(evsB)
	if r := connA.call(t, IPCRequest{
		Op:     "send_multiple_files",
		PeerID: peersA[0].ID,
		Files: []IPCFileSpec{
			{Path: f1, Title: "DriveRecorder_1.mp4", MimeType: "video/mp4"},
			{Path: f2, Title: "DriveRecorder_2.mp4", MimeType: "video/mp4"},
		},
	}); !r.OK {
		t.Fatalf("send_multiple_files failed: %+v", r)
	}

	var pendingID string
	var totalFiles int
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		sb := connB.call(t, IPCRequest{Op: "state"})
		if sb.State != nil && sb.State.PendingIncoming != nil {
			pendingID = sb.State.PendingIncoming.TransferID
			totalFiles = sb.State.PendingIncoming.TotalFiles
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if pendingID == "" || totalFiles != 2 {
		t.Fatalf("expected 1 incoming prompt with TotalFiles=2, got id=%q totalFiles=%d", pendingID, totalFiles)
	}

	if r := connB.call(t, IPCRequest{Op: "respond_incoming", TransferID: pendingID, Accept: true}); !r.OK {
		t.Fatalf("respond_incoming accept failed: %+v", r)
	}

	doneB := waitTransferDoneEvent(t, evsB)
	if !doneB.OK || len(doneB.Files) != 2 {
		t.Fatalf("expected 2 delivered files in transfer_done, got %+v", doneB)
	}
	gotByName := map[string][]byte{}
	for _, df := range doneB.Files {
		raw, err := os.ReadFile(df.Path)
		if err != nil {
			t.Fatalf("ReadFile %s: %v", df.Path, err)
		}
		gotByName[df.FileName] = raw
	}
	if !bytes.Equal(gotByName["DriveRecorder_1.mp4"], d1) || !bytes.Equal(gotByName["DriveRecorder_2.mp4"], d2) {
		t.Fatalf("received batch contents mismatch: got keys=%v", gotByName)
	}

	connA.call(t, IPCRequest{Op: "stop_discovery"})
	connB.call(t, IPCRequest{Op: "stop_receive"})
}

func TestOutboundEventRoutingDeclineStateOrderAndOwnerCancel(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	fwA := &spyFirewall{}
	fwB := &spyFirewall{}
	mn := newMemNet()

	daemonA, cleanupA := startTestDaemon(t, dirA, fwA, mn, 54021, 5*time.Second, nil)
	defer cleanupA()
	daemonB, cleanupB := startTestDaemon(t, dirB, fwB, mn, 54022, 5*time.Second, nil)
	defer cleanupB()

	senderEvs := make(chan IPCResponse, 64)
	bgEvs := make(chan IPCResponse, 64)
	connSender := newTestRPCClientWithEvents(t, daemonA, PeerIdentity{UID: 12302, GID: 12302, PID: os.Getpid(), AppID: "dashcam_sender"}, senderEvs)
	defer connSender.Close()
	connBg := newTestRPCClientWithEvents(t, daemonA, PeerIdentity{UID: 12305, GID: 12305, PID: os.Getpid(), AppID: "localsend"}, bgEvs)
	defer connBg.Close()
	connB := newTestRPCClientAs(t, daemonB, PeerIdentity{UID: 12305, GID: 12305, PID: os.Getpid(), AppID: "localsend"})
	defer connB.Close()

	stA := connSender.call(t, IPCRequest{Op: "start_discovery", DurationSec: 180})
	stB := connB.call(t, IPCRequest{Op: "start_receive", DurationSec: 180, DestSubdir: "received"})
	if !stA.OK || !stB.OK {
		t.Fatalf("session start failed: A=%+v B=%+v", stA, stB)
	}
	if err := daemonA.discovery.ProbePeer("https", "127.0.0.1", stB.State.Port); err != nil {
		t.Fatalf("ProbePeer A->B failed: %v", err)
	}
	peersA := daemonA.discovery.Peers()
	if len(peersA) != 1 {
		t.Fatalf("expected 1 peer on A, got %+v", peersA)
	}

	appData := filepath.Join(dirA, "oap", "oap_12302", "data")
	_ = os.MkdirAll(appData, 0o755)
	clipPath := filepath.Join(appData, "clip.mp4")
	_ = os.WriteFile(clipPath, []byte("sample-clip-payload"), 0o644)

	waitTransferDoneAndCheckNoStaleState := func(wantState string) IPCResponse {
		doneEv := waitTransferDoneEvent(t, senderEvs)
		if doneEv.Transfer == nil || doneEv.Transfer.State != wantState {
			t.Fatalf("unexpected transfer_done: %+v (wantState=%s)", doneEv.Transfer, wantState)
		}
		quiet := time.After(150 * time.Millisecond)
		for {
			select {
			case ev := <-senderEvs:
				if ev.Type == "state" && ev.State != nil && ev.State.ActiveTransfer != nil {
					t.Fatalf("stale ActiveTransfer broadcast AFTER transfer_done (%s): %+v", wantState, ev.State.ActiveTransfer)
				}
			case <-quiet:
				return doneEv
			}
		}
	}

	// Part A: Receiver declines -> sender gets transfer_done(error: Declined...) with NO stale activeTransfer afterward.
	drainEvents(senderEvs)
	drainEvents(bgEvs)
	if r := connSender.call(t, IPCRequest{Op: "send_file", PeerID: peersA[0].ID, Path: clipPath, Title: "clip.mp4"}); !r.OK {
		t.Fatalf("send_file failed: %+v", r)
	}
	pendID := waitPendingTransferID(t, connB)
	if r := connB.call(t, IPCRequest{Op: "respond_incoming", TransferID: pendID, Accept: false}); !r.OK {
		t.Fatalf("decline failed: %+v", r)
	}
	declEv := waitTransferDoneAndCheckNoStaleState("error")
	if !strings.Contains(declEv.Transfer.Error, "Declined") {
		t.Fatalf("expected Declined error, got %q", declEv.Transfer.Error)
	}
	assertNoTransferDone(t, bgEvs, "background client during decline")

	// Part B: Non-owner cannot cancel sender's outbound transfer (403); sender can cancel cleanly.
	drainEvents(senderEvs)
	drainEvents(bgEvs)
	if r := connSender.call(t, IPCRequest{Op: "send_file", PeerID: peersA[0].ID, Path: clipPath, Title: "clip.mp4"}); !r.OK {
		t.Fatalf("send_file (cancel test) failed: %+v", r)
	}
	pendB := waitPendingTransferID(t, connB)
	if badCancel := connBg.call(t, IPCRequest{Op: "cancel_transfer"}); badCancel.OK || badCancel.Status != 403 {
		t.Fatalf("expected 403 when non-owner tries to cancel outbound transfer, got %+v", badCancel)
	}
	if r := connSender.call(t, IPCRequest{Op: "cancel_transfer"}); !r.OK {
		t.Fatalf("cancel_transfer failed: %+v", r)
	}
	waitTransferDoneAndCheckNoStaleState("cancelled")
	assertNoTransferDone(t, bgEvs, "background client during cancel")
	_ = connB.call(t, IPCRequest{Op: "respond_incoming", TransferID: pendB, Accept: false})

	// Part C: Receiver accepts -> ONLY sender gets transfer_done(done).
	drainEvents(senderEvs)
	drainEvents(bgEvs)
	if r := connSender.call(t, IPCRequest{Op: "send_file", PeerID: peersA[0].ID, Path: clipPath, Title: "clip.mp4"}); !r.OK {
		t.Fatalf("send_file (accept test) failed: %+v", r)
	}
	pendID = waitPendingTransferID(t, connB)
	if r := connB.call(t, IPCRequest{Op: "respond_incoming", TransferID: pendID, Accept: true}); !r.OK {
		t.Fatalf("accept failed: %+v", r)
	}
	waitTransferDoneAndCheckNoStaleState("done")
	assertNoTransferDone(t, bgEvs, "background client during accept")

	connSender.call(t, IPCRequest{Op: "stop_discovery"})
	connB.call(t, IPCRequest{Op: "stop_receive"})
}

func TestInboundStallWatchdogSelfHealsAndReleasesDrainingLease(t *testing.T) {
	dirB := t.TempDir()
	fwB := &spyFirewall{}
	mn := newMemNet()

	daemonB, cleanupB := startTestDaemon(t, dirB, fwB, mn, 54042, 5*time.Second, nil)
	defer cleanupB()
	daemonB.proto.SetInboundStallTimeout(150 * time.Millisecond)

	senderID, err := LoadOrCreateIdentity(t.TempDir())
	if err != nil {
		t.Fatalf("LoadOrCreateIdentity sender: %v", err)
	}
	senderHTTP := newMemMTLSClient(t, senderID, mn)

	evsApp := make(chan IPCResponse, 32)
	connApp := newTestRPCClientWithEvents(t, daemonB, PeerIdentity{UID: 12302, GID: 12302, PID: 202, AppID: "hybrid_capture"}, evsApp)
	defer connApp.Close()
	connOther := newTestRPCClientAs(t, daemonB, PeerIdentity{UID: 12301, GID: 12301, PID: 201, AppID: "cluster_metrics"})
	defer connOther.Close()

	r := connApp.call(t, IPCRequest{Op: "start_receive", DurationSec: 180, DestSubdir: "traces", AppName: "Hybrid Capture"})
	if !r.OK {
		t.Fatalf("start_receive failed: %+v", r)
	}
	baseURL := fmt.Sprintf("https://127.0.0.1:%d", r.State.Port)

	type prepRes struct {
		code      int
		sessionID string
		token     string
	}
	prepCh := make(chan prepRes, 1)
	go func() {
		code, sid, tok := postPrepareUpload(t, senderHTTP, baseURL, "Phone", senderID.Fingerprint, "stalled.jsonl", 64, "application/json")
		prepCh <- prepRes{code: code, sessionID: sid, token: tok}
	}()

	pendID := waitPendingTransferID(t, connApp)
	drainEvents(evsApp)
	if acc := connApp.call(t, IPCRequest{Op: "respond_incoming", TransferID: pendID, Accept: true}); !acc.OK {
		t.Fatalf("accept failed: %+v", acc)
	}
	pr := <-prepCh
	if pr.code != http.StatusOK {
		t.Fatalf("expected 200 OK prepare-upload, got %d", pr.code)
	}

	// Open an upload stream that sends 4 bytes and then stalls indefinitely.
	bodyRd, bodyWr := io.Pipe()
	defer bodyWr.Close()
	go func() {
		req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/localsend/v2/upload?sessionId=%s&fileId=f1&token=%s", baseURL, pr.sessionID, pr.token), bodyRd)
		req.ContentLength = 64
		resp, err := senderHTTP.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}()
	_, _ = bodyWr.Write([]byte("1234"))

	// Transition lease to Draining while transfer is stalled.
	if dr := connApp.call(t, IPCRequest{Op: "stop_receive", IfIdle: true}); !dr.OK || !dr.State.Draining {
		t.Fatalf("expected Draining=true, got %+v", dr.State)
	}

	// Watchdog must self-heal: emit transfer_done(error: Transfer timed out), clear 409 lock, release lease & disable firewall!
	doneEv := waitTransferDoneEvent(t, evsApp)
	if doneEv.OK || doneEv.Transfer == nil || doneEv.Transfer.State != "error" || !strings.Contains(doneEv.Transfer.Error, "timed out") {
		t.Fatalf("expected stalled inbound transfer_done error, got %+v (tr=%+v)", doneEv, doneEv.Transfer)
	}
	_ = bodyWr.Close()

	waitCondition(t, 2*time.Second, "stalled draining lease cleared and firewall disabled", func() bool {
		st := connApp.call(t, IPCRequest{Op: "state"})
		return !st.State.Draining && st.State.ReceiveOwner == "none" && !fwB.isActive()
	})

	// Another app can now cleanly acquire Receive (no stuck 409 lock!).
	if r2 := connOther.call(t, IPCRequest{Op: "start_receive", DurationSec: 60}); !r2.OK {
		t.Fatalf("expected other app to acquire receive after stall recovery, got %+v", r2)
	}
	connOther.call(t, IPCRequest{Op: "stop_receive"})
}

// --- Test Helpers ---

func newMemMTLSClient(t *testing.T, id *Identity, mn *memNet) *http.Client {
	t.Helper()
	certFn, err := id.SecurityContext().ClientCertificateFunc()
	if err != nil {
		t.Fatalf("ClientCertificateFunc: %v", err)
	}
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DialContext: mn.DialContext,
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify:   true,
				GetClientCertificate: certFn,
				MinVersion:           tls.VersionTLS12,
			},
		},
	}
}

func postPrepareUpload(t *testing.T, cl *http.Client, baseURL, alias, fp, fileName string, size int64, fileType string) (int, string, string) {
	t.Helper()
	body := map[string]interface{}{
		"info": map[string]interface{}{
			"alias":       alias,
			"version":     "2.1",
			"deviceModel": "iPhone",
			"deviceType":  "mobile",
			"fingerprint": strings.ToLower(fp),
			"port":        53317,
			"protocol":    "https",
		},
		"files": map[string]interface{}{
			"f1": map[string]interface{}{
				"id":       "f1",
				"fileName": fileName,
				"size":     size,
				"fileType": fileType,
			},
		},
	}
	raw, _ := json.Marshal(body)
	resp, err := cl.Post(baseURL+"/api/localsend/v2/prepare-upload", "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("postPrepareUpload: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode, "", ""
	}
	var parsed struct {
		SessionID string            `json:"sessionId"`
		Files     map[string]string `json:"files"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&parsed)
	return resp.StatusCode, parsed.SessionID, parsed.Files["f1"]
}

func drainEvents(ch chan IPCResponse) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func waitPendingTransferID(t *testing.T, cl *testRPCClient) string {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		sb := cl.call(t, IPCRequest{Op: "state"})
		if sb.State != nil && sb.State.PendingIncoming != nil {
			return sb.State.PendingIncoming.TransferID
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for PendingIncoming prompt")
	return ""
}

func waitTransferDoneEvent(t *testing.T, ch <-chan IPCResponse) IPCResponse {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ev.Type == "transfer_done" {
				return ev
			}
		case <-deadline:
			t.Fatalf("timed out waiting for transfer_done event")
			return IPCResponse{}
		}
	}
}

func waitRevokedEvent(t *testing.T, ch <-chan IPCResponse, wantReason string) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ev.Type == "receive_revoked" {
				if ev.Reason != wantReason {
					t.Fatalf("expected receive_revoked reason %q, got %q", wantReason, ev.Reason)
				}
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for receive_revoked(%s)", wantReason)
		}
	}
}

func assertNoTransferDone(t *testing.T, ch <-chan IPCResponse, who string) {
	t.Helper()
	for {
		select {
		case ev := <-ch:
			if ev.Type == "transfer_done" {
				t.Fatalf("%s unexpectedly received transfer_done: %+v", who, ev)
			}
		default:
			return
		}
	}
}

func waitCondition(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

type memListener struct {
	addr   net.Addr
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *memListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}
func (l *memListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}
func (l *memListener) Addr() net.Addr { return l.addr }

type memNet struct {
	mu        sync.Mutex
	listeners map[string]*memListener
}

func newMemNet() *memNet { return &memNet{listeners: map[string]*memListener{}} }

func (m *memNet) Listen(addr string) net.Listener {
	m.mu.Lock()
	defer m.mu.Unlock()
	tcpAddr, _ := net.ResolveTCPAddr("tcp4", addr)
	ln := &memListener{addr: tcpAddr, ch: make(chan net.Conn, 16), closed: make(chan struct{})}
	m.listeners[addr] = ln
	return ln
}

type memStream struct {
	mu           sync.Mutex
	buf          []byte
	closed       bool
	readDeadline time.Time
	notify       chan struct{}
}

func newMemStream() *memStream {
	return &memStream{notify: make(chan struct{}, 1)}
}

func (s *memStream) wake() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *memStream) write(p []byte) (int, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	s.buf = append(s.buf, p...)
	s.mu.Unlock()
	s.wake()
	return len(p), nil
}

func (s *memStream) read(p []byte) (int, error) {
	for {
		s.mu.Lock()
		if len(s.buf) > 0 {
			n := copy(p, s.buf)
			s.buf = s.buf[n:]
			if len(s.buf) == 0 {
				s.buf = nil
			}
			s.mu.Unlock()
			return n, nil
		}
		if s.closed {
			s.mu.Unlock()
			return 0, io.EOF
		}
		dl := s.readDeadline
		s.mu.Unlock()

		if !dl.IsZero() {
			rem := time.Until(dl)
			if rem <= 0 {
				return 0, os.ErrDeadlineExceeded
			}
			timer := time.NewTimer(rem)
			select {
			case <-s.notify:
				timer.Stop()
			case <-timer.C:
				return 0, os.ErrDeadlineExceeded
			}
		} else {
			<-s.notify
		}
	}
}

func (s *memStream) setReadDeadline(t time.Time) {
	s.mu.Lock()
	s.readDeadline = t
	s.mu.Unlock()
	s.wake()
}

func (s *memStream) close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.wake()
}

type bufferedMemConn struct {
	rx, tx *memStream
	laddr  net.Addr
	raddr  net.Addr
}

func newBufferedMemPipe(laddr, raddr net.Addr) (net.Conn, net.Conn) {
	a2b := newMemStream()
	b2a := newMemStream()
	c1 := &bufferedMemConn{rx: b2a, tx: a2b, laddr: laddr, raddr: raddr}
	c2 := &bufferedMemConn{rx: a2b, tx: b2a, laddr: raddr, raddr: laddr}
	return c1, c2
}

func (c *bufferedMemConn) Read(p []byte) (int, error)         { return c.rx.read(p) }
func (c *bufferedMemConn) Write(p []byte) (int, error)        { return c.tx.write(p) }
func (c *bufferedMemConn) Close() error                       { c.rx.close(); c.tx.close(); return nil }
func (c *bufferedMemConn) LocalAddr() net.Addr                { return c.laddr }
func (c *bufferedMemConn) RemoteAddr() net.Addr               { return c.raddr }
func (c *bufferedMemConn) SetReadDeadline(t time.Time) error  { c.rx.setReadDeadline(t); return nil }
func (c *bufferedMemConn) SetWriteDeadline(_ time.Time) error { return nil }
func (c *bufferedMemConn) SetDeadline(t time.Time) error      { c.rx.setReadDeadline(t); return nil }

func (m *memNet) DialContext(ctx context.Context, _, addr string) (net.Conn, error) {
	m.mu.Lock()
	ln, ok := m.listeners[addr]
	m.mu.Unlock()
	if !ok {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrNotExist}
	}
	c1, c2 := newBufferedMemPipe(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 40000}, ln.addr)
	select {
	case ln.ch <- c2:
		return c1, nil
	case <-ln.closed:
		_ = c1.Close()
		_ = c2.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = c1.Close()
		_ = c2.Close()
		return nil, ctx.Err()
	}
}

func startTestDaemon(t *testing.T, dataDir string, fw Firewall, mn *memNet, port int, idleExit time.Duration, onIdle func()) (*Daemon, func()) {
	t.Helper()
	settings, err := LoadSettingsStore(dataDir)
	if err != nil {
		t.Fatalf("LoadSettingsStore: %v", err)
	}
	settings.mu.Lock()
	settings.cur.MinFreeBytes = 0
	settings.mu.Unlock()

	id, err := LoadOrCreateIdentity(filepath.Join(dataDir, "identity"))
	if err != nil {
		t.Fatalf("LoadOrCreateIdentity: %v", err)
	}
	st, err := NewStorage(dataDir, settings)
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	resolver := &PeerResolver{OAPRoot: filepath.Join(dataDir, "oap"), MainAppUID: 12201, USBRoot: filepath.Join(dataDir, "usb")}

	d := NewDaemon("127.0.0.1", port, idleExit, id, settings, st, fw, resolver, func() {
		if onIdle != nil {
			onIdle()
		}
	})
	d.proto.SetDialContext(mn.DialContext)
	d.discovery.SetDialContext(mn.DialContext)
	d.listenTCPFn = func(bindIP net.IP, p int) (net.Listener, int, error) {
		addr := fmt.Sprintf("%s:%d", bindIP.String(), p)
		return mn.Listen(addr), p, nil
	}
	d.resetIdleTimer()

	return d, func() {
		d.Shutdown()
	}
}

type testRPCClient struct {
	conn    net.Conn
	rd      *bufio.Reader
	mu      sync.Mutex
	replies map[string]chan IPCResponse
	events  chan IPCResponse
	async   bool
}

func ensureTestAppDataDir(t *testing.T, d *Daemon, peer PeerIdentity) {
	t.Helper()
	if peer.UID > 0 && d != nil && d.resolver != nil {
		if err := os.MkdirAll(d.resolver.AppDataDir(peer.UID), 0o750); err != nil {
			t.Fatalf("mkdir test app data dir: %v", err)
		}
	}
}

func newTestRPCClientAs(t *testing.T, d *Daemon, peer PeerIdentity) *testRPCClient {
	t.Helper()
	ensureTestAppDataDir(t, d, peer)
	clientEnd, serverEnd := net.Pipe()
	go d.ServeConn(serverEnd, peer)
	return &testRPCClient{conn: clientEnd, rd: bufio.NewReaderSize(clientEnd, 64*1024)}
}

func newTestRPCClientWithEvents(t *testing.T, d *Daemon, peer PeerIdentity, events chan IPCResponse) *testRPCClient {
	t.Helper()
	ensureTestAppDataDir(t, d, peer)
	clientEnd, serverEnd := net.Pipe()
	go d.ServeConn(serverEnd, peer)
	c := &testRPCClient{
		conn:    clientEnd,
		rd:      bufio.NewReaderSize(clientEnd, 64*1024),
		replies: map[string]chan IPCResponse{},
		events:  events,
		async:   true,
	}
	go func() {
		for {
			line, err := c.rd.ReadString('\n')
			if err != nil {
				return
			}
			var resp IPCResponse
			if err := json.Unmarshal([]byte(line), &resp); err != nil {
				continue
			}
			if resp.Type == "reply" && resp.RID != "" {
				c.mu.Lock()
				ch := c.replies[resp.RID]
				delete(c.replies, resp.RID)
				c.mu.Unlock()
				if ch != nil {
					ch <- resp
				}
				continue
			}
			if c.events != nil {
				select {
				case c.events <- resp:
				default:
				}
			}
		}
	}()
	return c
}

func TestSharedRootsPosixDACAndACL(t *testing.T) {
	// Use /tmp (mode 1777) rather than macOS's 0700 /var/folders/.../T so ancestor traversal
	// accurately exercises non-owner UID/GID permission bits on macOS and Linux alike.
	base, err := os.MkdirTemp("/tmp", "mgu-ls-shared-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	_ = os.Chmod(base, 0o755)
	oapRoot := filepath.Join(base, "oap")
	usbRoot := filepath.Join(base, "usb")
	sharedRoot := filepath.Join(base, "hdshare")
	daemonDir := filepath.Join(base, "daemon")

	clipDir := filepath.Join(sharedRoot, "ent", "driverecorder", "clip1")
	_ = os.MkdirAll(clipDir, 0o755)
	_ = os.MkdirAll(filepath.Join(oapRoot, "oap_12301", "data"), 0o750)
	_ = os.MkdirAll(daemonDir, 0o755)

	readableClip := filepath.Join(clipDir, "video.ts")
	privateClip := filepath.Join(clipDir, "private.ts")
	daemonSecret := filepath.Join(daemonDir, "key.pem")
	_ = os.WriteFile(readableClip, []byte("tsdata"), 0o644)
	_ = os.WriteFile(privateClip, []byte("secret"), 0o600)
	_ = os.WriteFile(daemonSecret, []byte("privkey"), 0o644)

	resolver := &PeerResolver{
		OAPRoot:       oapRoot,
		MainAppUID:    12201,
		USBRoot:       usbRoot,
		DaemonDataDir: daemonDir,
		SharedRoots:   []string{sharedRoot},
	}
	// Use a synthetic non-owner UID (distinct from the test runner UID) to exercise group/other DAC paths.
	otherUID := os.Getuid() + 10000
	otherGID := os.Getgid() + 10000
	peer := PeerIdentity{UID: otherUID, GID: otherGID, Groups: []int{otherGID}, AppID: "dashcam_sender"}

	if _, _, err := resolver.ValidateReadableFile(peer, readableClip, true); err != nil {
		t.Fatalf("expected world-readable clip in SharedRoots allowed, got: %v", err)
	}
	if _, _, err := resolver.ValidateReadableFile(peer, privateClip, true); err == nil {
		t.Fatalf("expected 0600 clip in SharedRoots to be rejected for non-owner peer")
	}
	if _, _, err := resolver.ValidateReadableFile(peer, daemonSecret, true); err == nil {
		t.Fatalf("expected daemon data dir file to be rejected")
	}

	// Non-traversable parent directory must reject even a 0644 file inside it.
	lockedDir := filepath.Join(sharedRoot, "ent", "locked")
	_ = os.MkdirAll(lockedDir, 0o755)
	lockedFile := filepath.Join(lockedDir, "clip.ts")
	_ = os.WriteFile(lockedFile, []byte("ts"), 0o644)
	_ = os.Chmod(lockedDir, 0o700)
	defer os.Chmod(lockedDir, 0o755)
	if _, _, err := resolver.ValidateReadableFile(peer, lockedFile, true); err == nil {
		t.Fatalf("expected file inside 0700 parent dir to be rejected for non-owner peer")
	}

	// Verify POSIX.1e ACL evaluation order directly (owner, named user, group+mask, other).
	entries := []posixACLEntry{
		{Tag: aclTagUserObj, Perm: 0x6},
		{Tag: aclTagUser, Perm: 0x4, ID: 12301},
		{Tag: aclTagGroupObj, Perm: 0x0},
		{Tag: aclTagGroup, Perm: 0x5, ID: 901},
		{Tag: aclTagMask, Perm: 0x5},
		{Tag: aclTagOther, Perm: 0x0},
	}
	if !evalPosixACL(entries, 1000, 1000, 12301, map[int]struct{}{12301: {}}, 0x4) {
		t.Fatalf("expected ACL_USER 12301 read allowed")
	}
	if !evalPosixACL(entries, 1000, 1000, 12302, map[int]struct{}{12302: {}, 901: {}}, 0x4) {
		t.Fatalf("expected ACL_GROUP 901 read allowed")
	}
	if evalPosixACL(entries, 1000, 1000, 12303, map[int]struct{}{12303: {}}, 0x4) {
		t.Fatalf("expected ACL_OTHER 0 to deny read")
	}
}

func TestDiagnosticLoggingIPCAndTail(t *testing.T) {
	dataDir := t.TempDir()
	InitDaemonLogger(dataDir, false)
	defer func() { dlog.Configure("", false) }()

	mn := newMemNet()
	d, cleanup := startTestDaemon(t, dataDir, &spyFirewall{}, mn, 54610, 0, nil)
	defer cleanup()

	localsendPeer := PeerIdentity{UID: 12310, GID: 12310, AppID: "localsend"}
	otherPeer := PeerIdentity{UID: 12311, GID: 12311, AppID: "dashcam_sender"}
	lsClient := newTestRPCClientAs(t, d, localsendPeer)
	defer lsClient.Close()
	otherClient := newTestRPCClientAs(t, d, otherPeer)
	defer otherClient.Close()

	// Non-localsend app must receive 403 for set_debug_log and debug_get_log.
	on := true
	if resp := otherClient.call(t, IPCRequest{Op: "set_debug_log", DebugLog: &on}); resp.OK || resp.Status != 403 {
		t.Fatalf("expected 403 for non-localsend set_debug_log, got %+v", resp)
	}
	if resp := otherClient.call(t, IPCRequest{Op: "debug_get_log"}); resp.OK || resp.Status != 403 {
		t.Fatalf("expected 403 for non-localsend debug_get_log, got %+v", resp)
	}

	// Standalone localsend can toggle verbose logging and fetch diagnostic log tail.
	rOn := lsClient.call(t, IPCRequest{Op: "set_debug_log", DebugLog: &on})
	if !rOn.OK || rOn.State == nil || !rOn.State.DebugLog || rOn.Debug == nil || !rOn.Debug.DebugLog {
		t.Fatalf("expected set_debug_log(true) to enable debugLog, got %+v", rOn)
	}
	if !dlog.Verbose() {
		t.Fatalf("expected daemon logger verbose=true")
	}
	dlog.Debugf("test-verbose-marker-12345")

	rLog := lsClient.call(t, IPCRequest{Op: "debug_get_log"})
	if !rLog.OK || !strings.Contains(rLog.LogText, "test-verbose-marker-12345") {
		t.Fatalf("expected debug_get_log to include verbose marker, got ok=%v len=%d", rLog.OK, len(rLog.LogText))
	}

	off := false
	rOff := lsClient.call(t, IPCRequest{Op: "set_debug_log", DebugLog: &off})
	if !rOff.OK || rOff.State == nil || rOff.State.DebugLog {
		t.Fatalf("expected set_debug_log(false) to disable debugLog, got %+v", rOff)
	}
	if dlog.Verbose() {
		t.Fatalf("expected daemon logger verbose=false")
	}
}

func TestIPCBoundedRequestLineRejectsOversizedPayload(t *testing.T) {
	d, cleanup := startTestDaemon(t, t.TempDir(), &spyFirewall{}, newMemNet(), 54620, 0, nil)
	defer cleanup()

	srvConn, cliConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		d.ServeConn(srvConn, PeerIdentity{UID: 12320, GID: 12320, AppID: "localsend"})
		close(done)
	}()

	// Stream 1 MiB without a newline in a goroutine while reading the 413 reply.
	writeDone := make(chan error, 1)
	go func() {
		chunk := bytes.Repeat([]byte("a"), 32<<10)
		for i := 0; i < 32; i++ {
			if _, err := cliConn.Write(chunk); err != nil {
				writeDone <- err
				return
			}
		}
		writeDone <- nil
	}()

	_ = cliConn.SetReadDeadline(time.Now().Add(3 * time.Second))
	rd := bufio.NewReader(cliConn)
	line, err := rd.ReadString('\n')
	if err != nil {
		t.Fatalf("expected 413 reply before close, got read err: %v", err)
	}
	var resp IPCResponse
	if err := json.Unmarshal([]byte(line), &resp); err != nil {
		t.Fatalf("unmarshal 413 reply: %v (line=%q)", err, line)
	}
	if resp.OK || resp.Status != 413 || resp.Code != "request_too_large" {
		t.Fatalf("expected 413 request_too_large, got %+v", resp)
	}
	// Server must close the connection and drop the client cleanly.
	_, err = rd.ReadString('\n')
	if err == nil {
		t.Fatalf("expected EOF/closed connection after 413")
	}
	_ = cliConn.Close()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("ServeConn did not exit after oversized line")
	}
	<-writeDone
	d.mu.Lock()
	remaining := len(d.clients)
	d.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected 0 remaining clients, got %d", remaining)
	}
}

func TestRejectUnidentifiedPeersAndAliasGuardrails(t *testing.T) {
	// 1. PeerResolver.Identify failure must close connection immediately without serving.
	dataDir := t.TempDir()
	d, cleanup := startTestDaemon(t, dataDir, &spyFirewall{}, newMemNet(), 54621, 0, nil)
	defer cleanup()

	d.resolver.getPeerCredFn = func(*net.UnixConn) (int, int, int, error) {
		return 0, 0, 0, fmt.Errorf("simulated SO_PEERCRED failure")
	}
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	f0 := os.NewFile(uintptr(fds[0]), "sock0")
	f1 := os.NewFile(uintptr(fds[1]), "sock1")
	conn0, err := net.FileConn(f0)
	_ = f0.Close()
	if err != nil {
		_ = f1.Close()
		t.Fatalf("fileconn0: %v", err)
	}
	conn1, err := net.FileConn(f1)
	_ = f1.Close()
	if err != nil {
		_ = conn0.Close()
		t.Fatalf("fileconn1: %v", err)
	}
	defer conn1.Close()

	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		d.handleClient(conn0.(*net.UnixConn))
	}()
	_ = conn1.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 64)
	if n, rerr := conn1.Read(buf); n != 0 || rerr == nil {
		t.Fatalf("expected immediate close on cred failure, got n=%d err=%v", n, rerr)
	}
	<-acceptDone

	// ServeConn also rejects negative UID or unknown AppID directly.
	srvBad, cliBad := net.Pipe()
	go d.ServeConn(srvBad, PeerIdentity{UID: -1, GID: -1, AppID: "unknown"})
	_ = cliBad.SetReadDeadline(time.Now().Add(2 * time.Second))
	if n, rerr := cliBad.Read(buf); n != 0 || rerr == nil {
		t.Fatalf("expected ServeConn to close unknown peer, got n=%d err=%v", n, rerr)
	}
	_ = cliBad.Close()

	// 2. Alias sanitization: strip control chars, DEL, bidi overrides, and truncate on valid UTF-8 boundary.
	dirty := "BMW\x00\x1f\x7f\u202eM5\u2066\t 日本語テスト文字列あいうえおかきくけこさしすせそ"
	sanitized := sanitizeAlias(dirty)
	if !utf8.ValidString(sanitized) {
		t.Fatalf("sanitized alias is invalid UTF-8: %q", sanitized)
	}
	if len(sanitized) > 40 {
		t.Fatalf("sanitized alias exceeds 40 bytes: %d", len(sanitized))
	}
	if strings.ContainsAny(sanitized, "\x00\x1f\x7f\t\u202e\u2066") {
		t.Fatalf("sanitized alias still contains control/bidi chars: %q", sanitized)
	}

	// 3. Unchanged alias skips disk write and does not consume rate limit; >10/min returns 429 rate_limited.
	appClient := newTestRPCClientAs(t, d, PeerIdentity{UID: 12321, GID: 12321, AppID: "picture_frame"})
	defer appClient.Close()
	lsClient := newTestRPCClientAs(t, d, PeerIdentity{UID: 12322, GID: 12322, AppID: "localsend"})
	defer lsClient.Close()

	first := "Alpine Tourer"
	r1 := appClient.call(t, IPCRequest{Op: "set_alias", Alias: &first})
	if !r1.OK || r1.State == nil || r1.State.Alias != first {
		t.Fatalf("initial set_alias failed: %+v", r1)
	}
	settingsPath := filepath.Join(dataDir, "settings.json")
	stBefore, err := os.Stat(settingsPath)
	if err != nil {
		t.Fatalf("stat settings.json: %v", err)
	}
	// Repeating the same alias 15 times must neither write disk nor trip the 10/min rate limit.
	for i := 0; i < 15; i++ {
		rs := appClient.call(t, IPCRequest{Op: "set_alias", Alias: &first})
		if !rs.OK || rs.State.Alias != first {
			t.Fatalf("unchanged set_alias #%d failed: %+v", i, rs)
		}
	}
	stAfter, err := os.Stat(settingsPath)
	if err != nil {
		t.Fatalf("stat settings.json after unchanged: %v", err)
	}
	if !stAfter.ModTime().Equal(stBefore.ModTime()) {
		t.Fatalf("expected unchanged set_alias to skip disk write")
	}

	// Debug snapshot tracks who changed the alias.
	dbg := lsClient.call(t, IPCRequest{Op: "debug_status"})
	if !dbg.OK || dbg.Debug == nil || dbg.Debug.AliasChangedBy != "picture_frame" || dbg.Debug.AliasChangedAt == 0 {
		t.Fatalf("expected debug_status alias audit fields, got %+v", dbg.Debug)
	}

	// 9 more distinct mutations succeed (total 10 in window), 11th returns 429 rate_limited.
	for i := 0; i < 9; i++ {
		nm := fmt.Sprintf("BMW Car %d", i)
		r := appClient.call(t, IPCRequest{Op: "set_alias", Alias: &nm})
		if !r.OK {
			t.Fatalf("alias change #%d unexpectedly failed: %+v", i+2, r)
		}
	}
	over := "BMW Car Over"
	rOver := appClient.call(t, IPCRequest{Op: "set_alias", Alias: &over})
	if rOver.OK || rOver.Status != 429 || rOver.Code != "rate_limited" {
		t.Fatalf("expected 429 rate_limited on 11th alias mutation, got %+v", rOver)
	}
}

func TestStalledIPCClientDoesNotBlockDaemon(t *testing.T) {
	d, cleanup := startTestDaemon(t, t.TempDir(), &spyFirewall{}, newMemNet(), 54622, 0, nil)
	defer cleanup()

	// Connect a healthy client and a stalled client that never reads from its socket.
	healthy := newTestRPCClientAs(t, d, PeerIdentity{UID: 12325, GID: 12325, AppID: "localsend"})
	defer healthy.Close()

	srvStalled, cliStalled := net.Pipe()
	defer cliStalled.Close()
	servedDone := make(chan struct{})
	go func() {
		defer close(servedDone)
		d.ServeConn(srvStalled, PeerIdentity{UID: 12326, GID: 12326, AppID: "stalled_app"})
	}()

	// Wait for stalled client registration and discover its client ID.
	var stalledID string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		d.mu.Lock()
		for c := range d.clients {
			if c.peer.AppID == "stalled_app" {
				stalledID = c.id
				break
			}
		}
		d.mu.Unlock()
		if stalledID != "" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if stalledID == "" {
		t.Fatalf("stalled client did not register")
	}

	// Flood 48 state broadcasts (coalesced cleanly via 1-slot stateNotify) plus >32 non-droppable
	// events to saturate sendCh while writeLoop blocks on net.Pipe().
	for i := 0; i < 48; i++ {
		d.BroadcastState()
	}
	start := time.Now()
	for i := 0; i < 36; i++ {
		d.sendEventToClient(stalledID, IPCResponse{
			Type: "transfer_done",
			OK:   true,
			Transfer: &ActiveTransfer{
				TransferID: fmt.Sprintf("tr_stalled_%d", i),
				Direction:  "in",
				State:      "done",
			},
		})
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("non-droppable sends to stalled client took too long: %s", elapsed)
	}

	// ServeConn must exit cleanly once enqueueRaw closes the stalled client.
	select {
	case <-servedDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("stalled client ServeConn did not exit after eviction")
	}

	// Healthy client must still respond normally.
	if r := healthy.call(t, IPCRequest{Op: "ping"}); !r.OK {
		t.Fatalf("healthy client ping failed after stalled client eviction: %+v", r)
	}
}

func TestDrainingLeaseAtomicAndFallbackSelfHeal(t *testing.T) {
	d, cleanup := startTestDaemon(t, t.TempDir(), &spyFirewall{}, newMemNet(), 54623, 0, nil)
	defer cleanup()
	d.proto.SetInboundStallTimeout(40 * time.Millisecond)
	d.drainFallbackGrace = 40 * time.Millisecond

	c := newTestRPCClientAs(t, d, PeerIdentity{UID: 12327, GID: 12327, AppID: "localsend"})
	defer c.Close()

	rStart := c.call(t, IPCRequest{Op: "start_receive", DurationSec: 60})
	if !rStart.OK || !rStart.State.Receiving {
		t.Fatalf("start_receive failed: %+v", rStart)
	}

	// Simulate an active inbound transfer owned by c, then request stop_receive(ifIdle=true).
	d.mu.Lock()
	ownerID := d.receiveLease.OwnerClientID
	d.transferActive = true
	d.transferOwnerID = ownerID
	d.transferDir = "in"
	d.mu.Unlock()

	rDrain := c.call(t, IPCRequest{Op: "stop_receive", IfIdle: true})
	if !rDrain.OK || !rDrain.State.Draining {
		t.Fatalf("expected draining state while inbound active, got %+v", rDrain)
	}

	// Without OnTransferDone ever firing, the fallback drain timer must release the lease cleanly.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		d.mu.Lock()
		rl := d.receiveLease
		d.mu.Unlock()
		if rl == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	d.mu.Lock()
	stillLeased := d.receiveLease != nil
	d.mu.Unlock()
	if stillLeased {
		t.Fatalf("expected draining fallback timer to release lease")
	}

	// When transferActive is already false under d.mu, stop_receive(ifIdle=true) must clear immediately.
	rStart2 := c.call(t, IPCRequest{Op: "start_receive", DurationSec: 60})
	if !rStart2.OK {
		t.Fatalf("second start_receive failed: %+v", rStart2)
	}
	d.mu.Lock()
	d.transferActive = false
	d.transferOwnerID = ""
	d.transferDir = ""
	d.mu.Unlock()
	rStop := c.call(t, IPCRequest{Op: "stop_receive", IfIdle: true})
	if !rStop.OK || rStop.State.Draining || rStop.State.Receiving {
		t.Fatalf("expected immediate release when no inbound active, got %+v", rStop)
	}
}

func TestDiscoveryLeaseRenewalCannotBeDeletedByStaleExpiry(t *testing.T) {
	d, cleanup := startTestDaemon(t, t.TempDir(), &spyFirewall{}, newMemNet(), 54624, 0, nil)
	defer cleanup()

	c := newTestRPCClientAs(t, d, PeerIdentity{UID: 12328, GID: 12328, AppID: "localsend"})
	defer c.Close()

	if r := c.call(t, IPCRequest{Op: "start_discovery", DurationSec: 60}); !r.OK || !r.State.Discovering {
		t.Fatalf("initial start_discovery failed: %+v", r)
	}
	d.mu.Lock()
	var leaseID string
	var oldGen uint64
	var clientPtr *ipcClient
	for cl := range d.clients {
		clientPtr = cl
	}
	for id, entry := range d.discoveryLeases {
		leaseID = id
		oldGen = entry.gen
	}
	d.mu.Unlock()
	if leaseID == "" || oldGen == 0 {
		t.Fatalf("expected active discovery lease entry")
	}

	// Renew the exact same leaseID (simulating heartbeat renewal) so generation increments.
	if err := d.acquireDiscoveryLease(clientPtr, leaseID, 60*time.Second); err != nil {
		t.Fatalf("renew lease: %v", err)
	}

	// Fire the stale expiry callback from oldGen — it must NOT delete the renewed lease!
	d.expireDiscoveryLease(clientPtr, leaseID, oldGen)

	d.mu.Lock()
	cur, stillPresent := d.discoveryLeases[leaseID]
	d.mu.Unlock()
	if !stillPresent || cur.gen <= oldGen {
		t.Fatalf("stale expiry deleted renewed lease: stillPresent=%v cur=%+v oldGen=%d", stillPresent, cur, oldGen)
	}
}

func TestRespondIncomingValidationAndAcceptOnceTrust(t *testing.T) {
	mn := newMemNet()
	dirA := t.TempDir()
	dirB := t.TempDir()
	dA, cleanA := startTestDaemon(t, dirA, &spyFirewall{}, mn, 54631, 0, nil)
	defer cleanA()
	dB, cleanB := startTestDaemon(t, dirB, &spyFirewall{}, mn, 54632, 0, nil)
	defer cleanB()

	if status, err := dB.proto.RespondIncoming("", "x", true, nil); status != 403 || err == nil {
		t.Fatalf("expected 403 for empty callerClientID on RespondIncoming, got status=%d err=%v", status, err)
	}
	if status, err := dB.proto.CancelTransferForClient(""); status != 403 || err == nil {
		t.Fatalf("expected 403 for empty callerClientID on CancelTransferForClient, got status=%d err=%v", status, err)
	}

	evsB := make(chan IPCResponse, 32)
	connA := newTestRPCClientAs(t, dA, PeerIdentity{UID: 12301, GID: 12301, AppID: "sender_app"})
	defer connA.Close()
	connB := newTestRPCClientWithEvents(t, dB, PeerIdentity{UID: 12305, GID: 12305, AppID: "localsend"}, evsB)
	defer connB.Close()

	sample := filepath.Join(dirA, "oap", "oap_12301", "data", "once.txt")
	_ = os.WriteFile(sample, []byte("once-payload"), 0o640)

	_ = connA.call(t, IPCRequest{Op: "start_discovery", DurationSec: 60})
	_ = connB.call(t, IPCRequest{Op: "start_receive", DurationSec: 60, DestSubdir: "received"})
	if err := dA.discovery.ProbePeer("https", "127.0.0.1", 54632); err != nil {
		t.Fatalf("ProbePeer: %v", err)
	}
	peerID := dA.discovery.Peers()[0].ID

	// Send #1: B accepts with trust=false (Accept Once) -> file delivered, sender NOT trusted!
	if r := connA.call(t, IPCRequest{Op: "send_file", PeerID: peerID, Path: sample}); !r.OK {
		t.Fatalf("send_file #1: %+v", r)
	}
	pend1 := waitPendingTransferID(t, connB)
	trustFalse := false
	if r := connB.call(t, IPCRequest{Op: "respond_incoming", TransferID: pend1, Accept: true, Trust: &trustFalse}); !r.OK {
		t.Fatalf("Accept Once failed: %+v", r)
	}
	waitTransferDoneEvent(t, evsB)
	if dB.settings.IsTrustedForApp("localsend", dA.identity.Fingerprint) {
		t.Fatalf("Accept Once (trust=false) must NOT add sender to trusted list")
	}

	// Send #2: B accepts with trust=true (Accept & Trust) -> sender IS added to trusted list!
	if r := connA.call(t, IPCRequest{Op: "send_file", PeerID: peerID, Path: sample}); !r.OK {
		t.Fatalf("send_file #2: %+v", r)
	}
	pend2 := waitPendingTransferID(t, connB)
	trustTrue := true
	if r := connB.call(t, IPCRequest{Op: "respond_incoming", TransferID: pend2, Accept: true, Trust: &trustTrue}); !r.OK {
		t.Fatalf("Accept & Trust failed: %+v", r)
	}
	waitTransferDoneEvent(t, evsB)
	if !dB.settings.IsTrustedForApp("localsend", dA.identity.Fingerprint) {
		t.Fatalf("Accept & Trust (trust=true) must add sender to trusted list")
	}
}

func TestReceiveLimitsClampingAndOverflowSafety(t *testing.T) {
	if got := clampMaxFiles(0); got != maxSendBatchFiles {
		t.Fatalf("clampMaxFiles(0) = %d, want %d", got, maxSendBatchFiles)
	}
	if got := clampMaxFiles(999999); got != maxSendBatchFiles {
		t.Fatalf("clampMaxFiles(999999) = %d, want %d", got, maxSendBatchFiles)
	}
	if got := clampMaxFiles(5); got != 5 {
		t.Fatalf("clampMaxFiles(5) = %d, want 5", got)
	}
	if got := clampMaxFileBytes(0); got != DefaultMaxFileBytes {
		t.Fatalf("clampMaxFileBytes(0) = %d, want %d", got, DefaultMaxFileBytes)
	}
	if got := clampMaxFileBytes(1 << 60); got != maxAllowedFileBytes {
		t.Fatalf("clampMaxFileBytes(1<<60) = %d, want %d", got, maxAllowedFileBytes)
	}
	if _, err := doubleBytes(1 << 62); err == nil {
		t.Fatalf("expected doubleBytes overflow error")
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

func TestInboundSessionCancelAndPartialBatchReporting(t *testing.T) {
	mn := newMemNet()
	dirB := t.TempDir()
	dB, cleanB := startTestDaemon(t, dirB, &spyFirewall{}, mn, 54635, 0, nil)
	defer cleanB()

	evsB := make(chan IPCResponse, 32)
	connB := newTestRPCClientWithEvents(t, dB, PeerIdentity{UID: 12305, GID: 12305, AppID: "localsend"}, evsB)
	defer connB.Close()

	if r := connB.call(t, IPCRequest{Op: "start_receive", DurationSec: 120, DestSubdir: "received"}); !r.OK {
		t.Fatalf("start_receive: %+v", r)
	}

	senderID, err := LoadOrCreateIdentity(t.TempDir())
	if err != nil {
		t.Fatalf("sender identity: %v", err)
	}
	senderHTTP := newMemMTLSClient(t, senderID, mn)
	baseURL := "https://127.0.0.1:54635"

	// 1. Receiver cancel_transfer closes the localgo session so subsequent /upload gets 403!
	type prepRes struct {
		code      int
		sessionID string
		token     string
	}
	prepCh := make(chan prepRes, 1)
	go func() {
		code, sid, tok := postPrepareUpload(t, senderHTTP, baseURL, "Phone", senderID.Fingerprint, "clip.bin", 16, "application/octet-stream")
		prepCh <- prepRes{code: code, sessionID: sid, token: tok}
	}()
	pend1 := waitPendingTransferID(t, connB)
	if r := connB.call(t, IPCRequest{Op: "respond_incoming", TransferID: pend1, Accept: true}); !r.OK {
		t.Fatalf("accept #1: %+v", r)
	}
	pr1 := <-prepCh
	if pr1.code != http.StatusOK || pr1.sessionID != pend1 {
		t.Fatalf("expected sessionID == pendingID (%q), got %+v", pend1, pr1)
	}
	drainEvents(evsB)
	if r := connB.call(t, IPCRequest{Op: "cancel_transfer"}); !r.OK {
		t.Fatalf("cancel_transfer #1: %+v", r)
	}
	done1 := waitTransferDoneEvent(t, evsB)
	if done1.Transfer == nil || done1.Transfer.State != "cancelled" {
		t.Fatalf("expected cancelled transfer_done, got %+v", done1)
	}
	// Attempting /upload after receiver cancel must be rejected (403), NOT accepted!
	upReq, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/localsend/v2/upload?sessionId=%s&fileId=f1&token=%s", baseURL, pr1.sessionID, pr1.token), bytes.NewReader([]byte("0123456789abcdef")))
	upResp, err := senderHTTP.Do(upReq)
	if err != nil {
		t.Fatalf("post upload after cancel: %v", err)
	}
	upResp.Body.Close()
	if upResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on upload after CancelSession, got %d", upResp.StatusCode)
	}

	// 2. Sender /cancel immediately notifies receiving app with state="cancelled"!
	prepCh2 := make(chan prepRes, 1)
	go func() {
		code, sid, tok := postPrepareUpload(t, senderHTTP, baseURL, "Phone", senderID.Fingerprint, "clip2.bin", 16, "application/octet-stream")
		prepCh2 <- prepRes{code: code, sessionID: sid, token: tok}
	}()
	pend2 := waitPendingTransferID(t, connB)
	if r := connB.call(t, IPCRequest{Op: "respond_incoming", TransferID: pend2, Accept: true}); !r.OK {
		t.Fatalf("accept #2: %+v", r)
	}
	pr2 := <-prepCh2
	drainEvents(evsB)
	cancelReq, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/localsend/v2/cancel?sessionId=%s", baseURL, pr2.sessionID), nil)
	cancelResp, err := senderHTTP.Do(cancelReq)
	if err != nil {
		t.Fatalf("post /cancel: %v", err)
	}
	cancelResp.Body.Close()
	done2 := waitTransferDoneEvent(t, evsB)
	if done2.Transfer == nil || done2.Transfer.State != "cancelled" {
		t.Fatalf("expected sender-cancelled transfer_done, got %+v", done2)
	}

	// 3. Multi-file batch with 1 success + 1 failed delivery reports state="partial" with the 1 delivered file.
	stageOK := filepath.Join(dB.storage.IncomingTmpDir(), "ok_file")
	_ = os.WriteFile(stageOK, []byte("good-bytes"), 0o640)
	appDataDir := dB.resolver.AppDataDir(12305)
	dB.mu.Lock()
	var bClientID string
	for cl := range dB.clients {
		bClientID = cl.id
	}
	dB.mu.Unlock()
	dB.proto.mu.Lock()
	dB.proto.inbound = &inboundBatch{
		transferID:    "batch_partial",
		ownerClientID: bClientID,
		ownerPeer:     PeerIdentity{UID: 12305, GID: 12305, AppID: "localsend"},
		appDataDir:    appDataDir,
		destSubdir:    "received",
		senderAlias:   "Phone",
		filesTotal:    2,
		bytesTotal:    20,
		fileBytes:     map[string]int64{},
	}
	dB.proto.activeTr = &ActiveTransfer{
		TransferID:    "batch_partial",
		Direction:     "in",
		PeerAlias:     "Phone",
		FilesTotal:    2,
		BytesTotal:    20,
		State:         "transferring",
		ownerClientID: bClientID,
		ownerApp:      "localsend",
	}
	dB.proto.mu.Unlock()
	drainEvents(evsB)
	dB.proto.handleCompleteEvent(map[string]interface{}{
		"sessionId":   "batch_partial",
		"file":        "good.txt",
		"senderAlias": "Phone",
		"path":        stageOK,
		"fileType":    "text/plain",
	})
	dB.proto.handleCompleteEvent(map[string]interface{}{
		"sessionId":   "batch_partial",
		"file":        "missing.txt",
		"senderAlias": "Phone",
		"path":        filepath.Join(dB.storage.IncomingTmpDir(), "does_not_exist"),
		"fileType":    "text/plain",
	})
	donePartial := waitTransferDoneEvent(t, evsB)
	if donePartial.OK || donePartial.Transfer == nil || donePartial.Transfer.State != "partial" || len(donePartial.Files) != 1 {
		t.Fatalf("expected partial transfer_done with 1 delivered file, got %+v (tr=%+v)", donePartial, donePartial.Transfer)
	}
}

func TestDiscoveryBlocksDowngradeHijackAndRefusesHTTPPeers(t *testing.T) {
	dir := t.TempDir()
	d, cleanup := startTestDaemon(t, dir, &spyFirewall{}, newMemNet(), 54638, 0, nil)
	defer cleanup()

	c := newTestRPCClientAs(t, d, PeerIdentity{UID: 12305, GID: 12305, AppID: "localsend"})
	defer c.Close()
	if r := c.call(t, IPCRequest{Op: "start_discovery", DurationSec: 60}); !r.OK {
		t.Fatalf("start_discovery: %+v", r)
	}

	fp := strings.Repeat("AB", 32)
	_ = d.settings.TrustDeviceForApp("localsend", fp, "My iPhone", "iPhone")

	// 1. Register legitimate HTTPS peer.
	d.discovery.RecordDevice(&lgmodel.Device{
		IP:          "172.16.222.105",
		Port:        53317,
		Protocol:    lgmodel.ProtocolTypeHTTPS,
		Alias:       "My iPhone",
		Fingerprint: fp,
	})
	p, ok := d.discovery.GetPeer(fp)
	if !ok || p.Protocol != "https" || p.IP != "172.16.222.105" {
		t.Fatalf("unexpected initial peer: ok=%v peer=%+v", ok, p)
	}

	// 2. Attempt HTTPS -> HTTP downgrade on same fingerprint: must be ignored.
	d.discovery.RecordDevice(&lgmodel.Device{
		IP:          "172.16.222.105",
		Port:        53317,
		Protocol:    lgmodel.ProtocolTypeHTTP,
		Alias:       "My iPhone",
		Fingerprint: fp,
	})
	p, _ = d.discovery.GetPeer(fp)
	if p.Protocol != "https" {
		t.Fatalf("expected HTTPS->HTTP downgrade blocked, got protocol=%q", p.Protocol)
	}

	// 3. Attempt unverified IP hijack on live fingerprinted peer: must be ignored.
	d.discovery.RecordDevice(&lgmodel.Device{
		IP:          "172.16.222.250",
		Port:        53317,
		Protocol:    lgmodel.ProtocolTypeHTTPS,
		Alias:       "Evil Phone",
		Fingerprint: fp,
	})
	p, _ = d.discovery.GetPeer(fp)
	if p.IP != "172.16.222.105" {
		t.Fatalf("expected unverified IP hijack blocked, got ip=%q", p.IP)
	}

	// 4. Plain HTTP peer must NEVER be marked Trusted, and send_file to it must be rejected (403 insecure_peer).
	httpFP := strings.Repeat("CD", 32)
	_ = d.settings.TrustDeviceForApp("localsend", httpFP, "Plain Mac", "macOS")
	d.discovery.RecordDevice(&lgmodel.Device{
		IP:          "172.16.222.106",
		Port:        53317,
		Protocol:    lgmodel.ProtocolTypeHTTP,
		Alias:       "Plain Mac",
		Fingerprint: httpFP,
	})
	for _, peer := range d.discovery.PeersForApp("localsend") {
		if peer.ID == httpFP && peer.Trusted {
			t.Fatalf("plain HTTP peer must never be reported as Trusted")
		}
	}
	sample := filepath.Join(dir, "oap", "oap_12305", "data", "note.txt")
	_ = os.WriteFile(sample, []byte("secret"), 0o640)
	res := c.call(t, IPCRequest{Op: "send_file", PeerID: httpFP, Path: sample})
	if res.OK || res.Status != 403 || res.Code != "insecure_peer" {
		t.Fatalf("expected 403 insecure_peer sending to plain HTTP peer, got %+v", res)
	}
}

func TestC12InputValidationMimeAndR10DisabledRoutes(t *testing.T) {
	if got := guessMimeType("route.gpx"); got != "application/gpx+xml" {
		t.Fatalf("guessMimeType(route.gpx) = %q, want application/gpx+xml", got)
	}
	if got := guessMimeType("config.xml"); got != "application/xml" {
		t.Fatalf("guessMimeType(config.xml) = %q, want application/xml", got)
	}

	mn := newMemNet()
	dir := t.TempDir()
	d, cleanup := startTestDaemon(t, dir, &spyFirewall{}, mn, 54639, 0, nil)
	defer cleanup()

	c := newTestRPCClientAs(t, d, PeerIdentity{UID: 12305, GID: 12305, AppID: "localsend"})
	defer c.Close()

	sample := filepath.Join(dir, "oap", "oap_12305", "data", "a.txt")
	_ = os.WriteFile(sample, []byte("hi"), 0o640)
	if r := c.call(t, IPCRequest{Op: "send_file", PeerID: "", Path: sample}); r.OK || r.Status != 400 || r.Code != "invalid_request" {
		t.Fatalf("expected 400 invalid_request for empty peerId, got %+v", r)
	}

	// Start server and verify R-10: web-upload and download endpoints remain disabled (404/403).
	if r := c.call(t, IPCRequest{Op: "start_discovery", DurationSec: 60}); !r.OK {
		t.Fatalf("start_discovery: %+v", r)
	}
	clientID, _ := LoadOrCreateIdentity(t.TempDir())
	httpClient := newMemMTLSClient(t, clientID, mn)
	base := "https://127.0.0.1:54639"

	routes := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/drop"},
		{http.MethodPost, "/api/localgo/web-upload"},
		{http.MethodPost, "/api/localgo/web-text"},
		{http.MethodPost, "/api/localsend/v2/prepare-download"},
	}
	for _, rt := range routes {
		req, _ := http.NewRequest(rt.method, base+rt.path, nil)
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s request failed: %v", rt.method, rt.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("expected %s %s disabled (403/404/405), got %d", rt.method, rt.path, resp.StatusCode)
		}
	}
}

func TestIPCContractMetadataSeqErrorCodesAndEventWait(t *testing.T) {
	// 1. classifySendError maps typed *lgsend.HTTPStatusError via errors.As.
	errCases := []struct {
		err      error
		wantCode string
	}{
		{&lgsend.HTTPStatusError{Stage: "prepare", StatusCode: 403, StatusText: "Forbidden"}, "peer_declined"},
		{&lgsend.HTTPStatusError{Stage: "prepare", StatusCode: 409, StatusText: "Conflict"}, "peer_busy"},
		{&lgsend.HTTPStatusError{Stage: "prepare", StatusCode: 401, StatusText: "Unauthorized", Detail: "PIN required"}, "pin_required"},
		{&lgsend.HTTPStatusError{Stage: "upload", StatusCode: 422, StatusText: "422 Unprocessable Entity"}, "checksum_mismatch"},
		{&lgsend.HTTPStatusError{Stage: "upload", StatusCode: 500, StatusText: "500 Internal Server Error"}, "peer_error"},
		{context.Canceled, "cancelled"},
		{context.DeadlineExceeded, "timeout"},
	}
	for _, tc := range errCases {
		gotCode, gotMsg := classifySendError(tc.err)
		if gotCode != tc.wantCode || gotMsg == "" {
			t.Fatalf("classifySendError(%v) = (%q, %q), want code %q", tc.err, gotCode, gotMsg, tc.wantCode)
		}
	}

	// 2. ping & state advertise apiVersion, capabilities, and monotonic seq; unknown op has error code.
	mn := newMemNet()
	dirA := t.TempDir()
	dirB := t.TempDir()
	dA, cleanA := startTestDaemon(t, dirA, &spyFirewall{}, mn, 54641, 0, nil)
	defer cleanA()
	dB, cleanB := startTestDaemon(t, dirB, &spyFirewall{}, mn, 54642, 0, nil)
	defer cleanB()

	evsA := make(chan IPCResponse, 32)
	connA := newTestRPCClientWithEvents(t, dA, PeerIdentity{UID: 12301, GID: 12301, AppID: "sender_app"}, evsA)
	defer connA.Close()
	connB := newTestRPCClientAs(t, dB, PeerIdentity{UID: 12305, GID: 12305, AppID: "localsend"})
	defer connB.Close()

	ping := connA.call(t, IPCRequest{Op: "ping"})
	if !ping.OK || ping.APIVersion != DaemonAPIVersion || len(ping.Capabilities) == 0 || ping.State == nil || ping.State.Seq == 0 {
		t.Fatalf("ping missing IPC contract metadata: %+v (state=%+v)", ping, ping.State)
	}
	st2 := connA.call(t, IPCRequest{Op: "state"})
	if !st2.OK || st2.State == nil || st2.State.Seq <= ping.State.Seq {
		t.Fatalf("expected strictly increasing state seq: ping=%d state=%d", ping.State.Seq, st2.State.Seq)
	}
	unk := connA.call(t, IPCRequest{Op: "no_such_op"})
	if unk.OK || unk.Code != "unknown_op" {
		t.Fatalf("expected unknown_op code, got %+v", unk)
	}

	// 3. send_file reply carries transferId matching transfer_done.transfer.transferId + errorCode on decline.
	_ = connA.call(t, IPCRequest{Op: "start_discovery", DurationSec: 60})
	_ = connB.call(t, IPCRequest{Op: "start_discovery", DurationSec: 60})
	if err := dA.discovery.ProbePeer("https", "127.0.0.1", 54642); err != nil {
		t.Fatalf("ProbePeer: %v", err)
	}
	peerID := dA.discovery.Peers()[0].ID
	sample := filepath.Join(dirA, "oap", "oap_12301", "data", "meta.txt")
	_ = os.WriteFile(sample, []byte("hello"), 0o640)
	drainEvents(evsA)
	sendResp := connA.call(t, IPCRequest{Op: "send_file", PeerID: peerID, Path: sample})
	if !sendResp.OK || sendResp.TransferID == "" {
		t.Fatalf("expected transferId in send_file reply, got %+v", sendResp)
	}
	doneEv := waitTransferDoneEvent(t, evsA)
	if doneEv.Transfer == nil || doneEv.Transfer.TransferID != sendResp.TransferID || doneEv.ErrorCode != "peer_declined" {
		t.Fatalf("expected matching transferId %q and errorCode peer_declined, got %+v (tr=%+v)", sendResp.TransferID, doneEv, doneEv.Transfer)
	}

	// 4. Event-driven Discovery.WaitForPeer wakes promptly when peer arrives.
	targetFP := strings.Repeat("EF", 32)
	waitStart := time.Now()
	go func() {
		time.Sleep(25 * time.Millisecond)
		dA.discovery.RecordDevice(&lgmodel.Device{
			IP:          "172.16.222.199",
			Port:        53317,
			Protocol:    lgmodel.ProtocolTypeHTTPS,
			Alias:       "Fast Peer",
			Fingerprint: targetFP,
		})
	}()
	wCtx, wCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer wCancel()
	gotPeer, found := dA.discovery.WaitForPeer(wCtx, targetFP)
	if !found || gotPeer.ID != targetFP || time.Since(waitStart) > 500*time.Millisecond {
		t.Fatalf("WaitForPeer failed or was slow: found=%v peer=%+v dur=%s", found, gotPeer, time.Since(waitStart))
	}
}

func (c *testRPCClient) Close() { _ = c.conn.Close() }

func (c *testRPCClient) call(t *testing.T, req IPCRequest) IPCResponse {
	t.Helper()
	req.RID = randomID(4)
	raw, _ := json.Marshal(req)
	raw = append(raw, '\n')
	if c.async {
		ch := make(chan IPCResponse, 1)
		c.mu.Lock()
		c.replies[req.RID] = ch
		c.mu.Unlock()
		if _, err := c.conn.Write(raw); err != nil {
			t.Fatalf("rpc write: %v", err)
		}
		select {
		case resp := <-ch:
			return resp
		case <-time.After(5 * time.Second):
			t.Fatalf("rpc read timeout (%s)", req.Op)
			return IPCResponse{}
		}
	}
	if _, err := c.conn.Write(raw); err != nil {
		t.Fatalf("rpc write: %v", err)
	}
	_ = c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		line, err := c.rd.ReadString('\n')
		if err != nil {
			t.Fatalf("rpc read (%s): %v", req.Op, err)
		}
		var resp IPCResponse
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			continue
		}
		if resp.Type == "reply" && resp.RID == req.RID {
			return resp
		}
	}
}
