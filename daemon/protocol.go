package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	lgconfig "github.com/bethropolis/localgo/pkg/config"
	lgevents "github.com/bethropolis/localgo/pkg/events"
	lghistory "github.com/bethropolis/localgo/pkg/history"
	lglogging "github.com/bethropolis/localgo/pkg/logging"
	lgmodel "github.com/bethropolis/localgo/pkg/model"
	lgsend "github.com/bethropolis/localgo/pkg/send"
	lgserver "github.com/bethropolis/localgo/pkg/server"
	lghandlers "github.com/bethropolis/localgo/pkg/server/handlers"
)

// LSFileMeta describes one file in a pending inbound transfer.
type LSFileMeta struct {
	ID       string `json:"id"`
	FileName string `json:"fileName"`
	Size     int64  `json:"size"`
	FileType string `json:"fileType"`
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
	TransferID    string `json:"transferId"`
	Direction     string `json:"direction"` // "in" or "out"
	PeerAlias     string `json:"peerAlias"`
	CurrentFile   string `json:"currentFile"`
	FilesDone     int    `json:"filesDone"`
	FilesTotal    int    `json:"filesTotal"`
	BytesDone     int64  `json:"bytesDone"`
	BytesTotal    int64  `json:"bytesTotal"`
	Percent       int    `json:"percent"`
	State         string `json:"state"` // "waiting", "transferring", "done", "cancelled", "error"
	Error         string `json:"error,omitempty"`
	ownerClientID string // internal IPC client routing for outbound completion events
}

// SendSpec identifies one local file to upload to a peer.
type SendSpec struct {
	Path     string
	FileName string
	MimeType string
}

// ProtocolHooks receives notifications from the LocalSend server/client engine.
type ProtocolHooks struct {
	OnStateChange    func()
	OnTransferActive func(active bool)
	OnTransferDone   func(tr ActiveTransfer, savedItems []SpoolItem)
}

type inboundBatch struct {
	transferID  string
	senderAlias string
	senderFP    string
	filesTotal  int
	filesDone   int
	bytesTotal  int64
	fileBytes   map[string]int64
	saved       []SpoolItem
}

// ProtocolEngine delegates LocalSend v1/v2/v2.2/v3 server and outbound transfers
// to localgo while enforcing BMW MGU's on-demand lifecycle, verified-cert trust,
// and capped inbox spooling.
type ProtocolEngine struct {
	mu          sync.Mutex
	identity    *Identity
	settings    *SettingsStore
	storage     *Storage
	discovery   *Discovery
	hooks       ProtocolHooks
	dialContext func(ctx context.Context, network, addr string) (net.Conn, error)

	server       *lgserver.Server
	serverCfg    *lgconfig.Config
	serverCancel context.CancelFunc
	serverDone   chan struct{}
	eventUnsub   func()
	serving      bool

	pending        *PendingIncoming
	pendingVerFP   string // verified TLS client cert FP for current pending transfer
	inbound        *inboundBatch
	activeTr       *ActiveTransfer
	outCancel      context.CancelFunc
	lastProgressAt time.Time
}

// NewProtocolEngine creates the localgo-backed protocol engine.
func NewProtocolEngine(identity *Identity, settings *SettingsStore, storage *Storage, hooks ProtocolHooks) *ProtocolEngine {
	return &ProtocolEngine{
		identity: identity,
		settings: settings,
		storage:  storage,
		hooks:    hooks,
	}
}

// AttachDiscovery connects the discovery peer table to the protocol engine.
func (p *ProtocolEngine) AttachDiscovery(d *Discovery) {
	p.mu.Lock()
	p.discovery = d
	p.mu.Unlock()
}

// SetDialContext overrides the outbound dialer used by localgo's SendToDevice (for sandboxed tests).
func (p *ProtocolEngine) SetDialContext(fn func(ctx context.Context, network, addr string) (net.Conn, error)) {
	p.mu.Lock()
	p.dialContext = fn
	p.mu.Unlock()
}

