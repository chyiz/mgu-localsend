package main

import (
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
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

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
