package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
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

// PendingIncoming describes an inbound transfer waiting for the Receive-owner app's Accept/Decline.
type PendingIncoming struct {
	TransferID    string       `json:"transferId"`
	SenderAlias   string       `json:"senderAlias"`
	SenderModel   string       `json:"senderModel,omitempty"`
	SenderIP      string       `json:"senderIp"`
	SenderFP      string       `json:"senderFingerprint"`
	Trusted       bool         `json:"trusted"`
	TotalFiles    int          `json:"totalFiles"`
	TotalBytes    int64        `json:"totalBytes"`
	Files         []LSFileMeta `json:"files"`
	CreatedAt     int64        `json:"createdAt"`
	ownerClientID string
	ownerPeer     PeerIdentity
	appDataDir    string
	destSubdir    string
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
	State         string `json:"state"` // "waiting", "transferring", "done", "partial", "cancelled", "error"
	Error         string `json:"error,omitempty"`
	ErrorCode     string `json:"errorCode,omitempty"`
	ownerClientID string
	ownerApp      string
}

// SendSpec identifies one local file to upload to a peer.
// IPC callers populate File (opened and validated once via OpenReadableFile) so hashing
// and upload read exclusively from the pinned fd; Path-only specs remain supported for tests.
type SendSpec struct {
	Path     string
	File     *os.File
	Size     int64
	ModTime  time.Time
	FileName string
	MimeType string
}

func closeSendSpecs(specs []SendSpec) {
	for i := range specs {
		if specs[i].File != nil {
			_ = specs[i].File.Close()
			specs[i].File = nil
		}
	}
}

// ReceivePolicy describes the active Receive Lease owner's policy when a phone posts /prepare-upload.
type ReceivePolicy struct {
	OwnerClientID    string
	OwnerPeer        PeerIdentity
	AppDataDir       string
	DestSubdir       string
	AcceptExtensions []string // lowercase ".ext"
	MaxFileBytes     int64
	MaxFiles         int
	AllowAutoAccept  bool
}

// ProtocolHooks connects ProtocolEngine events back to the coordinating Daemon.
type ProtocolHooks struct {
	ResolveReceivePolicy func() *ReceivePolicy
	OnStateChange        func()
	OnTransferActive     func(active bool, ownerClientID, direction string)
	OnTransferDone       func(tr ActiveTransfer, delivered []DeliveredFile)
}

type inboundBatch struct {
	transferID    string
	ownerClientID string
	ownerPeer     PeerIdentity
	appDataDir    string
	destSubdir    string
	senderAlias   string
	senderFP      string
	filesTotal    int
	filesDone     int
	failedFiles   int
	lastErr       string
	bytesTotal    int64
	fileBytes     map[string]int64
	delivered     []DeliveredFile
	stallTimer    *time.Timer
}

const defaultInboundStallTimeout = 60 * time.Second

// ProtocolEngine delegates LocalSend v1/v2/v2.2/v3 server and outbound transfers
// to localgo while enforcing exclusive per-app Receive Leases, per-app verified-cert
// trust, and direct atomic delivery into the receiving app's OAP data directory.
type ProtocolEngine struct {
	mu                  sync.Mutex
	identity            *Identity
	settings            *SettingsStore
	storage             *Storage
	discovery           *Discovery
	hooks               ProtocolHooks
	dialContext         func(ctx context.Context, network, addr string) (net.Conn, error)
	inboundStallTimeout time.Duration

	server       *lgserver.Server
	serverCfg    *lgconfig.Config
	serverCancel context.CancelFunc
	serverDone   chan struct{}
	eventsStop   chan struct{}
	serving      bool
	deviceModel  string

	pending        *PendingIncoming
	pendingVerFP   string
	inbound        *inboundBatch
	activeTr       *ActiveTransfer
	outCancel      context.CancelFunc
	lastProgressAt time.Time
}

// NewProtocolEngine creates the localgo-backed protocol engine.
func NewProtocolEngine(identity *Identity, settings *SettingsStore, storage *Storage, hooks ProtocolHooks) *ProtocolEngine {
	return &ProtocolEngine{
		identity:            identity,
		settings:            settings,
		storage:             storage,
		hooks:               hooks,
		deviceModel:         "BMW iDrive",
		inboundStallTimeout: defaultInboundStallTimeout,
	}
}

// SetInboundStallTimeout overrides the inactivity timeout for accepted inbound transfers (for tests).
func (p *ProtocolEngine) SetInboundStallTimeout(d time.Duration) {
	p.mu.Lock()
	p.inboundStallTimeout = d
	p.mu.Unlock()
}

// InboundStallTimeout returns the configured inbound inactivity timeout.
func (p *ProtocolEngine) InboundStallTimeout() time.Duration {
	p.mu.Lock()
	d := p.inboundStallTimeout
	p.mu.Unlock()
	if d <= 0 {
		return defaultInboundStallTimeout
	}
	return d
}