// UpdateAlias updates the running localgo server's announced alias if active.
func (p *ProtocolEngine) UpdateAlias(alias string) {
	p.mu.Lock()
	if p.serverCfg != nil {
		p.serverCfg.Alias = alias
	}
	p.mu.Unlock()
}

func (p *ProtocolEngine) buildLocalgoConfig(bindIP string, port int) *lgconfig.Config {
	cfg := p.settings.Snapshot()
	modelName := "BMW iDrive"
	maxTotal := p.storage.RemainingQuotaBytes()
	if maxTotal <= 0 {
		maxTotal = cfg.MaxSpoolBytes
	}
	return &lgconfig.Config{
		Alias:               cfg.Alias,
		Port:                port,
		BindAddress:         bindIP,
		MulticastGroup:      LocalSendMulticastIP,
		DeviceModel:         &modelName,
		DeviceType:          lgmodel.DeviceTypeHeadless,
		HttpsEnabled:        true,
		SecurityContext:     p.identity.SecurityContext(),
		DownloadDir:         p.storage.IncomingTmpDir(),
		AutoAccept:          false, // Routed through PendingRegistry for verified-cert check + iDrive prompt
		NoClipboard:         true,  // Headless car unit: save text transfers as files
		Quiet:               true,
		HistoryFile:         lghistory.DisabledSentinel,
		FileConflictResolve: "rename",
		MaxTotalSize:        maxTotal,
		Concurrency:         2,
	}
}

// StartServer starts localgo's HTTPS/mTLS server bound to bindIP:port.
func (p *ProtocolEngine) StartServer(bindIP net.IP, port int) (int, error) {
	return p.startServer(bindIP.String(), port, nil)
}

// StartServerOnListener starts localgo's HTTPS/mTLS server on an existing net.Listener (used by tests).
func (p *ProtocolEngine) StartServerOnListener(ln net.Listener) error {
	port := 0
	if ta, ok := ln.Addr().(*net.TCPAddr); ok {
		port = ta.Port
	}
	_, err := p.startServer("127.0.0.1", port, ln)
	return err
}

func (p *ProtocolEngine) startServer(bindHost string, port int, customLn net.Listener) (int, error) {
	p.mu.Lock()
	if p.serving {
		actual := p.serverCfg.Port
		p.mu.Unlock()
		return actual, nil
	}
	p.storage.CleanIncomingTmp()
	lcfg := p.buildLocalgoConfig(bindHost, port)
	broker := lgevents.NewBroker()
	subCh, unsub := broker.Subscribe()

	srv := lgserver.NewServer(lcfg, lglogging.NewQuiet())
	srv.SetEventBroker(broker)
	srv.SetTransferHookEnabled(true)
	if customLn != nil {
		srv.SetListener(customLn)
	}

	srvCtx, srvCancel := context.WithCancel(context.Background())
	readyCh := make(chan struct{}, 1)
	errCh := make(chan error, 1)
	doneCh := make(chan struct{})

	p.server = srv
	p.serverCfg = lcfg
	p.serverCancel = srvCancel
	p.serverDone = doneCh
	p.eventUnsub = unsub
	p.serving = true
	p.mu.Unlock()

	go p.consumeEvents(subCh)
	go func() {
		defer close(doneCh)
		if err := srv.Start(srvCtx, readyCh); err != nil {
			select {
			case errCh <- err:
			default:
			}
		}
	}()

	select {
	case <-readyCh:
		return lcfg.Port, nil
	case err := <-errCh:
		p.StopServer()
		return 0, err
	case <-time.After(5 * time.Second):
		p.StopServer()
		return 0, fmt.Errorf("timed out starting localgo server")
	}
}

