package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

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

func TestSendFileMissingSandboxVsForbiddenCodes(t *testing.T) {
	mn := newMemNet()
	dir := t.TempDir()
	d, cleanup := startTestDaemon(t, dir, &spyFirewall{}, mn, 54083, 0, nil)
	defer cleanup()

	peerA := PeerIdentity{UID: 12301, GID: 12301, AppID: "localsend"}
	conn := newTestRPCClientAs(t, d, peerA)
	defer conn.Close()

	// Missing file inside caller's own AppDataDir -> 404 file_not_found
	missingOwn := filepath.Join(dir, "oap", "oap_12301", "data", "received", "gone.txt")
	if r := conn.call(t, IPCRequest{Op: "send_file", PeerID: "PEER1", Path: missingOwn}); r.OK || r.Status != 404 || r.Code != "file_not_found" {
		t.Fatalf("expected 404 file_not_found for missing file in AppDataDir, got %+v", r)
	}

	// Missing file inside USBRoot -> 404 file_not_found
	_ = os.MkdirAll(filepath.Join(dir, "usb"), 0o755)
	missingUSB := filepath.Join(dir, "usb", "BMW_USB", "unplugged.gpx")
	if r := conn.call(t, IPCRequest{Op: "send_file", PeerID: "PEER1", Path: missingUSB}); r.OK || r.Status != 404 || r.Code != "file_not_found" {
		t.Fatalf("expected 404 file_not_found for missing file in USBRoot, got %+v", r)
	}

	// Missing file in /tmp -> 403 forbidden (no cross-app existence probing in /tmp)
	missingTmp := filepath.Join("/tmp", "mgu_localsend_nonexistent_probe_test_file.txt")
	if r := conn.call(t, IPCRequest{Op: "send_file", PeerID: "PEER1", Path: missingTmp}); r.OK || r.Status != 403 || r.Code != "forbidden" {
		t.Fatalf("expected 403 forbidden for missing file in /tmp, got %+v", r)
	}

	// Missing file in another app's data dir -> 403 forbidden
	missingOther := filepath.Join(dir, "oap", "oap_12399", "data", "secret.txt")
	if r := conn.call(t, IPCRequest{Op: "send_file", PeerID: "PEER1", Path: missingOther}); r.OK || r.Status != 403 || r.Code != "forbidden" {
		t.Fatalf("expected 403 forbidden for missing file in other app data dir, got %+v", r)
	}

	// send_multiple_files also returns 404 file_not_found for missing file in AppDataDir
	if r := conn.call(t, IPCRequest{Op: "send_multiple_files", PeerID: "PEER1", Files: []IPCFileSpec{{Path: missingOwn}}}); r.OK || r.Status != 404 || r.Code != "file_not_found" {
		t.Fatalf("expected 404 file_not_found for send_multiple_files missing AppDataDir file, got %+v", r)
	}
}