func (p *ProtocolEngine) stopInboundStallTimerLocked() {
	if p.inbound != nil && p.inbound.stallTimer != nil {
		p.inbound.stallTimer.Stop()
		p.inbound.stallTimer = nil
	}
}

func (p *ProtocolEngine) resetInboundStallTimerLocked(transferID string) {
	if p.inbound == nil || p.inbound.transferID != transferID {
		return
	}
	if p.inbound.stallTimer != nil {
		p.inbound.stallTimer.Stop()
		p.inbound.stallTimer = nil
	}
	timeout := p.inboundStallTimeout
	if timeout <= 0 {
		return
	}
	p.inbound.stallTimer = time.AfterFunc(timeout, func() {
		p.onInboundStalled(transferID)
	})
}

func (p *ProtocolEngine) onInboundStalled(transferID string) {
	p.mu.Lock()
	if p.inbound == nil || p.inbound.transferID != transferID {
		p.mu.Unlock()
		return
	}
	srv := p.server
	delivered := append([]DeliveredFile(nil), p.inbound.delivered...)
	p.stopInboundStallTimerLocked()
	var stalledTr ActiveTransfer
	if p.activeTr != nil {
		stalledTr = *p.activeTr
	} else {
		stalledTr = ActiveTransfer{
			TransferID:    transferID,
			Direction:     "in",
			PeerAlias:     p.inbound.senderAlias,
			FilesDone:     p.inbound.filesDone,
			FilesTotal:    p.inbound.filesTotal,
			BytesTotal:    p.inbound.bytesTotal,
			ownerClientID: p.inbound.ownerClientID,
			ownerApp:      p.inbound.ownerPeer.AppID,
		}
	}
	stalledTr.State = "error"
	stalledTr.Error = "Transfer timed out"
	stalledTr.ErrorCode = "timeout"
	p.inbound = nil
	p.activeTr = nil
	p.mu.Unlock()

	dlog.Warnf("inbound transfer stalled id=%s app=%s peer=%q files=%d/%d", transferID, stalledTr.ownerApp, stalledTr.PeerAlias, stalledTr.FilesDone, stalledTr.FilesTotal)
	if srv != nil {
		srv.CancelSession(transferID)
	}
	p.storage.CleanIncomingTmp()
	p.notifyTransferActive(false, "", "")
	if p.hooks.OnTransferDone != nil {
		p.hooks.OnTransferDone(stalledTr, delivered)
	} else {
		p.notifyState()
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

// UpdateDeviceModel updates the running localgo server's announced deviceModel (e.g. "BMW · LocalSend").
func (p *ProtocolEngine) UpdateDeviceModel(model string) {
	clean := strings.TrimSpace(model)
	if clean == "" {
		clean = "BMW iDrive"
	}
	p.mu.Lock()
	p.deviceModel = clean
	if p.serverCfg != nil {
		m := clean
		p.serverCfg.DeviceModel = &m
	}
	p.mu.Unlock()
}

func (p *ProtocolEngine) buildLocalgoConfig(bindIP string, port int) *lgconfig.Config {
	p.mu.Lock()
	modelName := p.deviceModel
	p.mu.Unlock()
	return p.buildLocalgoConfigWithModel(bindIP, port, modelName)
}

func (p *ProtocolEngine) buildLocalgoConfigWithModel(bindIP string, port int, modelName string) *lgconfig.Config {
	cfg := p.settings.Snapshot()
	if modelName == "" {
		modelName = "BMW iDrive"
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
		AutoAccept:          false,
		NoClipboard:         true,
		Quiet:               true,
		HistoryFile:         lghistory.DisabledSentinel,
		FileConflictResolve: "rename",
		MaxTotalSize:        int64(maxSendBatchFiles) * DefaultMaxFileBytes,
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
	lcfg := p.buildLocalgoConfigWithModel(bindHost, port, p.deviceModel)
	broker := lgevents.NewBroker()
	subCh, _ := broker.Subscribe()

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
	eventsStop := make(chan struct{})

	p.server = srv
	p.serverCfg = lcfg
	p.serverCancel = srvCancel
	p.serverDone = doneCh
	p.eventsStop = eventsStop
	p.serving = true
	p.mu.Unlock()

	go p.consumeEvents(subCh, eventsStop)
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
	eventsStop := p.eventsStop
	outCancel := p.outCancel
	p.server = nil
	p.serverCfg = nil
	p.serverCancel = nil
	p.serverDone = nil
	p.eventsStop = nil
	p.serving = false
	p.pending = nil
	p.pendingVerFP = ""
	p.stopInboundStallTimerLocked()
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
	if eventsStop != nil {
		close(eventsStop)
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

// AbortPendingForOwner declines any unanswered incoming prompt owned by ownerClientID (or any if ownerClientID == "").
func (p *ProtocolEngine) AbortPendingForOwner(ownerClientID string) bool {
	p.mu.Lock()
	srv := p.server
	pend := p.pending
	if pend == nil || (ownerClientID != "" && pend.ownerClientID != ownerClientID) {
		p.mu.Unlock()
		return false
	}
	p.pending = nil
	p.pendingVerFP = ""
	p.mu.Unlock()

	if srv != nil {
		if reg := srv.PendingRegistry(); reg != nil {
			reg.Decide(pend.TransferID, false)
		}
	}
	return true
}

// AbortClientTransfers aborts any pending prompt or active inbound/outbound transfer belonging to clientID.
func (p *ProtocolEngine) AbortClientTransfers(clientID string) {
	if clientID == "" {
		return
	}
	p.mu.Lock()
	srv := p.server
	var pendID string
	if p.pending != nil && p.pending.ownerClientID == clientID {
		pendID = p.pending.TransferID
		p.pending = nil
		p.pendingVerFP = ""
	}
	var outCancel context.CancelFunc
	clearedInbound := false
	var cancelSessID string
	if p.activeTr != nil && p.activeTr.ownerClientID == clientID {
		if p.activeTr.Direction == "out" {
			outCancel = p.outCancel
			p.activeTr.State = "cancelled"
		} else {
			if p.inbound != nil {
				cancelSessID = p.inbound.transferID
			}
			p.stopInboundStallTimerLocked()
			p.inbound = nil
			p.activeTr = nil
			clearedInbound = true
		}
	}
	p.mu.Unlock()

	if outCancel != nil {
		outCancel()
	}
	if srv != nil && pendID != "" {
		if reg := srv.PendingRegistry(); reg != nil {
			reg.Decide(pendID, false)
		}
	}
	if srv != nil && cancelSessID != "" {
		srv.CancelSession(cancelSessID)
	}
	if clearedInbound {
		p.storage.CleanIncomingTmp()
		p.notifyTransferActive(false, "", "")
	}
}

// HasPendingForOther reports whether an unanswered incoming prompt is currently held by
// a client other than callerClientID.
func (p *ProtocolEngine) HasPendingForOther(callerClientID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pending != nil && p.pending.ownerClientID != callerClientID
}

// RespondIncoming accepts or declines a waiting incoming transfer prompt.
// trust controls whether the verified client certificate fingerprint is added to the owning
// app's trusted device list on accept (defaults to true when nil for backward compatibility).
// Returns (statusCode, error); statusCode is 403 if the caller does not own the active receive session.
func (p *ProtocolEngine) RespondIncoming(callerClientID, transferID string, accept bool, trust *bool) (int, error) {
	if strings.TrimSpace(callerClientID) == "" {
		return 403, fmt.Errorf("not owner of active receive session")
	}
	if strings.TrimSpace(transferID) == "" {
		return 400, fmt.Errorf("missing transferId")
	}
	p.mu.Lock()
	srv := p.server
	pend := p.pending
	verFP := p.pendingVerFP
	if srv == nil || pend == nil {
		p.mu.Unlock()
		return 400, fmt.Errorf("no pending transfer")
	}
	if pend.ownerClientID == "" || pend.ownerClientID != callerClientID {
		p.mu.Unlock()
		return 403, fmt.Errorf("not owner of active receive session")
	}
	if transferID != pend.TransferID {
		p.mu.Unlock()
		return 400, fmt.Errorf("transfer prompt expired")
	}
	if accept && p.activeTr != nil {
		p.mu.Unlock()
		return 409, fmt.Errorf("another transfer is currently in progress")
	}
	id := pend.TransferID
	ownerClientID := pend.ownerClientID
	ownerPeer := pend.ownerPeer
	appDataDir := pend.appDataDir
	destSubdir := pend.destSubdir
	if accept {
		p.inbound = &inboundBatch{
			transferID:    id,
			ownerClientID: ownerClientID,
			ownerPeer:     ownerPeer,
			appDataDir:    appDataDir,
			destSubdir:    destSubdir,
			senderAlias:   pend.SenderAlias,
			senderFP:      firstNonEmpty(verFP, pend.SenderFP),
			filesTotal:    pend.TotalFiles,
			bytesTotal:    pend.TotalBytes,
			fileBytes:     map[string]int64{},
		}
		p.activeTr = &ActiveTransfer{
			TransferID:    id,
			Direction:     "in",
			PeerAlias:     pend.SenderAlias,
			FilesTotal:    pend.TotalFiles,
			BytesTotal:    pend.TotalBytes,
			State:         "transferring",
			ownerClientID: ownerClientID,
			ownerApp:      ownerPeer.AppID,
		}
		p.resetInboundStallTimerLocked(id)
	}
	p.pending = nil
	p.pendingVerFP = ""
	p.mu.Unlock()

	if accept {
		p.notifyTransferActive(true, ownerClientID, "in")
	}
	if reg := srv.PendingRegistry(); reg != nil {
		if !reg.Decide(id, accept) {
			p.clearInboundIfMatching(id)
			return 400, fmt.Errorf("transfer prompt expired")
		}
	}
	shouldTrust := true
	if trust != nil {
		shouldTrust = *trust
	}
	if accept && shouldTrust && verFP != "" && ownerPeer.AppID != "" {
		// Record verified TLS client certificate fingerprint strictly for this receiving app,
		// and only after reg.Decide confirmed the pending transfer was actually accepted.
		_ = p.settings.TrustDeviceForApp(ownerPeer.AppID, verFP, pend.SenderAlias, pend.SenderModel)
	}
	p.notifyState()
	return 0, nil
}

// CancelTransferForClient aborts the caller's active transfer or declines the caller's pending prompt.
// Returns (403, err) if another app owns the active transfer/prompt.
func (p *ProtocolEngine) CancelTransferForClient(callerClientID string) (int, error) {
	if strings.TrimSpace(callerClientID) == "" {
		return 403, fmt.Errorf("cannot cancel another app's transfer")
	}
	p.mu.Lock()
	srv := p.server
	if p.activeTr != nil {
		if p.activeTr.ownerClientID == "" || p.activeTr.ownerClientID != callerClientID {
			p.mu.Unlock()
			return 403, fmt.Errorf("cannot cancel another app's transfer")
		}
		if p.activeTr.Direction == "out" {
			outCancel := p.outCancel
			p.activeTr.State = "cancelled"
			p.mu.Unlock()
			if outCancel != nil {
				outCancel()
			}
			p.notifyState()
			return 0, nil
		}
		// Active inbound transfer owned by caller: cancel server session, discard inbound state & emit cancelled completion.
		cancelledTr := *p.activeTr
		cancelledTr.State = "cancelled"
		cancelledTr.Error = "Transfer cancelled"
		cancelledTr.ErrorCode = "cancelled"
		var cancelSessID string
		var delivered []DeliveredFile
		if p.inbound != nil {
			cancelSessID = p.inbound.transferID
			delivered = append([]DeliveredFile(nil), p.inbound.delivered...)
		}
		p.stopInboundStallTimerLocked()
		p.inbound = nil
		p.activeTr = nil
		p.mu.Unlock()

		if srv != nil && cancelSessID != "" {
			srv.CancelSession(cancelSessID)
		}
		p.storage.CleanIncomingTmp()
		p.notifyTransferActive(false, "", "")
		if p.hooks.OnTransferDone != nil {
			p.hooks.OnTransferDone(cancelledTr, delivered)
		} else {
			p.notifyState()
		}
		return 0, nil
	}

	if p.pending != nil {
		if p.pending.ownerClientID == "" || p.pending.ownerClientID != callerClientID {
			p.mu.Unlock()
			return 403, fmt.Errorf("cannot cancel another app's transfer")
		}
		pendID := p.pending.TransferID
		p.pending = nil
		p.pendingVerFP = ""
		p.mu.Unlock()
		if srv != nil {
			if reg := srv.PendingRegistry(); reg != nil {
				reg.Decide(pendID, false)
			}
		}
		p.notifyState()
		return 0, nil
	}

	p.mu.Unlock()
	return 0, nil
}

func (p *ProtocolEngine) consumeEvents(ch <-chan lgevents.Event, stopCh <-chan struct{}) {
	for {
		var ev lgevents.Event
		var ok bool
		select {
		case <-stopCh:
			return
		case ev, ok = <-ch:
			if !ok {
				return
			}
		}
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

		case lgevents.TypeTransferCancelled:
			if m, ok := ev.Data.(map[string]string); ok {
				p.handleCancelledEvent(m["sessionId"], m["by"])
			}
		}
	}
}

func fileExtensionAllowed(fileName string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(fileName)))
	if ext == "" {
		return false
	}
	for _, a := range allowed {
		if ext == a {
			return true
		}
	}
	return false
}

func (p *ProtocolEngine) handlePendingEvent(pt lghandlers.PendingTransfer) {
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

	// Strictly require an active (non-draining) Receive Lease!
	var policy *ReceivePolicy
	if p.hooks.ResolveReceivePolicy != nil {
		policy = p.hooks.ResolveReceivePolicy()
	}
	if policy == nil || policy.OwnerClientID == "" || policy.AppDataDir == "" || policy.DestSubdir == "" {
		dlog.Warnf("inbound rejected id=%s from=%q: no active receive lease", pt.ID, pt.SenderAlias)
		reg.Decide(pt.ID, false)
		return
	}

	maxFiles := clampMaxFiles(policy.MaxFiles)
	if len(pt.Files) == 0 || len(pt.Files) > maxFiles {
		dlog.Warnf("inbound rejected id=%s app=%s from=%q: file count %d exceeds max %d", pt.ID, policy.OwnerPeer.AppID, pt.SenderAlias, len(pt.Files), maxFiles)
		reg.Decide(pt.ID, false)
		return
	}

	maxFileBytes := clampMaxFileBytes(policy.MaxFileBytes)

	var totalBytes int64
	files := make([]LSFileMeta, 0, len(pt.Files))
	for _, f := range pt.Files {
		if f.Size < 0 || f.Size > maxFileBytes || !fileExtensionAllowed(f.Name, policy.AcceptExtensions) {
			dlog.Warnf("inbound rejected id=%s app=%s from=%q: file size=%d or extension disallowed (max=%d)", pt.ID, policy.OwnerPeer.AppID, pt.SenderAlias, f.Size, maxFileBytes)
			reg.Decide(pt.ID, false)
			return
		}
		if f.Size > math.MaxInt64-totalBytes {
			dlog.Warnf("inbound rejected id=%s app=%s from=%q: total file size overflow", pt.ID, policy.OwnerPeer.AppID, pt.SenderAlias)
			reg.Decide(pt.ID, false)
			return
		}
		totalBytes += f.Size
		files = append(files, LSFileMeta{
			ID:       f.ID,
			FileName: f.Name,
			Size:     f.Size,
			FileType: f.Type,
		})
	}

	// Enforce head-unit disk free-space safety headroom before prompting or auto-accepting.
	// Budget 2x totalBytes because staging (ext4) and app delivery (ecryptfs) share the same
	// underlying partition on BMW MGU and coexist briefly before staging cleanup.
	neededTotal, dblErr := doubleBytes(totalBytes)
	if dblErr != nil {
		dlog.Warnf("inbound rejected id=%s app=%s from=%q: %v (needed=%d)", pt.ID, policy.OwnerPeer.AppID, pt.SenderAlias, dblErr, totalBytes)
		reg.Decide(pt.ID, false)
		return
	}
	if err := p.storage.CheckSpace(p.storage.IncomingTmpDir(), totalBytes); err != nil {
		dlog.Warnf("inbound rejected id=%s app=%s from=%q: %v (needed=%d)", pt.ID, policy.OwnerPeer.AppID, pt.SenderAlias, err, totalBytes)
		reg.Decide(pt.ID, false)
		return
	}
	if err := p.storage.CheckSpace(policy.AppDataDir, neededTotal); err != nil {
		dlog.Warnf("inbound rejected id=%s app=%s from=%q: %v (needed=%d)", pt.ID, policy.OwnerPeer.AppID, pt.SenderAlias, err, neededTotal)
		reg.Decide(pt.ID, false)
		return
	}

	verifiedFP := strings.ToUpper(strings.TrimSpace(pt.VerifiedClientCert))
	reportedFP := strings.ToUpper(strings.TrimSpace(pt.SenderFingerprint))
	effectiveFP := firstNonEmpty(verifiedFP, reportedFP)

	appID := policy.OwnerPeer.AppID
	autoAccEnabled, _ := p.settings.AppSnapshot(appID)
	// Security: Auto-Accept Trusted ONLY triggers when:
	//  1. The active Receive Lease allows auto-accept,
	//  2. THIS specific app has Auto-Accept Trusted enabled, and
	//  3. A verified TLS client certificate matches a fingerprint previously trusted BY THIS APP.
	trustedVerified := verifiedFP != "" && p.settings.IsTrustedForApp(appID, verifiedFP)
	if policy.AllowAutoAccept && autoAccEnabled && trustedVerified {
		p.mu.Lock()
		if p.activeTr != nil || p.pending != nil {
			p.mu.Unlock()
			reg.Decide(pt.ID, false)
			return
		}
		p.inbound = &inboundBatch{
			transferID:    pt.ID,
			ownerClientID: policy.OwnerClientID,
			ownerPeer:     policy.OwnerPeer,
			appDataDir:    policy.AppDataDir,
			destSubdir:    policy.DestSubdir,
			senderAlias:   pt.SenderAlias,
			senderFP:      verifiedFP,
			filesTotal:    len(files),
			bytesTotal:    totalBytes,
			fileBytes:     map[string]int64{},
		}
		p.activeTr = &ActiveTransfer{
			TransferID:    pt.ID,
			Direction:     "in",
			PeerAlias:     pt.SenderAlias,
			FilesTotal:    len(files),
			BytesTotal:    totalBytes,
			State:         "transferring",
			ownerClientID: policy.OwnerClientID,
			ownerApp:      appID,
		}
		p.resetInboundStallTimerLocked(pt.ID)
		p.mu.Unlock()
		p.notifyTransferActive(true, policy.OwnerClientID, "in")
		dlog.Infof("inbound auto-accepted id=%s app=%s from=%q files=%d bytes=%d", pt.ID, appID, pt.SenderAlias, len(files), totalBytes)
		reg.Decide(pt.ID, true)
		p.notifyState()
		return
	}

	pend := &PendingIncoming{
		TransferID:    pt.ID,
		SenderAlias:   pt.SenderAlias,
		SenderModel:   pt.SenderModel,
		SenderIP:      pt.SenderIP,
		SenderFP:      effectiveFP,
		Trusted:       trustedVerified,
		TotalFiles:    len(files),
		TotalBytes:    totalBytes,
		Files:         files,
		CreatedAt:     pt.CreatedAt,
		ownerClientID: policy.OwnerClientID,
		ownerPeer:     policy.OwnerPeer,
		appDataDir:    policy.AppDataDir,
		destSubdir:    policy.DestSubdir,
	}

	p.mu.Lock()
	if p.pending != nil || p.activeTr != nil {
		p.mu.Unlock()
		reg.Decide(pt.ID, false)
		return
	}
	p.pending = pend
	p.pendingVerFP = verifiedFP
	p.mu.Unlock()
	dlog.Infof("inbound pending id=%s app=%s from=%q ip=%s files=%d bytes=%d", pt.ID, appID, pt.SenderAlias, pt.SenderIP, len(files), totalBytes)
	p.notifyState()
}

func (p *ProtocolEngine) handleProgressEvent(m map[string]interface{}) {
	fileName, _ := m["file"].(string)
	sessID, _ := m["sessionId"].(string)
	written := toInt64(m["bytes"])
	total := toInt64(m["total"])

	p.mu.Lock()
	if p.activeTr == nil || p.activeTr.Direction != "in" {
		p.mu.Unlock()
		return
	}
	if p.inbound != nil {
		if sessID != "" && p.inbound.transferID != sessID {
			p.mu.Unlock()
			return
		}
		p.resetInboundStallTimerLocked(p.inbound.transferID)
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
	sessID, _ := m["sessionId"].(string)
	senderAlias, _ := m["senderAlias"].(string)
	savedPath, _ := m["path"].(string)
	fileType, _ := m["fileType"].(string)

	p.mu.Lock()
	if p.inbound == nil || (sessID != "" && p.inbound.transferID != sessID) {
		p.mu.Unlock()
		if savedPath != "" && savedPath != "<clipboard>" {
			_ = os.Remove(savedPath)
		}
		return
	}
	senderFP := p.inbound.senderFP
	if senderAlias == "" {
		senderAlias = p.inbound.senderAlias
	}
	appDataDir := p.inbound.appDataDir
	destSubdir := p.inbound.destSubdir
	ownerPeer := p.inbound.ownerPeer
	ownerClientID := p.inbound.ownerClientID
	transferID := p.inbound.transferID
	p.mu.Unlock()

	var delivered DeliveredFile
	var deliverErr error
	if savedPath != "" && savedPath != "<clipboard>" {
		delivered, deliverErr = p.storage.DeliverIncomingFile(savedPath, appDataDir, destSubdir, fileName, fileType, senderAlias, senderFP, ownerPeer)
		if deliverErr != nil {
			dlog.Errorf("inbound delivery failed id=%s app=%s bytesErr=%v", transferID, ownerPeer.AppID, deliverErr)
		} else {
			dlog.Debugf("inbound delivered id=%s app=%s size=%d", transferID, ownerPeer.AppID, delivered.Size)
		}
	}

	var doneTr *ActiveTransfer
	var deliveredBatch []DeliveredFile

	p.mu.Lock()
	if p.inbound != nil && p.inbound.transferID == transferID {
		if deliverErr != nil {
			p.inbound.failedFiles++
			p.inbound.lastErr = deliverErr.Error()
		} else {
			if delivered.Path != "" {
				p.inbound.delivered = append(p.inbound.delivered, delivered)
			}
			p.inbound.filesDone++
		}
		if p.activeTr != nil {
			p.activeTr.FilesDone = p.inbound.filesDone
			p.activeTr.CurrentFile = fileName
		}
		processed := p.inbound.filesDone + p.inbound.failedFiles
		if processed >= p.inbound.filesTotal || p.inbound.filesTotal <= 1 {
			tr := ActiveTransfer{
				TransferID:    transferID,
				Direction:     "in",
				PeerAlias:     senderAlias,
				CurrentFile:   fileName,
				FilesDone:     p.inbound.filesDone,
				FilesTotal:    p.inbound.filesTotal,
				BytesDone:     p.inbound.bytesTotal,
				BytesTotal:    p.inbound.bytesTotal,
				Percent:       100,
				State:         "done",
				ownerClientID: ownerClientID,
				ownerApp:      ownerPeer.AppID,
			}
			if p.inbound.failedFiles > 0 {
				if len(p.inbound.delivered) > 0 {
					tr.State = "partial"
				} else {
					tr.State = "error"
				}
				tr.Error = p.inbound.lastErr
				if strings.Contains(strings.ToLower(p.inbound.lastErr), "free disk space") {
					tr.ErrorCode = "disk_full"
				} else {
					tr.ErrorCode = "delivery_failed"
				}
			}
			doneTr = &tr
			deliveredBatch = append([]DeliveredFile(nil), p.inbound.delivered...)
			p.stopInboundStallTimerLocked()
			p.inbound = nil
			p.activeTr = nil
		} else {
			p.resetInboundStallTimerLocked(transferID)
		}
	} else if deliverErr == nil && delivered.FileName != "" {
		// Inbound batch was cancelled while this file was finishing delivery — clean up safely inside os.Root.
		p.storage.RemoveDeliveredFile(appDataDir, destSubdir, delivered.FileName)
	}
	p.mu.Unlock()

	if doneTr != nil {
		dlog.Infof("inbound finished id=%s app=%s state=%s files=%d/%d bytes=%d err=%q", doneTr.TransferID, doneTr.ownerApp, doneTr.State, doneTr.FilesDone, doneTr.FilesTotal, doneTr.BytesDone, doneTr.Error)
		p.notifyTransferActive(false, "", "")
		if p.hooks.OnTransferDone != nil {
			p.hooks.OnTransferDone(*doneTr, deliveredBatch)
		}
	} else {
		p.notifyState()
	}
}

func (p *ProtocolEngine) handleCancelledEvent(sessionID, by string) {
	p.mu.Lock()
	if p.inbound == nil || (sessionID != "" && p.inbound.transferID != sessionID) {
		p.mu.Unlock()
		return
	}
	delivered := append([]DeliveredFile(nil), p.inbound.delivered...)
	var cancelledTr ActiveTransfer
	if p.activeTr != nil {
		cancelledTr = *p.activeTr
	} else {
		cancelledTr = ActiveTransfer{
			TransferID:    p.inbound.transferID,
			Direction:     "in",
			PeerAlias:     p.inbound.senderAlias,
			FilesDone:     p.inbound.filesDone,
			FilesTotal:    p.inbound.filesTotal,
			BytesTotal:    p.inbound.bytesTotal,
			ownerClientID: p.inbound.ownerClientID,
			ownerApp:      p.inbound.ownerPeer.AppID,
		}
	}
	cancelledTr.State = "cancelled"
	cancelledTr.ErrorCode = "cancelled"
	if by == "sender" {
		cancelledTr.Error = "Cancelled by sender"
	} else {
		cancelledTr.Error = "Transfer cancelled"
	}
	p.stopInboundStallTimerLocked()
	p.inbound = nil
	p.activeTr = nil
	p.mu.Unlock()

	dlog.Infof("inbound cancelled id=%s app=%s by=%s files=%d/%d", cancelledTr.TransferID, cancelledTr.ownerApp, by, cancelledTr.FilesDone, cancelledTr.FilesTotal)
	p.storage.CleanIncomingTmp()
	p.notifyTransferActive(false, "", "")
	if p.hooks.OnTransferDone != nil {
		p.hooks.OnTransferDone(cancelledTr, delivered)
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
		p.stopInboundStallTimerLocked()
		p.inbound = nil
		p.activeTr = nil
		cleared = true
	}
	p.mu.Unlock()
	if cleared {
		p.notifyTransferActive(false, "", "")
	}
}

// SendFiles sends one or more local files to a discovered peer using localgo's SendToDevice
// (full LocalSend v2.2 mTLS client cert, fingerprint pinning, SHA-256 verification, retries, and /cancel).
func (p *ProtocolEngine) SendFiles(ctx context.Context, peer PeerInfo, specs []SendSpec, ownerClientID ...string) (ActiveTransfer, error) {
	ownerID := ""
	if len(ownerClientID) > 0 {
		ownerID = ownerClientID[0]
	}
	return p.sendFilesInternal(ctx, peer, specs, ownerID, "", nil)
}

type armResult struct {
	status     int
	code       string
	transferID string
	err        error
}

func (p *ProtocolEngine) sendFilesInternal(ctx context.Context, peer PeerInfo, specs []SendSpec, ownerID, ownerApp string, onArmed chan<- armResult) (ActiveTransfer, error) {
	defer closeSendSpecs(specs)

	signalArmed := func(status int, code, transferID string, err error) {
		if onArmed != nil {
			onArmed <- armResult{status: status, code: code, transferID: transferID, err: err}
			onArmed = nil
		}
	}

	if len(specs) == 0 {
		err := fmt.Errorf("no files selected")
		signalArmed(400, "invalid_request", "", err)
		return ActiveTransfer{}, err
	}
	if !strings.EqualFold(peer.Protocol, "https") {
		err := fmt.Errorf("Encryption must be enabled on the receiving device")
		signalArmed(403, "insecure_peer", "", err)
		return ActiveTransfer{}, err
	}

	var totalBytes int64
	var paths []string
	var sources []lgsend.Source
	opts := []lgsend.SendOption{
		lgsend.WithNonInteractive(true),
		lgsend.WithVerify(true),
	}
	for _, sp := range specs {
		if sp.File != nil {
			size := sp.Size
			modTime := sp.ModTime
			if size <= 0 || modTime.IsZero() {
				info, err := sp.File.Stat()
				if err != nil {
					wrapped := fmt.Errorf("cannot read %s: %w", sp.FileName, err)
					signalArmed(400, "invalid_request", "", wrapped)
					return ActiveTransfer{}, wrapped
				}
				size = info.Size()
				modTime = info.ModTime()
			}
			if size < 0 || size > math.MaxInt64-totalBytes {
				err := fmt.Errorf("file batch size exceeds limit")
				signalArmed(400, "invalid_request", "", err)
				return ActiveTransfer{}, err
			}
			totalBytes += size
			sources = append(sources, lgsend.Source{
				FileName: sp.FileName,
				Size:     size,
				MimeType: sp.MimeType,
				ModTime:  modTime,
				Reader:   sp.File,
			})
			continue
		}
		info, err := os.Stat(sp.Path)
		if err != nil {
			wrapped := fmt.Errorf("cannot read %s: %w", sp.FileName, err)
			signalArmed(400, "invalid_request", "", wrapped)
			return ActiveTransfer{}, wrapped
		}
		if info.Size() < 0 || info.Size() > math.MaxInt64-totalBytes {
			err := fmt.Errorf("file batch size exceeds limit")
			signalArmed(400, "invalid_request", "", err)
			return ActiveTransfer{}, err
		}
		totalBytes += info.Size()
		paths = append(paths, sp.Path)
		if sp.FileName != "" && sp.FileName != filepath.Base(sp.Path) {
			opts = append(opts, lgsend.WithRemoteName(sp.Path, sp.FileName))
		}
	}
	if len(sources) > 0 {
		opts = append(opts, lgsend.WithSources(sources...))
	}

	sendCtx, cancel := context.WithCancel(ctx)
	trID := "out_" + randomID(6)

	p.mu.Lock()
	if p.activeTr != nil {
		p.mu.Unlock()
		cancel()
		err := fmt.Errorf("another transfer is currently in progress")
		signalArmed(409, "busy", "", err)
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
		ownerApp:      ownerApp,
	}
	p.activeTr = tr
	p.outCancel = cancel
	p.mu.Unlock()

	p.notifyTransferActive(true, ownerID, "out")
	p.notifyState()
	signalArmed(0, "", trID, nil)
	startTime := time.Now()
	dlog.Infof("outbound start id=%s app=%s peer=%q (%s:%d %s) files=%d bytes=%d", trID, ownerApp, peer.Alias, peer.IP, peer.Port, peer.Protocol, len(specs), totalBytes)

	var cleanupOnce sync.Once
	clearActive := func() {
		cleanupOnce.Do(func() {
			cancel()
			p.mu.Lock()
			p.outCancel = nil
			p.activeTr = nil
			p.mu.Unlock()
			p.notifyTransferActive(false, "", "")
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
		ownerApp:      ownerApp,
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || sendCtx.Err() != nil {
			finalTr.State = "cancelled"
			finalTr.Error = "Transfer cancelled"
			finalTr.ErrorCode = "cancelled"
			dlog.Infof("outbound cancelled id=%s app=%s peer=%q dur=%s", trID, ownerApp, peer.Alias, time.Since(startTime).Round(time.Millisecond))
		} else {
			finalTr.State = "error"
			finalTr.ErrorCode, finalTr.Error = classifySendError(err)
			dlog.Errorf("outbound failed id=%s app=%s peer=%q files=%d bytes=%d dur=%s code=%s rawErr=%v friendly=%q",
				trID, ownerApp, peer.Alias, len(specs), totalBytes, time.Since(startTime).Round(time.Millisecond), finalTr.ErrorCode, err, finalTr.Error)
		}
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
	dlog.Infof("outbound done id=%s app=%s peer=%q files=%d bytes=%d dur=%s", trID, ownerApp, peer.Alias, len(specs), totalBytes, time.Since(startTime).Round(time.Millisecond))
	clearActive()
	if p.hooks.OnTransferDone != nil {
		p.hooks.OnTransferDone(finalTr, nil)
	}
	return finalTr, nil
}

func classifySendError(err error) (string, string) {
	if err == nil {
		return "", ""
	}
	if errors.Is(err, context.Canceled) {
		return "cancelled", "Transfer cancelled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout", "Transfer timed out"
	}
	var he *lgsend.HTTPStatusError
	if errors.As(err, &he) {
		switch {
		case he.StatusCode == http.StatusForbidden:
			return "peer_declined", "Declined on receiving device"
		case he.StatusCode == http.StatusConflict:
			return "peer_busy", "Receiving device is busy with another transfer"
		case he.StatusCode == http.StatusUnauthorized:
			return "pin_required", "Receiving device requires a PIN"
		case he.StatusCode == http.StatusUnprocessableEntity:
			return "checksum_mismatch", "File verification failed on receiving device"
		case he.StatusCode == http.StatusTooManyRequests:
			return "rate_limited", "Receiving device is busy; try again shortly"
		case he.StatusCode >= 500:
			return "peer_error", "Receiving device could not accept the transfer"
		}
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "fingerprint mismatch") {
		return "tls_mismatch", "Device certificate verification failed"
	}
	if strings.Contains(lower, "stalled") {
		return "timeout", "Transfer timed out"
	}
	return "peer_unreachable", "Could not reach receiving device"
}

func friendlySendError(err error) string {
	_, msg := classifySendError(err)
	return msg
}

func (p *ProtocolEngine) notifyState() {
	if p.hooks.OnStateChange != nil {
		p.hooks.OnStateChange()
	}
}

func (p *ProtocolEngine) notifyTransferActive(active bool, ownerClientID, direction string) {
	if p.hooks.OnTransferActive != nil {
		p.hooks.OnTransferActive(active, ownerClientID, direction)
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