// StopServer cleanly shuts down localgo's HTTPS server and rejects any waiting transfers.
func (p *ProtocolEngine) StopServer() {
	p.mu.Lock()
	srv := p.server
	cancel := p.serverCancel
	done := p.serverDone
	unsub := p.eventUnsub
	outCancel := p.outCancel
	p.server = nil
	p.serverCfg = nil
	p.serverCancel = nil
	p.serverDone = nil
	p.eventUnsub = nil
	p.serving = false
	p.pending = nil
	p.pendingVerFP = ""
	p.inbound = nil
	p.activeTr = nil
	p.outCancel = nil
	p.mu.Unlock()

	if outCancel != nil {
		outCancel()
	}
	if srv != nil {
		if reg := srv.PendingRegistry(); reg != nil {
			for _, pt := range reg.List() {
				reg.Decide(pt.ID, false)
			}
		}
		srv.RequestShutdown()
	}
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	}
	if unsub != nil {
		unsub()
	}
	p.storage.CleanIncomingTmp()
}

// SnapshotStatus returns copies of the pending incoming prompt and active transfer progress.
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

// RespondIncoming accepts or declines a waiting incoming transfer prompt.
func (p *ProtocolEngine) RespondIncoming(transferID string, accept bool) error {
	p.mu.Lock()
	srv := p.server
	pend := p.pending
	verFP := p.pendingVerFP
	if srv == nil || pend == nil {
		p.mu.Unlock()
		return fmt.Errorf("no pending transfer")
	}
	if transferID != "" && transferID != pend.TransferID {
		p.mu.Unlock()
		return fmt.Errorf("transfer prompt expired")
	}
	id := pend.TransferID
	if accept {
		p.inbound = &inboundBatch{
			transferID:  id,
			senderAlias: pend.SenderAlias,
			senderFP:    firstNonEmpty(verFP, pend.SenderFP),
			filesTotal:  pend.TotalFiles,
			bytesTotal:  pend.TotalBytes,
			fileBytes:   map[string]int64{},
		}
		p.activeTr = &ActiveTransfer{
			TransferID: id,
			Direction:  "in",
			PeerAlias:  pend.SenderAlias,
			FilesTotal: pend.TotalFiles,
			BytesTotal: pend.TotalBytes,
			State:      "transferring",
		}
	}
	p.pending = nil
	p.pendingVerFP = ""
	p.mu.Unlock()

	if accept && verFP != "" {
		// Record verified TLS client certificate fingerprint so Auto-Accept Trusted can trust this peer later.
		_ = p.settings.TrustDevice(verFP, pend.SenderAlias, pend.SenderModel)
	}
	if accept {
		p.notifyTransferActive(true)
	}
	if reg := srv.PendingRegistry(); reg != nil {
		if !reg.Decide(id, accept) {
			p.clearInboundIfMatching(id)
			return fmt.Errorf("transfer prompt expired")
		}
	}
	p.notifyState()
	return nil
}

// CancelActiveTransfer aborts the active outbound upload or rejects a pending inbound prompt.
func (p *ProtocolEngine) CancelActiveTransfer() {
	p.mu.Lock()
	outCancel := p.outCancel
	srv := p.server
	pend := p.pending
	p.pending = nil
	p.pendingVerFP = ""
	if p.activeTr != nil {
		p.activeTr.State = "cancelled"
	}
	p.mu.Unlock()

	if outCancel != nil {
		outCancel()
	}
	if srv != nil && pend != nil {
		if reg := srv.PendingRegistry(); reg != nil {
			reg.Decide(pend.TransferID, false)
		}
	}
	p.notifyState()
}

