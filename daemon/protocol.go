package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// LocalSend v2.1/v2.2 protocol JSON structures.

type LSFileMeta struct {
	ID       string `json:"id"`
	FileName string `json:"fileName"`
	Size     int64  `json:"size"`
	FileType string `json:"fileType"`
	SHA256   string `json:"sha256,omitempty"`
	Preview  string `json:"preview,omitempty"`
}

type LSPrepareUploadReq struct {
	Info  AnnouncePayload       `json:"info"`
	Files map[string]LSFileMeta `json:"files"`
}

type LSPrepareUploadResp struct {
	SessionID string            `json:"sessionId"`
	Files     map[string]string `json:"files"`
}

// PendingIncoming describes an inbound transfer waiting for driver Accept/Decline.
type PendingIncoming struct {
	TransferID  string       `json:"transferId"`
	SenderAlias string       `json:"senderAlias"`
	SenderModel string       `json:"senderModel,omitempty"`
	SenderIP    string       `json:"senderIp"`
	SenderFP    string       `json:"senderFingerprint"`
	Trusted     bool         `json:"trusted"`
	TotalFiles  int          `json:"totalFiles"`
	TotalBytes  int64        `json:"totalBytes"`
	Files       []LSFileMeta `json:"files"`
	CreatedAt   int64        `json:"createdAt"`
}

// ActiveTransfer tracks live byte progress for either an incoming or outgoing transfer.
type ActiveTransfer struct {
	TransferID  string `json:"transferId"`
	Direction   string `json:"direction"` // "in" or "out"
	PeerAlias   string `json:"peerAlias"`
	CurrentFile string `json:"currentFile"`
	FilesDone   int    `json:"filesDone"`
	FilesTotal  int    `json:"filesTotal"`
	BytesDone   int64  `json:"bytesDone"`
	BytesTotal  int64  `json:"bytesTotal"`
	Percent     int    `json:"percent"`
	State       string `json:"state"` // "waiting", "transferring", "done", "cancelled", "error"
	Error       string `json:"error,omitempty"`
}

type incomingSession struct {
	id          string
	senderAlias string
	senderModel string
	senderIP    string
	senderFP    string
	files       map[string]LSFileMeta
	tokens      map[string]string
	completed   map[string]bool
	totalBytes  int64
	bytesDone   int64
	fileBytes   map[string]int64
	decisionCh  chan bool
	approved    bool
	cancelled   bool
	cancelFn    context.CancelFunc
	createdAt   time.Time
}

// ProtocolHooks receives notifications from the LocalSend server/client engine.
type ProtocolHooks struct {
	OnStateChange    func()
	OnTransferActive func(active bool)
	OnTransferDone   func(tr ActiveTransfer, savedItems []SpoolItem)
}

// ProtocolEngine runs the LocalSend v2.1/v2.2 HTTPS/mTLS server (on-demand) and outbound client.
type ProtocolEngine struct {
	mu          sync.Mutex
	identity    *Identity
	settings    *SettingsStore
	storage     *Storage
	discovery   *Discovery
	hooks       ProtocolHooks
	httpClient  *http.Client
	approvalTTL time.Duration

	server     *http.Server
	listener   net.Listener
	serving    bool
	incoming   map[string]*incomingSession
	pending    *PendingIncoming
	activeTr   *ActiveTransfer
	outCancel  context.CancelFunc
	savedBatch []SpoolItem
}

