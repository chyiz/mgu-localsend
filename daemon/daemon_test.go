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
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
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
	// Reloading from disk must preserve exact same fingerprint.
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

func TestSettingsStoreAndRegenerateAlias(t *testing.T) {
	dir := t.TempDir()
	s, err := LoadSettingsStore(dir)
	if err != nil {
		t.Fatalf("LoadSettingsStore: %v", err)
	}
	snap := s.Snapshot()
	if snap.AutoOffSec != 300 || snap.AutoAcceptTrusted {
		t.Fatalf("unexpected defaults: %+v", snap)
	}
	if len(strings.Fields(snap.Alias)) != 2 {
		t.Fatalf("expected random alias on init, got %q", snap.Alias)
	}

	next, err := s.RegenerateAlias()
	if err != nil {
		t.Fatalf("RegenerateAlias: %v", err)
	}
	if next.Alias == snap.Alias {
		t.Fatalf("expected regenerated alias to differ from %q", snap.Alias)
	}

	badSec := 999
	if _, err := s.Update(nil, &badSec, nil); err == nil {
		t.Fatalf("expected error for invalid autoOffSec")
	}

	goodSec := 600
	autoAccept := true
	updated, err := s.Update(nil, &goodSec, &autoAccept)
	if err != nil || updated.AutoOffSec != 600 || !updated.AutoAcceptTrusted {
		t.Fatalf("unexpected update result: %+v err=%v", updated, err)
	}

	// Reload verifies persistence.
	s2, err := LoadSettingsStore(dir)
	if err != nil {
		t.Fatalf("reload settings: %v", err)
	}
	if s2.Snapshot().Alias != next.Alias || s2.Snapshot().AutoOffSec != 600 || !s2.Snapshot().AutoAcceptTrusted {
		t.Fatalf("settings not persisted: %+v", s2.Snapshot())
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

	// Ensure while all 5 rules exist should NOT re-insert.
	if err := fw.Ensure(); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if len(inserted) != 5 {
		t.Fatalf("Ensure unexpectedly re-inserted rules: %d", len(inserted))
	}

	// Simulate firewalldz reload wiping chains -> Ensure restores all 5 rules.
	inChain = ""
	outChain = ""
	if err := fw.Ensure(); err != nil {
		t.Fatalf("Ensure after reload: %v", err)
	}
	if len(inserted) != 10 {
		t.Fatalf("expected Ensure to re-insert 5 rules after reload, got total %d", len(inserted))
	}

	// Disable must delete tagged rules.
	if err := fw.Disable(); err != nil {
		t.Fatalf("Disable: %v", err)
	}
	if len(deleted) == 0 || inChain != "" || outChain != "" {
		t.Fatalf("expected all rules deleted, deleted=%v in=%q out=%q", deleted, inChain, outChain)
	}
}

func TestParseARPTable(t *testing.T) {
	sample := `IP address       HW type     Flags       HW address            Mask     Device
160.48.199.16    0x1         0x2         7c:fc:3c:b4:9c:ec     *        vlan73
172.16.222.105   0x1         0x2         7e:26:ec:ff:fd:98     *        wlan_bridge
172.16.222.106   0x1         0x2         1a:59:62:5d:e4:ab     *        wlan_bridge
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
	_ = os.MkdirAll(appAData, 0o755)
	_ = os.MkdirAll(appBData, 0o755)

	fileA := filepath.Join(appAData, "capture.jsonl")
	fileB := filepath.Join(appBData, "secret.json")
	_ = os.WriteFile(fileA, []byte("{}\n"), 0o644)
	_ = os.WriteFile(fileB, []byte("secret"), 0o644)

	escapeLink := filepath.Join(appAData, "escape.json")
	_ = os.Symlink(fileB, escapeLink)

	resolver := &PeerResolver{OAPRoot: oapRoot, MainAppUID: 12201, USBRoot: usbRoot}
	peerA := PeerIdentity{UID: 12301, GID: 12301, AppID: "hybrid_capture"}

	if _, _, err := resolver.ValidateReadableFile(peerA, fileA, false); err != nil {
		t.Fatalf("expected own data file allowed, got: %v", err)
	}
	if _, _, err := resolver.ValidateReadableFile(peerA, fileB, false); err == nil {
		t.Fatalf("expected other app's file to be rejected")
	}
	if _, _, err := resolver.ValidateReadableFile(peerA, escapeLink, false); err == nil {
		t.Fatalf("expected symlink escape to be rejected")
	}
	if _, err := resolver.ValidateClaimDest(peerA, "../../etc/evil"); err == nil {
		t.Fatalf("expected path traversal claim dest to be rejected")
	}
	if dest, err := resolver.ValidateClaimDest(peerA, "imports/layout.json"); err != nil || !strings.HasSuffix(dest, filepath.Join("oap_12301", "data", "imports", "layout.json")) {
		t.Fatalf("expected valid claim dest, got %q err=%v", dest, err)
	}
}

func TestStorageQuotaChecksumAndUSBExport(t *testing.T) {
	dataDir := t.TempDir()
	usbRoot := t.TempDir()
	usbDrive := filepath.Join(usbRoot, "BMW_USB")
	_ = os.MkdirAll(usbDrive, 0o755)

	settings, _ := LoadSettingsStore(dataDir)
	settings.mu.Lock()
	settings.cur.MaxSpoolBytes = 1024
	settings.cur.MinFreeBytes = 0
	settings.mu.Unlock()

	st, err := NewStorage(dataDir, usbRoot, settings)
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}

	// Exceeding quota must fail cleanly.
	if _, err := st.SaveInboxStream(bytes.NewReader(make([]byte, 2048)), "big.bin", "application/octet-stream", "", "Phone", "FP", 2048, nil); err == nil {
		t.Fatalf("expected quota rejection")
	}

	// Bad SHA-256 must fail with ChecksumMismatchError and leave nothing saved.
	_, err = st.SaveInboxStream(strings.NewReader("hello"), "note.txt", "text/plain", "0000000000000000000000000000000000000000000000000000000000000000", "Phone", "FP", 5, nil)
	if err == nil {
		t.Fatalf("expected checksum mismatch error")
	}
	if len(st.List("inbox", "")) != 0 {
		t.Fatalf("expected empty inbox after checksum error")
	}

	// Valid save + export to USB twice (tests deduplication).
	item, err := st.SaveInboxStream(strings.NewReader("hello bmw"), "trip.txt", "text/plain", "", "Phone", "FP", 9, nil)
	if err != nil {
		t.Fatalf("SaveInboxStream: %v", err)
	}
	p1, err := st.ExportInboxToUSB(item.ID, "BMW_USB")
	if err != nil {
		t.Fatalf("ExportInboxToUSB #1: %v", err)
	}
	p2, err := st.ExportInboxToUSB(item.ID, "BMW_USB")
	if err != nil {
		t.Fatalf("ExportInboxToUSB #2: %v", err)
	}
	if p1 == p2 || !strings.Contains(p2, "trip (1).txt") {
		t.Fatalf("expected deduplicated USB filename, got p1=%q p2=%q", p1, p2)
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

func TestEndToEndTwoWayMTLSAndOnDemandBatteryLifecycle(t *testing.T) {
	// Spin up TWO full Daemons on 127.0.0.1 (ephemeral ports) to test:
	//  1. Zero firewall/network activity at start and during offline outbox enqueue
	//  2. On-demand activation, mTLS file send & receive with Always Ask -> Accept
	//  3. Trusted auto-accept on second transfer when enabled
	//  4. Always Ask -> Decline returns 403
	//  5. Immediate firewall teardown on stop_sharing + clean idle auto-exit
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

	// Verify idle exit fires cleanly when no clients are connected and sharing is off.
	select {
	case <-idleExited:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected daemonA to trigger idle auto-exit with 0 clients")
	}

	// Re-start daemonA with longer idle exit for transfer testing.
	cleanupA()
	daemonA, cleanupA = startTestDaemon(t, dirA, fwA, mn, 54001, 5*time.Second, nil)
	defer cleanupA()

	// 1. Offline outbox enqueue MUST NOT touch firewall or open network ports.
	samplePath := filepath.Join(dirA, "capture.jsonl")
	sampleData := []byte("{\"ts\":1,\"ice\":false,\"speed\":62}\n")
	_ = os.WriteFile(samplePath, sampleData, 0o644)

	connA := newTestRPCClient(t, daemonA)
	defer connA.Close()
	connB := newTestRPCClient(t, daemonB)
	defer connB.Close()

	enqResp := connA.call(t, IPCRequest{Op: "enqueue_outbox", Path: samplePath, Title: "Highway Run"})
	if !enqResp.OK || enqResp.Item == nil {
		t.Fatalf("enqueue_outbox failed: %+v", enqResp)
	}
	fwA.mu.Lock()
	enCount := fwA.enableCount
	fwA.mu.Unlock()
	if enCount != 0 {
		t.Fatalf("offline enqueue_outbox must not enable firewall (got %d enables)", enCount)
	}

	// 2. Start on-demand sharing on both A and B.
	stA := connA.call(t, IPCRequest{Op: "start_sharing", DurationSec: 180})
	stB := connB.call(t, IPCRequest{Op: "start_sharing", DurationSec: 180})
	if !stA.OK || !stA.State.Active || !stB.OK || !stB.State.Active {
		t.Fatalf("start_sharing failed: A=%+v B=%+v", stA, stB)
	}
	if !fwA.active || !fwB.active {
		t.Fatalf("expected firewalls active during sharing session")
	}

	// Register B in A's peer table via real HTTPS mTLS /api/localsend/v2/register.
	if err := daemonA.discovery.ProbePeer("https", "127.0.0.1", stB.State.Port); err != nil {
		t.Fatalf("mTLS /register A->B failed: %v", err)
	}
	peersA := daemonA.discovery.Peers()
	if len(peersA) != 1 || peersA[0].Fingerprint != daemonB.identity.Fingerprint {
		t.Fatalf("expected B in A's peer list, got %+v", peersA)
	}

	// 3. Send outbox file A -> B while B is in default "Always Ask" mode.
	sendResp := connA.call(t, IPCRequest{Op: "send_outbox", PeerID: peersA[0].ID, FileID: enqResp.Item.ID})
	if !sendResp.OK {
		t.Fatalf("send_outbox failed: %+v", sendResp)
	}

	// Wait for pending incoming prompt to appear on B.
	var pendingID string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		sb := connB.call(t, IPCRequest{Op: "state"})
		if sb.State != nil && sb.State.PendingIncoming != nil {
			pendingID = sb.State.PendingIncoming.TransferID
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if pendingID == "" {
		t.Fatalf("expected pending incoming prompt on B")
	}

	// Driver taps Accept on B.
	accResp := connB.call(t, IPCRequest{Op: "respond_incoming", TransferID: pendingID, Accept: true})
	if !accResp.OK {
		t.Fatalf("respond_incoming accept failed: %+v", accResp)
	}

	// Wait for inbox item on B and verify exact byte contents.
	var inboxItems []SpoolItem
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		lr := connB.call(t, IPCRequest{Op: "list_inbox"})
		if len(lr.Items) == 1 {
			inboxItems = lr.Items
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if len(inboxItems) != 1 {
		t.Fatalf("expected 1 inbox item on B, got %d", len(inboxItems))
	}
	if inboxItems[0].StoredPath == "" {
		t.Fatalf("expected inbox item StoredPath to be populated")
	}
	_, savedDiskPath, err := daemonB.storage.GetPath("inbox", inboxItems[0].ID)
	if err != nil {
		t.Fatalf("GetPath inbox: %v", err)
	}
	gotBytes, _ := os.ReadFile(savedDiskPath)
	if !bytes.Equal(gotBytes, sampleData) {
		t.Fatalf("received file bytes mismatch: got %q want %q", gotBytes, sampleData)
	}
	// Accepting once records A as a trusted device.
	if !daemonB.settings.IsTrusted(daemonA.identity.Fingerprint) {
		t.Fatalf("expected A to be recorded in B's trusted devices after Accept")
	}

	// 4. Enable AutoAcceptTrusted on B -> second transfer completes without user prompt!
	yes := true
	if r := connB.call(t, IPCRequest{Op: "set_settings", AutoAccept: &yes}); !r.OK {
		t.Fatalf("set_settings autoAccept failed: %+v", r)
	}
	if r := connA.call(t, IPCRequest{Op: "send_outbox", PeerID: peersA[0].ID, FileID: enqResp.Item.ID}); !r.OK {
		t.Fatalf("second send_outbox failed: %+v", r)
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		lr := connB.call(t, IPCRequest{Op: "list_inbox"})
		if len(lr.Items) == 2 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if lr := connB.call(t, IPCRequest{Op: "list_inbox"}); len(lr.Items) != 2 {
		t.Fatalf("expected auto-accepted second file in B inbox, got %d", len(lr.Items))
	}

	// 5. Disable AutoAcceptTrusted -> test Decline flow returns cleanly with no new file.
	no := false
	if r := connB.call(t, IPCRequest{Op: "set_settings", AutoAccept: &no}); !r.OK {
		t.Fatalf("set_settings autoAccept=false failed: %+v", r)
	}
	if r := connA.call(t, IPCRequest{Op: "send_outbox", PeerID: peersA[0].ID, FileID: enqResp.Item.ID}); !r.OK {
		t.Fatalf("third send_outbox failed: %+v", r)
	}
	pendingID = ""
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		sb := connB.call(t, IPCRequest{Op: "state"})
		if sb.State != nil && sb.State.PendingIncoming != nil {
			pendingID = sb.State.PendingIncoming.TransferID
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if pendingID == "" {
		t.Fatalf("expected pending incoming prompt for decline test")
	}
	if r := connB.call(t, IPCRequest{Op: "respond_incoming", TransferID: pendingID, Accept: false}); !r.OK {
		t.Fatalf("respond_incoming decline failed: %+v", r)
	}
	time.Sleep(150 * time.Millisecond)
	if lr := connB.call(t, IPCRequest{Op: "list_inbox"}); len(lr.Items) != 2 {
		t.Fatalf("declined transfer must not add file to inbox, got %d", len(lr.Items))
	}

	// 6. Stop sharing -> firewalls immediately disabled & server stops accepting.
	connA.call(t, IPCRequest{Op: "stop_sharing"})
	connB.call(t, IPCRequest{Op: "stop_sharing"})
	if fwA.active || fwB.active {
		t.Fatalf("expected firewalls disabled after stop_sharing")
	}
}

func TestOutboundMTLSWithMismatchedAcceptableCAs(t *testing.T) {
	// Reproduces LocalSend v2.2 (iOS/Rust): server mandates a client certificate AND advertises
	// its own self-signed DN ("CN=LocalSend User") in CertificateRequest.AcceptableCAs.
	// Without tls.Config.GetClientCertificate, Go omits the client cert and fails with
	// "remote error: tls: certificate required".
	dir := t.TempDir()
	settings, err := LoadSettingsStore(dir)
	if err != nil {
		t.Fatalf("LoadSettingsStore: %v", err)
	}
	id, err := LoadOrCreateIdentity(filepath.Join(dir, "identity"))
	if err != nil {
		t.Fatalf("LoadOrCreateIdentity: %v", err)
	}
	st, err := NewStorage(dir, filepath.Join(dir, "usb"), settings)
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}

	// Build a foreign self-signed server cert with DN "CN=LocalSend User" and put it in ClientCAs.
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
		ClientCAs:    caPool, // Advertises CN=LocalSend User in AcceptableCAs!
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
	if tr.State != "done" {
		t.Fatalf("expected transfer state done, got %+v", tr)
	}
	if gotClientFP != id.Fingerprint {
		t.Fatalf("server saw client fingerprint %q, want %q", gotClientFP, id.Fingerprint)
	}
	if !bytes.Equal(gotUpload, want) {
		t.Fatalf("uploaded bytes mismatch: got %q want %q", gotUpload, want)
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

	connA := newTestRPCClientAs(t, daemonA, PeerIdentity{
		UID:   12302,
		GID:   12302,
		PID:   os.Getpid(),
		AppID: "oap_12302",
	})
	defer connA.Close()
	connB := newTestRPCClient(t, daemonB)
	defer connB.Close()

	stA := connA.call(t, IPCRequest{Op: "start_sharing", DurationSec: 180})
	stB := connB.call(t, IPCRequest{Op: "start_sharing", DurationSec: 180})
	if !stA.OK || !stB.OK {
		t.Fatalf("start_sharing failed: A=%+v B=%+v", stA, stB)
	}
	if err := daemonA.discovery.ProbePeer("https", "127.0.0.1", stB.State.Port); err != nil {
		t.Fatalf("ProbePeer A->B failed: %v", err)
	}
	peersA := daemonA.discovery.Peers()
	if len(peersA) != 1 {
		t.Fatalf("expected 1 peer on A, got %+v", peersA)
	}

	// Empty file list must be rejected.
	if r := connA.call(t, IPCRequest{Op: "send_multiple_files", PeerID: peersA[0].ID}); r.OK {
		t.Fatalf("expected empty send_multiple_files to fail")
	}

	// Prepare two valid files inside app A's data dir and one forbidden path in another app's dir.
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

	// Sandbox check: a batch containing any disallowed path must be rejected cleanly.
	if r := connA.call(t, IPCRequest{
		Op:     "send_multiple_files",
		PeerID: peersA[0].ID,
		Files: []IPCFileSpec{
			{Path: f1, Title: "DriveRecorder_1.mp4", MimeType: "video/mp4"},
			{Path: forbidden, Title: "secret.txt"},
		},
	}); r.OK {
		t.Fatalf("expected sandbox violation in send_multiple_files to be rejected")
	}

	// Valid multi-file batch -> ONE incoming prompt on B with TotalFiles == 2.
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
		time.Sleep(30 * time.Millisecond)
	}
	if pendingID == "" || totalFiles != 2 {
		t.Fatalf("expected 1 incoming prompt with TotalFiles=2, got id=%q totalFiles=%d", pendingID, totalFiles)
	}

	// Single Accept on B receives BOTH files cleanly with exact renamed titles and bytes.
	if r := connB.call(t, IPCRequest{Op: "respond_incoming", TransferID: pendingID, Accept: true}); !r.OK {
		t.Fatalf("respond_incoming accept failed: %+v", r)
	}
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		lr := connB.call(t, IPCRequest{Op: "list_inbox"})
		if len(lr.Items) == 2 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	lr := connB.call(t, IPCRequest{Op: "list_inbox"})
	if len(lr.Items) != 2 {
		t.Fatalf("expected 2 received files in B inbox, got %d", len(lr.Items))
	}
	gotByName := map[string][]byte{}
	for _, it := range lr.Items {
		_, diskPath, err := daemonB.storage.GetPath("inbox", it.ID)
		if err != nil {
			t.Fatalf("GetPath inbox %s: %v", it.ID, err)
		}
		raw, _ := os.ReadFile(diskPath)
		gotByName[it.FileName] = raw
	}
	if !bytes.Equal(gotByName["DriveRecorder_1.mp4"], d1) || !bytes.Equal(gotByName["DriveRecorder_2.mp4"], d2) {
		t.Fatalf("received batch contents mismatch: got keys=%v", gotByName)
	}

	connA.call(t, IPCRequest{Op: "stop_sharing"})
	connB.call(t, IPCRequest{Op: "stop_sharing"})
}

func TestOutboundEventRoutingDeclineStateOrderAndCancel(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	fwA := &spyFirewall{}
	fwB := &spyFirewall{}
	mn := newMemNet()

	daemonA, cleanupA := startTestDaemon(t, dirA, fwA, mn, 54021, 5*time.Second, nil)
	defer cleanupA()
	daemonB, cleanupB := startTestDaemon(t, dirB, fwB, mn, 54022, 5*time.Second, nil)
	defer cleanupB()

	// Connect TWO clients to daemonA: a foreground sender (dashcam_sender) and a background app (localsend).
	senderEvs := make(chan IPCResponse, 64)
	bgEvs := make(chan IPCResponse, 64)
	connSender := newTestRPCClientWithEvents(t, daemonA, PeerIdentity{UID: 12302, GID: 12302, PID: os.Getpid(), AppID: "oap_12302"}, senderEvs)
	defer connSender.Close()
	connBg := newTestRPCClientWithEvents(t, daemonA, PeerIdentity{UID: 12201, GID: 12201, PID: os.Getpid(), AppID: "localsend"}, bgEvs)
	defer connBg.Close()
	connB := newTestRPCClient(t, daemonB)
	defer connB.Close()

	stA := connSender.call(t, IPCRequest{Op: "start_sharing", DurationSec: 180})
	stB := connB.call(t, IPCRequest{Op: "start_sharing", DurationSec: 180})
	if !stA.OK || !stB.OK {
		t.Fatalf("start_sharing failed: A=%+v B=%+v", stA, stB)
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

	drain := func(ch chan IPCResponse) {
		for {
			select {
			case <-ch:
			default:
				return
			}
		}
	}
	waitPendingOnB := func() string {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			sb := connB.call(t, IPCRequest{Op: "state"})
			if sb.State != nil && sb.State.PendingIncoming != nil {
				return sb.State.PendingIncoming.TransferID
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for pending incoming prompt on B")
		return ""
	}
	waitTransferDoneAndCheckNoStaleState := func(wantState string) IPCResponse {
		var doneEv IPCResponse
		found := false
		deadline := time.After(4 * time.Second)
		for !found {
			select {
			case ev := <-senderEvs:
				if ev.Type == "transfer_done" {
					doneEv = ev
					found = true
				}
			case <-deadline:
				t.Fatalf("timed out waiting for sender transfer_done (wantState=%s)", wantState)
			}
		}
		if doneEv.Transfer == nil || doneEv.Transfer.State != wantState {
			t.Fatalf("unexpected transfer_done: %+v (wantState=%s)", doneEv.Transfer, wantState)
		}
		// Inspect all subsequent state events for 150ms: NONE may have a stale non-nil ActiveTransfer!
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
	assertNoBgTransferDone := func(phase string) {
		for {
			select {
			case ev := <-bgEvs:
				if ev.Type == "transfer_done" {
					t.Fatalf("background client unexpectedly received outbound transfer_done during %s: %+v", phase, ev.Transfer)
				}
			default:
				return
			}
		}
	}

	// Part A: Receiver declines -> sender gets transfer_done(error: Declined...) with NO stale activeTransfer afterward,
	// and background client gets ZERO transfer_done events.
	drain(senderEvs)
	drain(bgEvs)
	if r := connSender.call(t, IPCRequest{Op: "send_file", PeerID: peersA[0].ID, Path: clipPath, Title: "clip.mp4"}); !r.OK {
		t.Fatalf("send_file failed: %+v", r)
	}
	pendID := waitPendingOnB()
	if r := connB.call(t, IPCRequest{Op: "respond_incoming", TransferID: pendID, Accept: false}); !r.OK {
		t.Fatalf("decline failed: %+v", r)
	}
	declEv := waitTransferDoneAndCheckNoStaleState("error")
	if !strings.Contains(declEv.Transfer.Error, "Declined") {
		t.Fatalf("expected Declined error, got %q", declEv.Transfer.Error)
	}
	assertNoBgTransferDone("decline")

	// Part B: Sender cancels while waiting for receiver -> sender gets transfer_done(cancelled) and NO stale state.
	drain(senderEvs)
	drain(bgEvs)
	if r := connSender.call(t, IPCRequest{Op: "send_file", PeerID: peersA[0].ID, Path: clipPath, Title: "clip.mp4"}); !r.OK {
		t.Fatalf("send_file (cancel test) failed: %+v", r)
	}
	pendB := waitPendingOnB()
	if r := connSender.call(t, IPCRequest{Op: "cancel_transfer"}); !r.OK {
		t.Fatalf("cancel_transfer failed: %+v", r)
	}
	waitTransferDoneAndCheckNoStaleState("cancelled")
	assertNoBgTransferDone("cancel")
	// Clear B's pending prompt from the aborted Part B attempt before Part C.
	_ = connB.call(t, IPCRequest{Op: "respond_incoming", TransferID: pendB, Accept: false})

	// Part C: Receiver accepts -> ONLY sender gets transfer_done(done); background client gets ZERO transfer_done.
	drain(senderEvs)
	drain(bgEvs)
	if r := connSender.call(t, IPCRequest{Op: "send_file", PeerID: peersA[0].ID, Path: clipPath, Title: "clip.mp4"}); !r.OK {
		t.Fatalf("send_file (accept test) failed: %+v", r)
	}
	pendID = waitPendingOnB()
	if r := connB.call(t, IPCRequest{Op: "respond_incoming", TransferID: pendID, Accept: true}); !r.OK {
		t.Fatalf("accept failed: %+v", r)
	}
	waitTransferDoneAndCheckNoStaleState("done")
	assertNoBgTransferDone("accept")

	connSender.call(t, IPCRequest{Op: "stop_sharing"})
	connB.call(t, IPCRequest{Op: "stop_sharing"})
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

func (m *memNet) DialContext(ctx context.Context, _, addr string) (net.Conn, error) {
	m.mu.Lock()
	ln, ok := m.listeners[addr]
	m.mu.Unlock()
	if !ok {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrNotExist}
	}
	c1, c2 := net.Pipe()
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
	st, err := NewStorage(dataDir, filepath.Join(dataDir, "usb"), settings)
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	resolver := &PeerResolver{OAPRoot: filepath.Join(dataDir, "oap"), MainAppUID: 12201, USBRoot: filepath.Join(dataDir, "usb")}

	d := NewDaemon("127.0.0.1", port, idleExit, id, settings, st, fw, resolver, func() {
		if onIdle != nil {
			onIdle()
		}
	})
	// Route HTTPS mTLS client & server through in-memory net.Pipe (runs real TLS 1.3 + HTTP inside sandbox).
	d.proto.SetDialContext(mn.DialContext)
	d.discovery.SetDialContext(mn.DialContext)
	d.listenTCPFn = func(bindIP net.IP, p int) (net.Listener, int, error) {
		addr := bindIP.String() + ":" + string([]byte{
			byte('0' + (p/10000)%10), byte('0' + (p/1000)%10), byte('0' + (p/100)%10), byte('0' + (p/10)%10), byte('0' + p%10),
		})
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

func newTestRPCClient(t *testing.T, d *Daemon) *testRPCClient {
	t.Helper()
	return newTestRPCClientAs(t, d, PeerIdentity{UID: 0, GID: 0, PID: os.Getpid(), AppID: "root"})
}

func newTestRPCClientAs(t *testing.T, d *Daemon, peer PeerIdentity) *testRPCClient {
	t.Helper()
	clientEnd, serverEnd := net.Pipe()
	go d.ServeConn(serverEnd, peer)
	return &testRPCClient{conn: clientEnd, rd: bufio.NewReaderSize(clientEnd, 64*1024)}
}

func newTestRPCClientWithEvents(t *testing.T, d *Daemon, peer PeerIdentity, events chan IPCResponse) *testRPCClient {
	t.Helper()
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