func (p *ProtocolEngine) consumeEvents(ch <-chan lgevents.Event) {
	for ev := range ch {
		switch ev.Type {
		case lgevents.TypeDeviceDiscovered:
			if dev, ok := ev.Data.(*lgmodel.Device); ok {
				p.mu.Lock()
				disc := p.discovery
				p.mu.Unlock()
				if disc != nil {
					disc.RecordDevice(dev)
				}
			}

		case lgevents.TypeTransferPending:
			if pt, ok := ev.Data.(lghandlers.PendingTransfer); ok {
				p.handlePendingEvent(pt)
			}

		case lgevents.TypeTransferProgress:
			if m, ok := ev.Data.(map[string]interface{}); ok {
				p.handleProgressEvent(m)
			}

		case lgevents.TypeTransferComplete:
			if m, ok := ev.Data.(map[string]interface{}); ok {
				p.handleCompleteEvent(m)
			}

		case lgevents.TypeTransferRejected:
			if m, ok := ev.Data.(map[string]string); ok {
				p.handleRejectedEvent(m["pendingId"])
			}
		}
	}
}

func (p *ProtocolEngine) handlePendingEvent(pt lghandlers.PendingTransfer) {
	var totalBytes int64
	files := make([]LSFileMeta, 0, len(pt.Files))
	for _, f := range pt.Files {
		totalBytes += f.Size
		files = append(files, LSFileMeta{
			ID:       f.ID,
			FileName: f.Name,
			Size:     f.Size,
			FileType: f.Type,
		})
	}

	p.mu.Lock()
	srv := p.server
	p.mu.Unlock()
	if srv == nil {
		return
	}
	reg := srv.PendingRegistry()
	if reg == nil {
		return
	}

	// Enforce our capped spool budget before prompting the driver.
	if err := p.storage.CheckSpace(totalBytes); err != nil {
		reg.Decide(pt.ID, false)
		return
	}

	verifiedFP := strings.ToUpper(strings.TrimSpace(pt.VerifiedClientCert))
	reportedFP := strings.ToUpper(strings.TrimSpace(pt.SenderFingerprint))
	effectiveFP := firstNonEmpty(verifiedFP, reportedFP)

	cfg := p.settings.Snapshot()
	// Security: Auto-Accept Trusted ONLY triggers when a verified TLS client certificate
	// matches a previously trusted device fingerprint (never on self-reported JSON alone).
	trustedVerified := verifiedFP != "" && p.settings.IsTrusted(verifiedFP)
	if cfg.AutoAcceptTrusted && trustedVerified {
		p.mu.Lock()
		p.inbound = &inboundBatch{
			transferID:  pt.ID,
			senderAlias: pt.SenderAlias,
			senderFP:    verifiedFP,
			filesTotal:  len(files),
			bytesTotal:  totalBytes,
			fileBytes:   map[string]int64{},
		}
		p.activeTr = &ActiveTransfer{
			TransferID: pt.ID,
			Direction:  "in",
			PeerAlias:  pt.SenderAlias,
			FilesTotal: len(files),
			BytesTotal: totalBytes,
			State:      "transferring",
		}
		p.mu.Unlock()
		p.notifyTransferActive(true)
		reg.Decide(pt.ID, true)
		p.notifyState()
		return
	}

	pend := &PendingIncoming{
		TransferID:  pt.ID,
		SenderAlias: pt.SenderAlias,
		SenderModel: pt.SenderModel,
		SenderIP:    pt.SenderIP,
		SenderFP:    effectiveFP,
		Trusted:     trustedVerified,
		TotalFiles:  len(files),
		TotalBytes:  totalBytes,
		Files:       files,
		CreatedAt:   pt.CreatedAt,
	}

	p.mu.Lock()
	// Fail fast if another prompt is already shown.
	if p.pending != nil {
		p.mu.Unlock()
		reg.Decide(pt.ID, false)
		return
	}
	p.pending = pend
	p.pendingVerFP = verifiedFP
	p.mu.Unlock()
	p.notifyState()
}

