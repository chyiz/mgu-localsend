package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	lgmodel "github.com/bethropolis/localgo/pkg/model"
	lgsend "github.com/bethropolis/localgo/pkg/send"
)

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