// NewProtocolEngine creates the LocalSend v2.1/v2.2 engine with mTLS client support.
func NewProtocolEngine(identity *Identity, settings *SettingsStore, storage *Storage, hooks ProtocolHooks) *ProtocolEngine {
	clientCert := identity.TLSCert
	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{clientCert},
		// LocalSend v2.2 servers (e.g. iOS/Rust) advertise their own self-signed DN in
		// CertificateRequest.AcceptableCAs. Without GetClientCertificate, Go's crypto/tls
		// filters Certificates by matching AcceptableCAs and silently sends no client cert,
		// causing "remote error: tls: certificate required". Always present our cert here.
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return &clientCert, nil
		},
		InsecureSkipVerify: true, // LocalSend pins/trusts by self-signed cert SHA-256 fingerprint
		MinVersion:         tls.VersionTLS12,
	}
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig:       tlsCfg,
			DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 15 * time.Second}).DialContext,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: 65 * time.Second, // Allow receiver up to 60s to tap Accept
			DisableKeepAlives:     false,
		},
	}
	return &ProtocolEngine{
		identity:    identity,
		settings:    settings,
		storage:     storage,
		hooks:       hooks,
		httpClient:  client,
		approvalTTL: 60 * time.Second,
		incoming:    map[string]*incomingSession{},
	}
}

// AttachDiscovery connects the discovery peer table to the protocol engine.
func (p *ProtocolEngine) AttachDiscovery(d *Discovery) {
	p.mu.Lock()
	p.discovery = d
	p.mu.Unlock()
}

// HTTPClient returns the shared mTLS-enabled HTTP client for discovery & transfers.
func (p *ProtocolEngine) HTTPClient() *http.Client {
	return p.httpClient
}

// StartServer starts the LocalSend HTTPS server on bindIP:port.
// Uses RequestClientCert so both LocalSend v2.2 (mTLS) and older v2.0/v2.1 clients connect cleanly.
func (p *ProtocolEngine) StartServer(bindIP net.IP, port int) (int, error) {
	p.mu.Lock()
	if p.serving {
		actual := 0
		if addr, ok := p.listener.Addr().(*net.TCPAddr); ok {
			actual = addr.Port
		}
		p.mu.Unlock()
		return actual, nil
	}
	p.mu.Unlock()

	rawLn, err := net.Listen("tcp4", fmt.Sprintf("%s:%d", bindIP.String(), port))
	if err != nil {
		return 0, fmt.Errorf("listen tcp %s:%d: %w", bindIP, port, err)
	}
	actualPort := rawLn.Addr().(*net.TCPAddr).Port
	if err := p.StartServerOnListener(rawLn); err != nil {
		_ = rawLn.Close()
		return 0, err
	}
	return actualPort, nil
}

// StartServerOnListener wraps an existing net.Listener with LocalSend's TLS server config.
func (p *ProtocolEngine) StartServerOnListener(rawLn net.Listener) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.serving {
		return nil
	}

	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{p.identity.TLSCert},
		ClientAuth:   tls.RequestClientCert,
		MinVersion:   tls.VersionTLS12,
	}
	tlsLn := tls.NewListener(rawLn, tlsCfg)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/localsend/v2/register", p.handleRegister)
	mux.HandleFunc("/api/localsend/v2/info", p.handleInfo)
	mux.HandleFunc("/api/localsend/v2/prepare-upload", p.handlePrepareUpload)
	mux.HandleFunc("/api/localsend/v2/upload", p.handleUpload)
	mux.HandleFunc("/api/localsend/v2/cancel", p.handleCancel)

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	p.listener = tlsLn
	p.server = srv
	p.serving = true
	p.incoming = map[string]*incomingSession{}
	p.pending = nil

	go func() {
		_ = srv.Serve(tlsLn)
	}()
	return nil
}

// StopServer cancels active incoming/outgoing transfers and shuts down the HTTPS listener immediately.
func (p *ProtocolEngine) StopServer() {
	p.mu.Lock()
	srv := p.server
	ln := p.listener
	p.server = nil
	p.listener = nil
	p.serving = false

	for _, sess := range p.incoming {
		sess.cancelled = true
		if sess.cancelFn != nil {
			sess.cancelFn()
		}
		select {
		case sess.decisionCh <- false:
		default:
		}
	}
	p.incoming = map[string]*incomingSession{}
	p.pending = nil
	if p.outCancel != nil {
		p.outCancel()
		p.outCancel = nil
	}
	p.activeTr = nil
	p.mu.Unlock()

	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		_ = srv.Shutdown(ctx)
		cancel()
	}
	if ln != nil {
		_ = ln.Close()
	}
	if p.hooks.OnTransferActive != nil {
		p.hooks.OnTransferActive(false)
	}
}