func (p *ProtocolEngine) handleProgressEvent(m map[string]interface{}) {
	fileName, _ := m["file"].(string)
	written := toInt64(m["bytes"])
	total := toInt64(m["total"])

	p.mu.Lock()
	if p.activeTr == nil || p.activeTr.Direction != "in" {
		p.mu.Unlock()
		return
	}
	if p.inbound != nil {
		p.inbound.fileBytes[fileName] = written
		var sum int64
		for _, v := range p.inbound.fileBytes {
			sum += v
		}
		p.activeTr.BytesDone = sum
		if p.activeTr.BytesTotal <= 0 && total > 0 {
			p.activeTr.BytesTotal = total
		}
	}
	p.activeTr.CurrentFile = fileName
	if p.activeTr.BytesTotal > 0 {
		pct := int((p.activeTr.BytesDone * 100) / p.activeTr.BytesTotal)
		if pct > 100 {
			pct = 100
		}
		p.activeTr.Percent = pct
	}
	now := time.Now()
	shouldEmit := now.Sub(p.lastProgressAt) >= 200*time.Millisecond || (total > 0 && written >= total)
	if shouldEmit {
		p.lastProgressAt = now
	}
	p.mu.Unlock()

	if shouldEmit {
		p.notifyState()
	}
}

func (p *ProtocolEngine) handleCompleteEvent(m map[string]interface{}) {
	fileName, _ := m["file"].(string)
	senderAlias, _ := m["senderAlias"].(string)
	savedPath, _ := m["path"].(string)
	fileType, _ := m["fileType"].(string)

	p.mu.Lock()
	senderFP := ""
	if p.inbound != nil {
		senderFP = p.inbound.senderFP
		if senderAlias == "" {
			senderAlias = p.inbound.senderAlias
		}
	}
	p.mu.Unlock()

	var item SpoolItem
	var ingestErr error
	if savedPath != "" && savedPath != "<clipboard>" {
		item, ingestErr = p.storage.IngestInboxFile(savedPath, fileName, fileType, senderAlias, senderFP)
	}

	var doneTr *ActiveTransfer
	var savedBatch []SpoolItem

	p.mu.Lock()
	if p.inbound != nil {
		if ingestErr == nil && item.ID != "" {
			p.inbound.saved = append(p.inbound.saved, item)
		}
		p.inbound.filesDone++
		if p.activeTr != nil {
			p.activeTr.FilesDone = p.inbound.filesDone
			p.activeTr.CurrentFile = fileName
		}
		if p.inbound.filesDone >= p.inbound.filesTotal || p.inbound.filesTotal <= 1 {
			tr := ActiveTransfer{
				TransferID:  p.inbound.transferID,
				Direction:   "in",
				PeerAlias:   senderAlias,
				CurrentFile: fileName,
				FilesDone:   p.inbound.filesDone,
				FilesTotal:  p.inbound.filesTotal,
				BytesDone:   p.inbound.bytesTotal,
				BytesTotal:  p.inbound.bytesTotal,
				Percent:     100,
				State:       "done",
			}
			if ingestErr != nil {
				tr.State = "error"
				tr.Error = ingestErr.Error()
			}
			doneTr = &tr
			savedBatch = append([]SpoolItem(nil), p.inbound.saved...)
			p.inbound = nil
			p.activeTr = nil
		}
	}
	p.mu.Unlock()

	if doneTr != nil {
		p.notifyTransferActive(false)
		if p.hooks.OnTransferDone != nil {
			p.hooks.OnTransferDone(*doneTr, savedBatch)
		}
	} else {
		p.notifyState()
	}
}

func (p *ProtocolEngine) handleRejectedEvent(pendingID string) {
	p.mu.Lock()
	changed := false
	if p.pending != nil && (pendingID == "" || p.pending.TransferID == pendingID) {
		p.pending = nil
		p.pendingVerFP = ""
		changed = true
	}
	p.mu.Unlock()
	if changed {
		p.notifyState()
	}
}