// SnapshotStatus returns current pending incoming prompt and active transfer progress.
func (p *ProtocolEngine) SnapshotStatus() (*PendingIncoming, *ActiveTransfer) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var pend *PendingIncoming
	if p.pending != nil {
		cp := *p.pending
		cp.Files = append([]LSFileMeta(nil), p.pending.Files...)
		pend = &cp
	}
	var tr *ActiveTransfer
	if p.activeTr != nil {
		cp := *p.activeTr
		tr = &cp
	}
	return pend, tr
}

// RespondIncoming approves or declines a waiting incoming transfer prompt.
func (p *ProtocolEngine) RespondIncoming(transferID string, accept bool) error {
	p.mu.Lock()
	sess, ok := p.incoming[transferID]
	if !ok {
		p.mu.Unlock()
		return fmt.Errorf("no pending incoming transfer with id %s", transferID)
	}
	p.pending = nil
	if accept {
		sess.approved = true
	} else {
		sess.cancelled = true
	}
	ch := sess.decisionCh
	fp, alias, model := sess.senderFP, sess.senderAlias, sess.senderModel
	p.mu.Unlock()

	if accept && fp != "" {
		// Record accepted device in Trusted list (only auto-accepts if user explicitly enables setting).
		_ = p.settings.TrustDevice(fp, alias, model)
	}
	select {
	case ch <- accept:
	default:
	}
	p.notifyState()
	return nil
}

// CancelActiveTransfer cancels the current incoming or outgoing transfer.
func (p *ProtocolEngine) CancelActiveTransfer() {
	p.mu.Lock()
	outCancel := p.outCancel
	for _, sess := range p.incoming {
		sess.cancelled = true
		if sess.cancelFn != nil {
			sess.cancelFn()
		}
		select {
		case sess.decisionCh <- false:
		default:
		}
	}
	p.incoming = map[string]*incomingSession{}
	p.pending = nil
	if p.activeTr != nil {
		p.activeTr.State = "cancelled"
	}
	p.mu.Unlock()

	if outCancel != nil {
		outCancel()
	}
	if p.hooks.OnTransferActive != nil {
		p.hooks.OnTransferActive(false)
	}
	p.notifyState()
}

// --- Inbound HTTP Handlers ---

func (p *ProtocolEngine) handleInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, p.localInfo())
}

func (p *ProtocolEngine) handleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var msg AnnouncePayload
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&msg); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	// Prefer verified TLS peer cert fingerprint if presented.
	if fp := peerCertFingerprint(r); fp != "" {
		msg.Fingerprint = fp
	}
	remoteIP := remoteHost(r.RemoteAddr)
	if p.discovery != nil {
		p.discovery.RecordPeer(remoteIP, msg)
	}
	writeJSON(w, http.StatusOK, p.localInfo())
}