func (p *ProtocolEngine) clearInboundIfMatching(id string) {
	p.mu.Lock()
	cleared := false
	if p.inbound != nil && p.inbound.transferID == id {
		p.inbound = nil
		p.activeTr = nil
		cleared = true
	}
	p.mu.Unlock()
	if cleared {
		p.notifyTransferActive(false)
	}
}

// SendFiles sends one or more local files to a discovered peer using localgo's SendToDevice
// (full LocalSend v2.2 mTLS client cert, fingerprint pinning, SHA-256 verification, retries, and /cancel).
// Optional ownerClientID scopes outbound transfer_done events to the initiating IPC client.
func (p *ProtocolEngine) SendFiles(ctx context.Context, peer PeerInfo, specs []SendSpec, ownerClientID ...string) (ActiveTransfer, error) {
	ownerID := ""
	if len(ownerClientID) > 0 {
		ownerID = ownerClientID[0]
	}
	return p.sendFilesInternal(ctx, peer, specs, ownerID, nil)
}

func (p *ProtocolEngine) sendFilesInternal(ctx context.Context, peer PeerInfo, specs []SendSpec, ownerID string, onArmed chan<- error) (ActiveTransfer, error) {
	signalArmed := func(err error) {
		if onArmed != nil {
			onArmed <- err
			onArmed = nil
		}
	}

	if len(specs) == 0 {
		err := fmt.Errorf("no files selected")
		signalArmed(err)
		return ActiveTransfer{}, err
	}

	var totalBytes int64
	paths := make([]string, 0, len(specs))
	opts := []lgsend.SendOption{
		lgsend.WithNonInteractive(true),
		lgsend.WithVerify(true),
	}
	for _, sp := range specs {
		info, err := os.Stat(sp.Path)
		if err != nil {
			wrapped := fmt.Errorf("cannot read %s: %w", sp.FileName, err)
			signalArmed(wrapped)
			return ActiveTransfer{}, wrapped
		}
		totalBytes += info.Size()
		paths = append(paths, sp.Path)
		if sp.FileName != "" && sp.FileName != filepath.Base(sp.Path) {
			opts = append(opts, lgsend.WithRemoteName(sp.Path, sp.FileName))
		}
	}

	sendCtx, cancel := context.WithCancel(ctx)
	trID := "out_" + randomID(6)

	p.mu.Lock()
	if p.activeTr != nil {
		p.mu.Unlock()
		cancel()
		err := fmt.Errorf("another transfer is already in progress")
		signalArmed(err)
		return ActiveTransfer{}, err
	}
	dialFn := p.dialContext
	tr := &ActiveTransfer{
		TransferID:    trID,
		Direction:     "out",
		PeerAlias:     peer.Alias,
		CurrentFile:   specs[0].FileName,
		FilesTotal:    len(specs),
		BytesTotal:    totalBytes,
		State:         "waiting",
		ownerClientID: ownerID,
	}
	p.activeTr = tr
	p.outCancel = cancel
	p.mu.Unlock()

	p.notifyTransferActive(true)
	p.notifyState()
	signalArmed(nil)

	var cleanupOnce sync.Once
	clearActive := func() {
		cleanupOnce.Do(func() {
			cancel()
			p.mu.Lock()
			p.outCancel = nil
			p.activeTr = nil
			p.mu.Unlock()
			p.notifyTransferActive(false)
		})
	}
	defer clearActive()

	if dialFn != nil {
		opts = append(opts, lgsend.WithDialContext(dialFn))
	}

	var progMu sync.Mutex
	fileBytes := map[string]int64{}
	doneFiles := map[string]bool{}
	opts = append(opts, lgsend.WithProgress(func(file string, done, total int64) {
		progMu.Lock()
		fileBytes[file] = done
		if total > 0 && done >= total {
			doneFiles[file] = true
		}
		var sum int64
		for _, v := range fileBytes {
			sum += v
		}
		completedCount := len(doneFiles)
		progMu.Unlock()

		p.mu.Lock()
		if p.activeTr != nil {
			p.activeTr.State = "transferring"
			p.activeTr.CurrentFile = file
			p.activeTr.FilesDone = completedCount
			p.activeTr.BytesDone = sum
			if p.activeTr.BytesTotal > 0 {
				pct := int((sum * 100) / p.activeTr.BytesTotal)
				if pct > 100 {
					pct = 100
				}
				p.activeTr.Percent = pct
			}
		}
		now := time.Now()
		shouldEmit := now.Sub(p.lastProgressAt) >= 200*time.Millisecond || (total > 0 && done >= total)
		if shouldEmit {
			p.lastProgressAt = now
		}
		p.mu.Unlock()
		if shouldEmit {
			p.notifyState()
		}
	}))

	lcfg := p.buildLocalgoConfig("", 0)
	proto := lgmodel.ProtocolTypeHTTPS
	if strings.EqualFold(peer.Protocol, "http") {
		proto = lgmodel.ProtocolTypeHTTP
	}
	device := &lgmodel.Device{
		IP:          peer.IP,
		Port:        peer.Port,
		Protocol:    proto,
		Alias:       peer.Alias,
		Fingerprint: strings.ToLower(peer.Fingerprint),
	}

	err := lgsend.SendToDevice(sendCtx, lcfg, device, paths, lglogging.NewQuiet(), opts...)

	finalTr := ActiveTransfer{
		TransferID:    trID,
		Direction:     "out",
		PeerAlias:     peer.Alias,
		CurrentFile:   specs[len(specs)-1].FileName,
		FilesTotal:    len(specs),
		BytesTotal:    totalBytes,
		ownerClientID: ownerID,
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || sendCtx.Err() != nil {
			finalTr.State = "cancelled"
			finalTr.Error = "Transfer cancelled"
		} else {
			finalTr.State = "error"
			finalTr.Error = friendlySendError(err)
		}
		// Clear activeTr BEFORE invoking OnTransferDone so no stale "waiting"/"transferring"
		// state snapshot can ever be broadcast after transfer_done!
		clearActive()
		if p.hooks.OnTransferDone != nil {
			p.hooks.OnTransferDone(finalTr, nil)
		}
		return finalTr, errors.New(finalTr.Error)
	}

	finalTr.FilesDone = len(specs)
	finalTr.BytesDone = totalBytes
	finalTr.Percent = 100
	finalTr.State = "done"
	clearActive()
	if p.hooks.OnTransferDone != nil {
		p.hooks.OnTransferDone(finalTr, nil)
	}
	return finalTr, nil
}

func friendlySendError(err error) string {
	s := err.Error()
	switch {
	case strings.Contains(s, "403") || strings.Contains(strings.ToLower(s), "forbidden"):
		return "Declined on receiving device"
	case strings.Contains(s, "409") || strings.Contains(strings.ToLower(s), "conflict"):
		return "Receiving device is busy with another transfer"
	case strings.Contains(s, "401") || strings.Contains(s, "PIN required"):
		return "Receiving device requires a PIN"
	case strings.Contains(s, "422"):
		return "File verification failed on receiving device"
	case strings.Contains(strings.ToLower(s), "cancelled"):
		return "Transfer cancelled"
	default:
		return "Could not reach receiving device"
	}
}

func (p *ProtocolEngine) notifyState() {
	if p.hooks.OnStateChange != nil {
		p.hooks.OnStateChange()
	}
}

func (p *ProtocolEngine) notifyTransferActive(active bool) {
	if p.hooks.OnTransferActive != nil {
		p.hooks.OnTransferActive(active)
	}
}

// peerCertFingerprint returns uppercase SHA-256 of the TLS peer certificate if presented (used in tests).
func peerCertFingerprint(r *http.Request) string {
	if r == nil || r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return ""
	}
	sum := sha256.Sum256(r.TLS.PeerCertificates[0].Raw)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func toInt64(v interface{}) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	default:
		return 0
	}
}