func (p *ProtocolEngine) handlePrepareUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req LSPrepareUploadReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 256*1024)).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if len(req.Files) == 0 {
		http.Error(w, "no files requested", http.StatusBadRequest)
		return
	}

	var totalBytes int64
	fileList := make([]LSFileMeta, 0, len(req.Files))
	for id, fm := range req.Files {
		if fm.ID == "" {
			fm.ID = id
		}
		if fm.Size < 0 {
			http.Error(w, "invalid file size", http.StatusBadRequest)
			return
		}
		totalBytes += fm.Size
		fileList = append(fileList, fm)
	}

	if err := p.storage.CheckSpace(totalBytes); err != nil {
		http.Error(w, err.Error(), http.StatusInsufficientStorage)
		return
	}

	remoteIP := remoteHost(r.RemoteAddr)
	// Prefer verified TLS client certificate fingerprint for trust matching!
	verifiedFP := peerCertFingerprint(r)
	senderFP := verifiedFP
	if senderFP == "" {
		senderFP = strings.ToUpper(strings.TrimSpace(req.Info.Fingerprint))
	}
	senderAlias := strings.TrimSpace(req.Info.Alias)
	if senderAlias == "" {
		senderAlias = remoteIP
	}

	// Register sender in peer table as a bonus.
	if p.discovery != nil {
		infoCopy := req.Info
		if senderFP != "" {
			infoCopy.Fingerprint = senderFP
		}
		p.discovery.RecordPeer(remoteIP, infoCopy)
	}

	cfg := p.settings.Snapshot()
	// Trust auto-accept ONLY when a real verified TLS cert matches Trusted (or fingerprint matches).
	trusted := senderFP != "" && p.settings.IsTrusted(senderFP)
	autoAccept := cfg.AutoAcceptTrusted && trusted

	sessionID := randomID(12)
	ctx, cancelFn := context.WithCancel(r.Context())
	sess := &incomingSession{
		id:          sessionID,
		senderAlias: senderAlias,
		senderModel: strings.TrimSpace(req.Info.DeviceModel),
		senderIP:    remoteIP,
		senderFP:    senderFP,
		files:       req.Files,
		tokens:      make(map[string]string, len(req.Files)),
		completed:   map[string]bool{},
		totalBytes:  totalBytes,
		fileBytes:   map[string]int64{},
		decisionCh:  make(chan bool, 1),
		approved:    autoAccept,
		cancelFn:    cancelFn,
		createdAt:   time.Now(),
	}

	p.mu.Lock()
	if p.pending != nil || (p.activeTr != nil && p.activeTr.State == "transferring") {
		p.mu.Unlock()
		cancelFn()
		http.Error(w, "another transfer is in progress", http.StatusConflict)
		return
	}
	p.incoming[sessionID] = sess
	p.savedBatch = nil
	if !autoAccept {
		p.pending = &PendingIncoming{
			TransferID:  sessionID,
			SenderAlias: senderAlias,
			SenderModel: sess.senderModel,
			SenderIP:    remoteIP,
			SenderFP:    senderFP,
			Trusted:     trusted,
			TotalFiles:  len(fileList),
			TotalBytes:  totalBytes,
			Files:       fileList,
			CreatedAt:   time.Now().UnixMilli(),
		}
	}
	p.mu.Unlock()

	if p.hooks.OnTransferActive != nil {
		p.hooks.OnTransferActive(true)
	}
	p.notifyState()

	if !autoAccept {
		timer := time.NewTimer(p.approvalTTL)
		defer timer.Stop()
		var accepted bool
		select {
		case accepted = <-sess.decisionCh:
		case <-ctx.Done():
			accepted = false
		case <-timer.C:
			accepted = false
		}
		if !accepted {
			p.cleanupIncomingSession(sessionID)
			http.Error(w, "transfer declined", http.StatusForbidden)
			return
		}
	}

	// Build file tokens; handle preview-only zero-byte text snippets directly.
	tokens := make(map[string]string, len(req.Files))
	var inlineSaved []SpoolItem
	for id, fm := range req.Files {
		if fm.Size == 0 && fm.Preview != "" {
			name := fm.FileName
			if name == "" {
				name = "message.txt"
			}
			it, err := p.storage.SaveInboxStream(strings.NewReader(fm.Preview), name, "text/plain", "", senderAlias, senderFP, int64(len(fm.Preview)), nil)
			if err == nil {
				inlineSaved = append(inlineSaved, it)
				sess.completed[id] = true
				continue
			}
		}
		tokens[id] = randomID(12)
	}

	p.mu.Lock()
	sess.tokens = tokens
	if len(tokens) == 0 {
		delete(p.incoming, sessionID)
		p.pending = nil
		doneTr := ActiveTransfer{
			TransferID: sessionID,
			Direction:  "in",
			PeerAlias:  senderAlias,
			FilesDone:  len(inlineSaved),
			FilesTotal: len(req.Files),
			BytesDone:  totalBytes,
			BytesTotal: totalBytes,
			Percent:    100,
			State:      "done",
		}
		p.activeTr = &doneTr
		p.mu.Unlock()
		if p.hooks.OnTransferActive != nil {
			p.hooks.OnTransferActive(false)
		}
		if p.hooks.OnTransferDone != nil {
			p.hooks.OnTransferDone(doneTr, inlineSaved)
		}
		p.notifyState()
		w.WriteHeader(http.StatusNoContent)
		return
	}

	p.activeTr = &ActiveTransfer{
		TransferID: sessionID,
		Direction:  "in",
		PeerAlias:  senderAlias,
		FilesDone:  len(inlineSaved),
		FilesTotal: len(req.Files),
		BytesDone:  0,
		BytesTotal: totalBytes,
		Percent:    0,
		State:      "transferring",
	}
	p.savedBatch = inlineSaved
	p.mu.Unlock()
	p.notifyState()

	writeJSON(w, http.StatusOK, LSPrepareUploadResp{
		SessionID: sessionID,
		Files:     tokens,
	})
}

func (p *ProtocolEngine) handleUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	sessionID := q.Get("sessionId")
	fileID := q.Get("fileId")
	token := q.Get("token")
	if sessionID == "" || fileID == "" || token == "" {
		http.Error(w, "missing query parameters", http.StatusBadRequest)
		return
	}

	p.mu.Lock()
	sess, ok := p.incoming[sessionID]
	if !ok || !sess.approved || sess.cancelled {
		p.mu.Unlock()
		http.Error(w, "invalid session", http.StatusForbidden)
		return
	}
	expectedToken, ok := sess.tokens[fileID]
	if !ok || expectedToken != token {
		p.mu.Unlock()
		http.Error(w, "invalid token", http.StatusForbidden)
		return
	}
	fm := sess.files[fileID]
	senderAlias, senderFP := sess.senderAlias, sess.senderFP
	if p.activeTr != nil && p.activeTr.TransferID == sessionID {
		p.activeTr.CurrentFile = fm.FileName
	}
	p.mu.Unlock()
	p.notifyState()

	lastEmit := time.Now()
	maxAllowed := fm.Size
	if maxAllowed <= 0 {
		maxAllowed = p.settings.Snapshot().MaxSpoolBytes
	}

	saved, err := p.storage.SaveInboxStream(r.Body, fm.FileName, fm.FileType, fm.SHA256, senderAlias, senderFP, maxAllowed, func(written int64) {
		if time.Since(lastEmit) < 150*time.Millisecond && written < fm.Size {
			return
		}
		lastEmit = time.Now()
		p.updateIncomingProgress(sessionID, fileID, written)
	})
	if err != nil {
		var cmErr *ChecksumMismatchError
		if errors.As(err, &cmErr) {
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	var finishedTr *ActiveTransfer
	var finishedItems []SpoolItem

	p.mu.Lock()
	if curSess, exists := p.incoming[sessionID]; exists {
		curSess.fileBytes[fileID] = saved.Size
		curSess.completed[fileID] = true
		p.savedBatch = append(p.savedBatch, saved)

		var totalDone int64
		for _, b := range curSess.fileBytes {
			totalDone += b
		}
		curSess.bytesDone = totalDone

		if p.activeTr != nil && p.activeTr.TransferID == sessionID {
			p.activeTr.FilesDone = len(curSess.completed)
			p.activeTr.BytesDone = totalDone
			p.activeTr.Percent = calcPercent(totalDone, curSess.totalBytes)
		}

		if len(curSess.completed) >= len(curSess.files) {
			delete(p.incoming, sessionID)
			if p.activeTr != nil && p.activeTr.TransferID == sessionID {
				p.activeTr.Percent = 100
				p.activeTr.State = "done"
				cp := *p.activeTr
				finishedTr = &cp
			}
			finishedItems = append([]SpoolItem(nil), p.savedBatch...)
			p.savedBatch = nil
		}
	}
	p.mu.Unlock()

	if finishedTr != nil {
		if p.hooks.OnTransferActive != nil {
			p.hooks.OnTransferActive(false)
		}
		if p.hooks.OnTransferDone != nil {
			p.hooks.OnTransferDone(*finishedTr, finishedItems)
		}
	}
	p.notifyState()
	w.WriteHeader(http.StatusOK)
}

func (p *ProtocolEngine) handleCancel(w http.ResponseWriter, r *http.Request) {
	sessionID := r.URL.Query().Get("sessionId")
	if sessionID != "" {
		p.cleanupIncomingSession(sessionID)
	}
	w.WriteHeader(http.StatusOK)
}

func (p *ProtocolEngine) updateIncomingProgress(sessionID, fileID string, written int64) {
	p.mu.Lock()
	sess, ok := p.incoming[sessionID]
	if ok && p.activeTr != nil && p.activeTr.TransferID == sessionID {
		sess.fileBytes[fileID] = written
		var totalDone int64
		for _, b := range sess.fileBytes {
			totalDone += b
		}
		p.activeTr.BytesDone = totalDone
		p.activeTr.Percent = calcPercent(totalDone, sess.totalBytes)
	}
	p.mu.Unlock()
	p.notifyState()
}

func (p *ProtocolEngine) cleanupIncomingSession(sessionID string) {
	p.mu.Lock()
	if sess, ok := p.incoming[sessionID]; ok {
		sess.cancelled = true
		if sess.cancelFn != nil {
			sess.cancelFn()
		}
		delete(p.incoming, sessionID)
	}
	if p.pending != nil && p.pending.TransferID == sessionID {
		p.pending = nil
	}
	if p.activeTr != nil && p.activeTr.TransferID == sessionID && p.activeTr.State != "done" {
		p.activeTr.State = "cancelled"
	}
	p.mu.Unlock()

	if p.hooks.OnTransferActive != nil {
		p.hooks.OnTransferActive(false)
	}
	p.notifyState()
}

// --- Outbound Client (Send from BMW MGU -> Phone/Laptop) ---

// SendSpec describes one local file to upload to a LocalSend peer.
type SendSpec struct {
	Path     string
	FileName string
	MimeType string
}

// SendFiles executes a complete LocalSend v2.1/v2.2 outbound transfer to peer.
func (p *ProtocolEngine) SendFiles(parentCtx context.Context, peer PeerInfo, specs []SendSpec) (ActiveTransfer, error) {
	if len(specs) == 0 {
		return ActiveTransfer{}, fmt.Errorf("no files selected")
	}

	filesMeta := make(map[string]LSFileMeta, len(specs))
	filePaths := make(map[string]string, len(specs))
	var totalBytes int64

	for i, sp := range specs {
		info, err := os.Stat(sp.Path)
		if err != nil {
			return ActiveTransfer{}, fmt.Errorf("read %s: %w", sp.FileName, err)
		}
		digest, err := fileSHA256(sp.Path)
		if err != nil {
			return ActiveTransfer{}, fmt.Errorf("hash %s: %w", sp.FileName, err)
		}
		fid := fmt.Sprintf("f%d_%s", i+1, randomID(4))
		name := sp.FileName
		if name == "" {
			name = filepath.Base(sp.Path)
		}
		mime := sp.MimeType
		if mime == "" {
			mime = guessMimeType(name)
		}
		filesMeta[fid] = LSFileMeta{
			ID:       fid,
			FileName: name,
			Size:     info.Size(),
			FileType: mime,
			SHA256:   digest,
		}
		filePaths[fid] = sp.Path
		totalBytes += info.Size()
	}

	ctx, cancel := context.WithCancel(parentCtx)
	transferID := randomID(8)

	p.mu.Lock()
	if p.activeTr != nil && p.activeTr.State == "transferring" {
		p.mu.Unlock()
		cancel()
		return ActiveTransfer{}, fmt.Errorf("another transfer is already running")
	}
	p.outCancel = cancel
	p.activeTr = &ActiveTransfer{
		TransferID:  transferID,
		Direction:   "out",
		PeerAlias:   peer.Alias,
		CurrentFile: specs[0].FileName,
		FilesDone:   0,
		FilesTotal:  len(specs),
		BytesDone:   0,
		BytesTotal:  totalBytes,
		Percent:     0,
		State:       "waiting",
	}
	p.mu.Unlock()

	if p.hooks.OnTransferActive != nil {
		p.hooks.OnTransferActive(true)
	}
	p.notifyState()

	defer func() {
		cancel()
		p.mu.Lock()
		p.outCancel = nil
		p.mu.Unlock()
		if p.hooks.OnTransferActive != nil {
			p.hooks.OnTransferActive(false)
		}
	}()

	proto := peer.Protocol
	if proto != "http" && proto != "https" {
		proto = "https"
	}
	baseURL := fmt.Sprintf("%s://%s:%d", proto, peer.IP, peer.Port)

	prepReqBody, err := json.Marshal(LSPrepareUploadReq{
		Info:  p.localInfo(),
		Files: filesMeta,
	})
	if err != nil {
		return p.finishOutTransfer(transferID, "error", err.Error()), err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/localsend/v2/prepare-upload", bytes.NewReader(prepReqBody))
	if err != nil {
		return p.finishOutTransfer(transferID, "error", err.Error()), err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		log.Printf("send prepare-upload to %s (%s) failed: %v", peer.Alias, baseURL, err)
		state := "error"
		if errors.Is(ctx.Err(), context.Canceled) {
			state = "cancelled"
		}
		return p.finishOutTransfer(transferID, state, friendlyNetError(err)), err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNoContent {
		return p.finishOutTransfer(transferID, "done", ""), nil
	}
	if resp.StatusCode == http.StatusForbidden {
		return p.finishOutTransfer(transferID, "cancelled", "Declined on "+peer.Alias), fmt.Errorf("declined on %s", peer.Alias)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return p.finishOutTransfer(transferID, "error", peer.Alias+" requires a PIN"), fmt.Errorf("receiver requires PIN")
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		msg := fmt.Sprintf("Receiver refused transfer (%d)", resp.StatusCode)
		return p.finishOutTransfer(transferID, "error", msg), fmt.Errorf("%s: %s", msg, strings.TrimSpace(string(body)))
	}

	var prepResp LSPrepareUploadResp
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&prepResp); err != nil {
		return p.finishOutTransfer(transferID, "error", "Invalid response from device"), err
	}

	p.mu.Lock()
	if p.activeTr != nil && p.activeTr.TransferID == transferID {
		p.activeTr.State = "transferring"
	}
	p.mu.Unlock()
	p.notifyState()

	var cumulativeBytes int64
	filesDone := 0
	for fid, token := range prepResp.Files {
		fm := filesMeta[fid]
		diskPath := filePaths[fid]

		p.mu.Lock()
		if p.activeTr != nil && p.activeTr.TransferID == transferID {
			p.activeTr.CurrentFile = fm.FileName
		}
		p.mu.Unlock()
		p.notifyState()

		if err := p.uploadSingleFile(ctx, baseURL, prepResp.SessionID, fid, token, diskPath, fm.Size, func(n int64) {
			p.mu.Lock()
			if p.activeTr != nil && p.activeTr.TransferID == transferID {
				p.activeTr.BytesDone = cumulativeBytes + n
				p.activeTr.Percent = calcPercent(cumulativeBytes+n, totalBytes)
			}
			p.mu.Unlock()
			p.notifyState()
		}); err != nil {
			log.Printf("send upload %q to %s (%s) failed: %v", fm.FileName, peer.Alias, baseURL, err)
			// Best-effort remote cancel on abort/failure.
			go p.sendCancel(baseURL, prepResp.SessionID)
			state := "error"
			if errors.Is(ctx.Err(), context.Canceled) {
				state = "cancelled"
			}
			return p.finishOutTransfer(transferID, state, friendlyNetError(err)), err
		}
		cumulativeBytes += fm.Size
		filesDone++
		p.mu.Lock()
		if p.activeTr != nil && p.activeTr.TransferID == transferID {
			p.activeTr.FilesDone = filesDone
			p.activeTr.BytesDone = cumulativeBytes
			p.activeTr.Percent = calcPercent(cumulativeBytes, totalBytes)
		}
		p.mu.Unlock()
		p.notifyState()
	}

	return p.finishOutTransfer(transferID, "done", ""), nil
}

func (p *ProtocolEngine) uploadSingleFile(ctx context.Context, baseURL, sessionID, fileID, token, diskPath string, size int64, onBytes func(int64)) error {
	f, err := os.Open(diskPath)
	if err != nil {
		return err
	}
	defer f.Close()

	u := fmt.Sprintf("%s/api/localsend/v2/upload?sessionId=%s&fileId=%s&token=%s",
		baseURL, url.QueryEscape(sessionID), url.QueryEscape(fileID), url.QueryEscape(token))

	pr := &progressReader{r: f, onBytes: onBytes, minInterval: 150 * time.Millisecond}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, pr)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/octet-stream")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("upload HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func (p *ProtocolEngine) sendCancel(baseURL, sessionID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	u := fmt.Sprintf("%s/api/localsend/v2/cancel?sessionId=%s", baseURL, url.QueryEscape(sessionID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, nil)
	if err != nil {
		return
	}
	if resp, err := p.httpClient.Do(req); err == nil {
		_ = resp.Body.Close()
	}
}

func (p *ProtocolEngine) finishOutTransfer(transferID, state, errMsg string) ActiveTransfer {
	p.mu.Lock()
	var res ActiveTransfer
	if p.activeTr != nil && p.activeTr.TransferID == transferID {
		p.activeTr.State = state
		p.activeTr.Error = errMsg
		if state == "done" {
			p.activeTr.Percent = 100
			p.activeTr.BytesDone = p.activeTr.BytesTotal
			p.activeTr.FilesDone = p.activeTr.FilesTotal
		}
		res = *p.activeTr
	}
	p.mu.Unlock()
	if p.hooks.OnTransferDone != nil {
		p.hooks.OnTransferDone(res, nil)
	}
	p.notifyState()
	return res
}

func (p *ProtocolEngine) localInfo() AnnouncePayload {
	if p.discovery != nil {
		return p.discovery.LocalInfo(false)
	}
	cfg := p.settings.Snapshot()
	return AnnouncePayload{
		Alias:       cfg.Alias,
		Version:     "2.1",
		DeviceModel: "BMW iDrive",
		DeviceType:  "headless",
		Fingerprint: p.identity.Fingerprint,
		Port:        LocalSendDefaultPort,
		Protocol:    "https",
		Download:    false,
	}
}

func (p *ProtocolEngine) notifyState() {
	if p.hooks.OnStateChange != nil {
		p.hooks.OnStateChange()
	}
}

type progressReader struct {
	r           io.Reader
	readTotal   int64
	lastEmit    time.Time
	minInterval time.Duration
	onBytes     func(int64)
}

func (pr *progressReader) Read(p []byte) (int, error) {
	n, err := pr.r.Read(p)
	if n > 0 {
		pr.readTotal += int64(n)
		if pr.onBytes != nil && (time.Since(pr.lastEmit) >= pr.minInterval || err == io.EOF) {
			pr.lastEmit = time.Now()
			pr.onBytes(pr.readTotal)
		}
	}
	return n, err
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func peerCertFingerprint(r *http.Request) string {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return ""
	}
	return CertFingerprint(r.TLS.PeerCertificates[0].Raw)
}

func remoteHost(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}

func calcPercent(done, total int64) int {
	if total <= 0 {
		return 100
	}
	pct := int((done * 100) / total)
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

func friendlyNetError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "connection refused"):
		return "Open LocalSend on your device and try again"
	case strings.Contains(msg, "context canceled"):
		return "Transfer cancelled"
	case strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline exceeded"):
		return "Device did not respond in time"
	default:
		return "Could not reach device"
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "encode error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}
