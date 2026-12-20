package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DaemonVersion is injected at build time from daemon/component.json via -ldflags.
var DaemonVersion = "dev"

// DaemonAPIVersion is the integer IPC wire contract version advertised on ping and state.
const DaemonAPIVersion = 1

var daemonCapabilities = []string{
	"send_multi",
	"receive_exclusive",
	"trust_choice",
	"seq_state",
	"error_codes",
}

// ReceiveLease represents the single exclusive Receive session owned by one IPC client.
type ReceiveLease struct {
	LeaseID          string
	OwnerClientID    string
	OwnerPeer        PeerIdentity
	AppName          string
	AppDataDir       string
	DestSubdir       string
	AcceptExtensions []string
	MaxFileBytes     int64
	MaxFiles         int
	AllowAutoAccept  bool
	ExpiresAt        time.Time
	Draining         bool // active transfer finishing in background; rejects new incoming uploads
	timer            *time.Timer
	drainTimer       *time.Timer
}

func stopReceiveLeaseTimers(rl *ReceiveLease) {
	if rl == nil {
		return
	}
	if rl.timer != nil {
		rl.timer.Stop()
		rl.timer = nil
	}
	if rl.drainTimer != nil {
		rl.drainTimer.Stop()
		rl.drainTimer = nil
	}
}

type netState uint8

const (
	netDown netState = iota
	netStarting
	netUp
	netStopping
)

type discoveryLeaseEntry struct {
	timer *time.Timer
	gen   uint64
}

// Daemon coordinates on-demand LocalSend sessions, firewall rules, per-app receive leases, and Unix socket IPC.
type Daemon struct {
	mu          sync.Mutex
	iface       string
	port        int
	actualPort  int
	localIP     string
	idleExitDur time.Duration
	identity    *Identity
	settings    *SettingsStore
	storage     *Storage
	firewall    Firewall
	resolver    *PeerResolver
	discovery   *Discovery
	proto       *ProtocolEngine
	onIdleExit  func()

	// Session state (strictly on-demand; off by default)
	sharingActive      bool
	netState           netState
	netCond            *sync.Cond
	netStartGen        uint64
	netErr             error
	netPinCount        int
	fwWatchStop        chan struct{}
	transferActive     bool
	transferOwnerID    string
	transferDir        string
	drainFallbackGrace time.Duration
	receiveLease       *ReceiveLease
	discoveryLeases    map[string]discoveryLeaseEntry // leaseID -> timer + generation
	nextLeaseGen       uint64

	// IPC state
	clients        map[*ipcClient]struct{}
	stateSeq       atomic.Uint64
	idleTimer      *time.Timer
	stopped        bool
	aliasChangedBy string
	aliasChangedAt int64
	listenTCPFn    func(bindIP net.IP, port int) (net.Listener, int, error)
}

type ipcOutbound struct {
	raw  []byte
	done chan struct{}
}

type ipcClient struct {
	id          string
	daemon      *Daemon
	conn        net.Conn
	peer        PeerIdentity
	connectedAt int64
	sendCh      chan ipcOutbound
	stateNotify chan struct{} // 1-slot coalesced state push trigger
	doneCh      chan struct{}
	closeOnce   sync.Once
	leases      map[string]struct{} // discovery/send lease IDs held by this client
	aliasTimes  []time.Time         // sliding 60s window of persisted alias mutations
	subscribe   bool
}

// DaemonState is the per-client projected state snapshot pushed to a connected OAP app.
// Private transfer details and pending prompts are ONLY populated for their owning client.
type DaemonState struct {
	Version           string           `json:"version"`
	APIVersion        int              `json:"apiVersion"`
	Capabilities      []string         `json:"capabilities,omitempty"`
	Seq               uint64           `json:"seq"`
	ProtocolVersion   string           `json:"protocolVersion"`
	Alias             string           `json:"alias"`
	Fingerprint       string           `json:"fingerprint"`
	Active            bool             `json:"active"`
	Discovering       bool             `json:"discovering"`
	Receiving         bool             `json:"receiving"`
	Draining          bool             `json:"draining"`
	ReceiveOwner      string           `json:"receiveOwner"` // "self", "other", or "none"
	Busy              bool             `json:"busy"`         // true when another client is actively transmitting
	RemainingSec      int              `json:"remainingSec"`
	AutoAcceptTrusted bool             `json:"autoAcceptTrusted"`
	DebugLog          bool             `json:"debugLog"`
	LocalIP           string           `json:"localIp,omitempty"`
	Port              int              `json:"port"`
	Peers             []PeerInfo       `json:"peers"`
	PendingIncoming   *PendingIncoming `json:"pendingIncoming,omitempty"`
	ActiveTransfer    *ActiveTransfer  `json:"activeTransfer,omitempty"`
	Trusted           []TrustedDevice  `json:"trusted"`
}

// DebugReceiveInfo summarizes the active Receive Lease for the standalone LocalSend Diagnostics screen.
type DebugReceiveInfo struct {
	OwnerApp     string `json:"ownerApp"`
	OwnerUID     int    `json:"ownerUid"`
	AppName      string `json:"appName,omitempty"`
	State        string `json:"state"` // "idle", "transferring", or "draining"
	RemainingSec int    `json:"remainingSec"`
	DestSubdir   string `json:"destSubdir"`
}

// DebugTransferInfo summarizes an active transfer without exposing other apps' private filenames.
type DebugTransferInfo struct {
	OwnerApp   string `json:"ownerApp"`
	Direction  string `json:"direction"`
	State      string `json:"state"`
	PeerAlias  string `json:"peerAlias,omitempty"`
	FilesDone  int    `json:"filesDone"`
	FilesTotal int    `json:"filesTotal"`
	Percent    int    `json:"percent"`
}

// DebugClientInfo summarizes one connected Unix socket client for Diagnostics.
type DebugClientInfo struct {
	AppID           string `json:"appId"`
	UID             int    `json:"uid"`
	PID             int    `json:"pid"`
	DiscoveryLeases int    `json:"discoveryLeases"`
	OwnsReceive     bool   `json:"ownsReceive"`
}

// DebugSnapshot is returned ONLY to the standalone localsend app (or root) via debug_status.
type DebugSnapshot struct {
	SharingActive     bool               `json:"sharingActive"`
	DebugLog          bool               `json:"debugLog"`
	LocalIP           string             `json:"localIp,omitempty"`
	Port              int                `json:"port"`
	PeerCount         int                `json:"peerCount"`
	DiscoveryLeaseCnt int                `json:"discoveryLeaseCount"`
	ReceiveLease      *DebugReceiveInfo  `json:"receiveLease,omitempty"`
	ActiveTransfer    *DebugTransferInfo `json:"activeTransfer,omitempty"`
	ConnectedClients  []DebugClientInfo  `json:"connectedClients"`
	AliasChangedBy    string             `json:"aliasChangedBy,omitempty"`
	AliasChangedAt    int64              `json:"aliasChangedAt,omitempty"`
}

// IPCFileSpec describes one file entry in a multi-file send_multiple_files request.
type IPCFileSpec struct {
	Path     string `json:"path"`
	Title    string `json:"title,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

const (
	maxSendBatchFiles = 64
	ipcReaderInitBuf  = 64 << 10
	ipcMaxRequestLine = 256 << 10
	aliasMaxPerMinute = 10
	aliasRateWindow   = time.Minute
)

// IPCRequest is one newline-delimited JSON command from an OAP app.
type IPCRequest struct {
	RID              string        `json:"rid,omitempty"`
	Op               string        `json:"op"`
	DurationSec      int           `json:"durationSec,omitempty"`
	IfIdle           bool          `json:"ifIdle,omitempty"`
	DestSubdir       string        `json:"destSubdir,omitempty"`
	AppName          string        `json:"appName,omitempty"`
	AcceptExtensions []string      `json:"acceptExtensions,omitempty"`
	MaxFileBytes     int64         `json:"maxFileBytes,omitempty"`
	MaxFiles         int           `json:"maxFiles,omitempty"`
	AllowAutoAccept  *bool         `json:"allowAutoAccept,omitempty"`
	TransferID       string        `json:"transferId,omitempty"`
	Accept           bool          `json:"accept,omitempty"`
	Trust            *bool         `json:"trust,omitempty"`
	PeerID           string        `json:"peerId,omitempty"`
	Path             string        `json:"path,omitempty"`
	Title            string        `json:"title,omitempty"`
	MimeType         string        `json:"mimeType,omitempty"`
	Files            []IPCFileSpec `json:"files,omitempty"`
	Fingerprint      string        `json:"fingerprint,omitempty"`
	Alias            *string       `json:"alias,omitempty"`
	AutoAccept       *bool         `json:"autoAcceptTrusted,omitempty"`
	DebugLog         *bool         `json:"debugLog,omitempty"`
}

// IPCResponse is one newline-delimited JSON reply or push event sent back to a client.
type IPCResponse struct {
	RID          string          `json:"rid,omitempty"`
	Type         string          `json:"type,omitempty"` // "reply", "state", "transfer_done", "receive_revoked"
	OK           bool            `json:"ok"`
	Status       int             `json:"status,omitempty"` // 403, 409, 400, 413, 429 on error
	Code         string          `json:"code,omitempty"`
	ErrorCode    string          `json:"errorCode,omitempty"`
	Error        string          `json:"error,omitempty"`
	Reason       string          `json:"reason,omitempty"`
	Version      string          `json:"version,omitempty"`
	APIVersion   int             `json:"apiVersion,omitempty"`
	Capabilities []string        `json:"capabilities,omitempty"`
	Seq          uint64          `json:"seq,omitempty"`
	TransferID   string          `json:"transferId,omitempty"`
	State        *DaemonState    `json:"state,omitempty"`
	Transfer     *ActiveTransfer `json:"transfer,omitempty"`
	Files        []DeliveredFile `json:"files,omitempty"`
	Debug        *DebugSnapshot  `json:"debug,omitempty"`
	LogText      string          `json:"logText,omitempty"`
}

// NewDaemon wires together identity, settings, storage, firewall, discovery, and protocol.
// Importantly, NO network port or nftables rule is opened at construction time.
func NewDaemon(iface string, port int, idleExitDur time.Duration, identity *Identity, settings *SettingsStore, storage *Storage, fw Firewall, resolver *PeerResolver, onIdleExit func()) *Daemon {
	d := &Daemon{
		iface:           iface,
		port:            port,
		actualPort:      port,
		idleExitDur:     idleExitDur,
		identity:        identity,
		settings:        settings,
		storage:         storage,
		firewall:        fw,
		resolver:        resolver,
		onIdleExit:      onIdleExit,
		discoveryLeases: map[string]discoveryLeaseEntry{},
		clients:         map[*ipcClient]struct{}{},
	}
	d.netCond = sync.NewCond(&d.mu)

	d.proto = NewProtocolEngine(identity, settings, storage, ProtocolHooks{
		ResolveReceivePolicy: func() *ReceivePolicy {
			d.mu.Lock()
			defer d.mu.Unlock()
			rl := d.receiveLease
			if rl == nil || rl.Draining || !time.Now().Before(rl.ExpiresAt) {
				return nil
			}
			exts := append([]string(nil), rl.AcceptExtensions...)
			return &ReceivePolicy{
				OwnerClientID:    rl.OwnerClientID,
				OwnerPeer:        rl.OwnerPeer,
				AppDataDir:       rl.AppDataDir,
				DestSubdir:       rl.DestSubdir,
				AcceptExtensions: exts,
				MaxFileBytes:     rl.MaxFileBytes,
				MaxFiles:         rl.MaxFiles,
				AllowAutoAccept:  rl.AllowAutoAccept,
			}
		},
		OnStateChange: func() {
			d.BroadcastState()
		},
		OnTransferActive: func(active bool, ownerClientID, direction string) {
			d.mu.Lock()
			d.transferActive = active
			if active {
				d.transferOwnerID = ownerClientID
				d.transferDir = direction
			} else {
				d.transferOwnerID = ""
				d.transferDir = ""
			}
			d.mu.Unlock()
			d.BroadcastState()
		},
		OnTransferDone: func(tr ActiveTransfer, delivered []DeliveredFile) {
			ev := IPCResponse{
				Type:      "transfer_done",
				OK:        tr.State == "done",
				Code:      tr.ErrorCode,
				ErrorCode: tr.ErrorCode,
				Error:     tr.Error,
				Transfer:  &tr,
				Files:     delivered,
			}
			// Strictly unicast transfer_done to the owning IPC client (never broadcast private transfer metadata).
			if tr.ownerClientID != "" {
				d.sendEventToClient(tr.ownerClientID, ev)
			} else {
				dlog.Warnf("dropping unowned transfer_done id=%s direction=%s", tr.TransferID, tr.Direction)
			}

			if tr.Direction == "in" {
				d.finalizeDrainingOrExpiredReceive(tr.ownerClientID)
			} else {
				d.maybeStopNetwork()
			}
			d.BroadcastState()
		},
	})

	d.discovery = NewDiscovery(iface, port, identity, settings, func() {
		d.BroadcastState()
	})
	d.proto.AttachDiscovery(d.discovery)
	return d
}

func isDebugAuthorized(peer PeerIdentity) bool {
	return peer.UID == 0 || peer.AppID == "localsend"
}

const (
	maxAllowedFileBytes int64 = DefaultMaxFileBytes * 8 // 4 GiB hard ceiling per file
)

func clampMaxFiles(n int) int {
	if n <= 0 || n > maxSendBatchFiles {
		return maxSendBatchFiles
	}
	return n
}

func clampMaxFileBytes(n int64) int64 {
	if n <= 0 {
		return DefaultMaxFileBytes
	}
	if n > maxAllowedFileBytes {
		return maxAllowedFileBytes
	}
	return n
}

func clampDurationSec(sec, defSec int) int {
	if sec <= 0 {
		sec = defSec
	}
	if sec < 15 {
		sec = 15
	}
	if sec > 600 {
		sec = 600
	}
	return sec
}

func sanitizeAppName(s string) string {
	return sanitizeDisplayLabel(s, 32)
}

func normalizeExtensions(exts []string) []string {
	if len(exts) == 0 {
		return nil
	}
	out := make([]string, 0, len(exts))
	seen := map[string]struct{}{}
	for _, raw := range exts {
		e := strings.ToLower(strings.TrimSpace(raw))
		if e == "" || e == "*" || e == ".*" {
			continue
		}
		if !strings.HasPrefix(e, ".") {
			e = "." + e
		}
		if _, dup := seen[e]; !dup {
			seen[e] = struct{}{}
			out = append(out, e)
		}
	}
	return out
}

func (d *Daemon) desiredDeviceModelLocked() string {
	if d.receiveLease != nil && !d.receiveLease.Draining && d.receiveLease.AppName != "" {
		return "BMW · " + d.receiveLease.AppName
	}
	return "BMW iDrive"
}

// ServeUnix accepts client connections on ln until ctx is cancelled.
func (d *Daemon) ServeUnix(ctx context.Context, ln *net.UnixListener) error {
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	d.resetIdleTimer()

	for {
		conn, err := ln.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go d.handleClient(conn)
	}
}

// Shutdown immediately stops any active session, removes all nft rules, and closes all clients.
func (d *Daemon) Shutdown() {
	d.mu.Lock()
	if d.stopped {
		d.mu.Unlock()
		return
	}
	d.stopped = true
	if d.idleTimer != nil {
		d.idleTimer.Stop()
		d.idleTimer = nil
	}
	stopReceiveLeaseTimers(d.receiveLease)
	d.receiveLease = nil
	for _, entry := range d.discoveryLeases {
		if entry.timer != nil {
			entry.timer.Stop()
		}
	}
	d.discoveryLeases = map[string]discoveryLeaseEntry{}
	clients := make([]*ipcClient, 0, len(d.clients))
	for c := range d.clients {
		clients = append(clients, c)
	}
	d.clients = map[*ipcClient]struct{}{}
	d.netCond.Broadcast()
	d.mu.Unlock()

	d.stopSession(true)
	for _, c := range clients {
		c.close()
	}
}

// SnapshotForClient builds a privacy-scoped state snapshot strictly tailored to client c.
func (d *Daemon) SnapshotForClient(c *ipcClient) DaemonState {
	cfg := d.settings.Snapshot()
	pend, tr := d.proto.SnapshotStatus()

	clientID := ""
	appID := ""
	if c != nil {
		clientID = c.id
		appID = c.peer.AppID
	}

	d.mu.Lock()
	active := d.sharingActive
	localIP := d.localIP
	actualPort := d.actualPort
	discovering := false
	if c != nil && len(c.leases) > 0 {
		discovering = true
	}
	receiveOwner := "none"
	receiving := false
	draining := false
	rem := 0
	if d.receiveLease != nil {
		if clientID != "" && d.receiveLease.OwnerClientID == clientID {
			receiveOwner = "self"
			draining = d.receiveLease.Draining
			receiving = !d.receiveLease.Draining
			if receiving {
				if secs := int(time.Until(d.receiveLease.ExpiresAt).Seconds() + 0.5); secs > 0 {
					rem = secs
				}
			}
		} else {
			receiveOwner = "other"
		}
	}
	d.mu.Unlock()

	var myPend *PendingIncoming
	if pend != nil && clientID != "" && pend.ownerClientID == clientID {
		myPend = pend
	}

	var myTr *ActiveTransfer
	busy := false
	if tr != nil {
		if clientID != "" && tr.ownerClientID == clientID {
			myTr = tr
		} else {
			busy = true
		}
	}

	peers := []PeerInfo{}
	if active {
		peers = d.discovery.PeersForApp(appID)
	}
	autoAcc, trusted := d.settings.AppSnapshot(appID)

	caps := append([]string(nil), daemonCapabilities...)
	return DaemonState{
		Version:           DaemonVersion,
		APIVersion:        DaemonAPIVersion,
		Capabilities:      caps,
		Seq:               d.stateSeq.Add(1),
		ProtocolVersion:   LocalSendProtocolVer,
		Alias:             cfg.Alias,
		Fingerprint:       d.identity.Fingerprint,
		Active:            active,
		Discovering:       discovering,
		Receiving:         receiving,
		Draining:          draining,
		ReceiveOwner:      receiveOwner,
		Busy:              busy,
		RemainingSec:      rem,
		AutoAcceptTrusted: autoAcc,
		DebugLog:          cfg.DebugLog,
		LocalIP:           localIP,
		Port:              actualPort,
		Peers:             peers,
		PendingIncoming:   myPend,
		ActiveTransfer:    myTr,
		Trusted:           trusted,
	}
}

// BroadcastState schedules a coalesced per-client state snapshot push for every subscribed client.
// Snapshots are constructed in each client's writeLoop right before transmission so bursts never
// drop the latest state or starve replies / transfer_done events.
func (d *Daemon) BroadcastState() {
	d.mu.Lock()
	for c := range d.clients {
		if c.subscribe {
			select {
			case c.stateNotify <- struct{}{}:
			default:
			}
		}
	}
	d.mu.Unlock()
}

func (d *Daemon) sendEventToClient(clientID string, ev IPCResponse) {
	raw, err := json.Marshal(ev)
	if err != nil {
		return
	}
	raw = append(raw, '\n')

	d.mu.Lock()
	var target *ipcClient
	for c := range d.clients {
		if c.id == clientID && c.subscribe {
			target = c
			break
		}
	}
	d.mu.Unlock()

	if target != nil {
		target.enqueueRaw(raw, ev.Type == "state")
	}
}

const (
	ipcWriteTimeout   = 2 * time.Second
	ipcEnqueueTimeout = 250 * time.Millisecond
)

func (c *ipcClient) enqueueRaw(raw []byte, droppable bool) {
	item := ipcOutbound{raw: raw}
	if droppable {
		select {
		case c.sendCh <- item:
		default:
		}
		return
	}
	select {
	case c.sendCh <- item:
		return
	case <-c.doneCh:
		return
	default:
	}
	timer := time.NewTimer(ipcEnqueueTimeout)
	defer timer.Stop()
	select {
	case c.sendCh <- item:
	case <-c.doneCh:
	case <-timer.C:
		dlog.Warnf("ipc client %s (%s) send queue stalled; closing connection", c.id, c.peer.AppID)
		c.close()
	}
}

func (c *ipcClient) writeJSON(resp IPCResponse) {
	raw, err := json.Marshal(resp)
	if err != nil {
		return
	}
	c.enqueueRaw(append(raw, '\n'), false)
}

func (c *ipcClient) writeJSONAndFlush(resp IPCResponse, timeout time.Duration) {
	raw, err := json.Marshal(resp)
	if err != nil {
		return
	}
	done := make(chan struct{})
	item := ipcOutbound{raw: append(raw, '\n'), done: done}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case c.sendCh <- item:
	case <-c.doneCh:
		return
	case <-timer.C:
		return
	}
	select {
	case <-done:
	case <-c.doneCh:
	case <-timer.C:
	}
}

func (c *ipcClient) writeRaw(raw []byte) error {
	_ = c.conn.SetWriteDeadline(time.Now().Add(ipcWriteTimeout))
	_, err := c.conn.Write(raw)
	return err
}

func (c *ipcClient) writeLoop() {
	defer c.close()
	for {
		// Prioritize replies, transfer_done, and receive_revoked over coalesced state pushes.
		select {
		case <-c.doneCh:
			return
		case item := <-c.sendCh:
			err := c.writeRaw(item.raw)
			if item.done != nil {
				close(item.done)
			}
			if err != nil {
				return
			}
			continue
		default:
		}

		select {
		case <-c.doneCh:
			return
		case item := <-c.sendCh:
			err := c.writeRaw(item.raw)
			if item.done != nil {
				close(item.done)
			}
			if err != nil {
				return
			}
		case <-c.stateNotify:
			st := c.daemon.SnapshotForClient(c)
			ev := IPCResponse{Type: "state", OK: true, Seq: st.Seq, State: &st}
			raw, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			if err := c.writeRaw(append(raw, '\n')); err != nil {
				return
			}
		}
	}
}

func (c *ipcClient) close() {
	c.closeOnce.Do(func() {
		close(c.doneCh)
		_ = c.conn.Close()
	})
}

func (d *Daemon) handleClient(conn *net.UnixConn) {
	peer, err := d.resolver.Identify(conn)
	if err != nil {
		dlog.Warnf("ipc rejected unidentified peer: %v", err)
		_ = conn.Close()
		return
	}
	d.ServeConn(conn, peer)
}

// ServeConn handles one NDJSON IPC stream (used by both Unix sockets and in-memory tests).
func (d *Daemon) ServeConn(conn net.Conn, peer PeerIdentity) {
	if peer.UID < 0 || strings.TrimSpace(peer.AppID) == "" || peer.AppID == "unknown" {
		dlog.Warnf("ipc rejected unidentified peer uid=%d app=%q", peer.UID, peer.AppID)
		_ = conn.Close()
		return
	}
	client := &ipcClient{
		id:          "cli_" + randomID(6),
		daemon:      d,
		conn:        conn,
		peer:        peer,
		connectedAt: time.Now().UnixMilli(),
		sendCh:      make(chan ipcOutbound, 32),
		stateNotify: make(chan struct{}, 1),
		doneCh:      make(chan struct{}),
		leases:      map[string]struct{}{},
		subscribe:   true,
	}
	go client.writeLoop()

	d.mu.Lock()
	d.clients[client] = struct{}{}
	if d.idleTimer != nil {
		d.idleTimer.Stop()
		d.idleTimer = nil
	}
	d.mu.Unlock()
	dlog.Infof("ipc connect client=%s app=%s uid=%d pid=%d", client.id, peer.AppID, peer.UID, peer.PID)

	defer func() {
		dlog.Infof("ipc disconnect client=%s app=%s", client.id, peer.AppID)
		client.close()
		d.onClientDisconnect(client)
		d.resetIdleTimer()
	}()

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, ipcReaderInitBuf), ipcMaxRequestLine)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req IPCRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			client.writeJSON(IPCResponse{Type: "reply", OK: false, Status: 400, Code: "invalid_request", Error: "invalid json request"})
			continue
		}
		t0 := time.Now()
		resp := d.dispatch(client, req)
		resp.RID = req.RID
		resp.Type = "reply"
		if !resp.OK {
			dlog.Warnf("ipc op=%s app=%s status=%d err=%q dur=%s", req.Op, client.peer.AppID, resp.Status, resp.Error, time.Since(t0).Round(time.Millisecond))
		} else if req.Op != "ping" && req.Op != "state" {
			dlog.Debugf("ipc op=%s app=%s ok=true dur=%s", req.Op, client.peer.AppID, time.Since(t0).Round(time.Millisecond))
		}
		client.writeJSON(resp)
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			dlog.Warnf("ipc request too large client=%s app=%s", client.id, client.peer.AppID)
			client.writeJSONAndFlush(IPCResponse{
				Type:   "reply",
				OK:     false,
				Status: 413,
				Code:   "request_too_large",
				Error:  "request exceeds maximum line size",
			}, 500*time.Millisecond)
		} else {
			dlog.Debugf("ipc read error client=%s app=%s: %v", client.id, client.peer.AppID, err)
		}
	}
}

func (d *Daemon) dispatch(c *ipcClient, req IPCRequest) IPCResponse {
	switch req.Op {
	case "ping":
		st := d.SnapshotForClient(c)
		return IPCResponse{
			OK:           true,
			Version:      DaemonVersion,
			APIVersion:   DaemonAPIVersion,
			Capabilities: append([]string(nil), daemonCapabilities...),
			Seq:          st.Seq,
			State:        &st,
		}

	case "state":
		st := d.SnapshotForClient(c)
		return IPCResponse{OK: true, Seq: st.Seq, State: &st}

	case "start_discovery":
		dur := time.Duration(clampDurationSec(req.DurationSec, DefaultDiscoverySec)) * time.Second
		if err := d.acquireDiscoveryLease(c, "disc_"+c.id, dur); err != nil {
			return IPCResponse{OK: false, Status: 503, Code: "network_unavailable", Error: err.Error()}
		}
		st := d.SnapshotForClient(c)
		return IPCResponse{OK: true, Seq: st.Seq, State: &st}

	case "stop_discovery":
		d.releaseDiscoveryLease(c, "disc_"+c.id)
		st := d.SnapshotForClient(c)
		return IPCResponse{OK: true, Seq: st.Seq, State: &st}

	case "refresh_peers":
		d.mu.Lock()
		active := d.sharingActive
		d.mu.Unlock()
		if !active {
			return IPCResponse{OK: false, Status: 400, Code: "invalid_request", Error: "Start discovery or receiving first to search for nearby devices"}
		}
		go d.discovery.TriggerRefresh()
		st := d.SnapshotForClient(c)
		return IPCResponse{OK: true, Seq: st.Seq, State: &st}

	case "start_receive":
		return d.handleStartReceive(c, req)

	case "stop_receive":
		return d.handleStopReceive(c, req.IfIdle)

	case "respond_incoming":
		if status, err := d.proto.RespondIncoming(c.id, req.TransferID, req.Accept, req.Trust); err != nil {
			code := "invalid_request"
			if status == 403 {
				code = "forbidden"
			} else if status == 409 {
				code = "busy"
			} else if strings.Contains(strings.ToLower(err.Error()), "expired") {
				code = "transfer_expired"
			}
			return IPCResponse{OK: false, Status: status, Code: code, Error: err.Error()}
		}
		st := d.SnapshotForClient(c)
		return IPCResponse{OK: true, Seq: st.Seq, State: &st}

	case "cancel_transfer":
		if status, err := d.proto.CancelTransferForClient(c.id); err != nil {
			code := "internal"
			if status == 403 {
				code = "forbidden"
			}
			return IPCResponse{OK: false, Status: status, Code: code, Error: err.Error()}
		}
		st := d.SnapshotForClient(c)
		return IPCResponse{OK: true, Seq: st.Seq, State: &st}

	case "send_file":
		if strings.TrimSpace(req.PeerID) == "" {
			return IPCResponse{OK: false, Status: 400, Code: "invalid_request", Error: "missing peerId"}
		}
		f, realPath, info, err := d.resolver.OpenReadableFile(c.peer, req.Path, true)
		if err != nil {
			return IPCResponse{OK: false, Status: 403, Code: "forbidden", Error: err.Error()}
		}
		name := filepath.Base(realPath)
		if strings.TrimSpace(req.Title) != "" {
			name = sanitizeFileName(req.Title)
		}
		return d.handleSend(c, strings.TrimSpace(req.PeerID), []SendSpec{{
			Path:     realPath,
			File:     f,
			Size:     info.Size(),
			ModTime:  info.ModTime(),
			FileName: name,
			MimeType: req.MimeType,
		}})

	case "send_multiple_files":
		if strings.TrimSpace(req.PeerID) == "" {
			return IPCResponse{OK: false, Status: 400, Code: "invalid_request", Error: "missing peerId"}
		}
		if len(req.Files) == 0 {
			return IPCResponse{OK: false, Status: 400, Code: "invalid_request", Error: "no files selected"}
		}
		if len(req.Files) > maxSendBatchFiles {
			return IPCResponse{OK: false, Status: 400, Code: "invalid_request", Error: fmt.Sprintf("too many files in one transfer (max %d)", maxSendBatchFiles)}
		}
		specs := make([]SendSpec, 0, len(req.Files))
		seen := make(map[string]struct{}, len(req.Files))
		for _, item := range req.Files {
			f, realPath, info, err := d.resolver.OpenReadableFile(c.peer, item.Path, true)
			if err != nil {
				closeSendSpecs(specs)
				return IPCResponse{OK: false, Status: 403, Code: "forbidden", Error: err.Error()}
			}
			if _, dup := seen[realPath]; dup {
				_ = f.Close()
				continue
			}
			seen[realPath] = struct{}{}
			name := filepath.Base(realPath)
			if strings.TrimSpace(item.Title) != "" {
				name = sanitizeFileName(item.Title)
			}
			specs = append(specs, SendSpec{
				Path:     realPath,
				File:     f,
				Size:     info.Size(),
				ModTime:  info.ModTime(),
				FileName: name,
				MimeType: item.MimeType,
			})
		}
		if len(specs) == 0 {
			return IPCResponse{OK: false, Status: 400, Code: "invalid_request", Error: "no files selected"}
		}
		return d.handleSend(c, strings.TrimSpace(req.PeerID), specs)

	case "set_alias":
		if req.Alias == nil {
			return IPCResponse{OK: false, Status: 400, Code: "invalid_request", Error: "missing alias"}
		}
		candidate := sanitizeAlias(*req.Alias)
		if candidate == d.settings.Snapshot().Alias {
			st := d.SnapshotForClient(c)
			return IPCResponse{OK: true, Seq: st.Seq, State: &st}
		}
		if !c.allowAliasMutation(time.Now()) {
			return IPCResponse{OK: false, Status: 429, Code: "rate_limited", Error: "too many alias changes; please wait"}
		}
		updatedAlias, changed, err := d.settings.SetAlias(*req.Alias)
		if err != nil {
			return IPCResponse{OK: false, Status: 500, Code: "internal", Error: err.Error()}
		}
		if changed {
			d.recordAliasChange(c.peer.AppID, updatedAlias)
			d.applyUpdatedAlias(updatedAlias)
		}
		st := d.SnapshotForClient(c)
		return IPCResponse{OK: true, Seq: st.Seq, State: &st}

	case "new_random_name":
		if !c.allowAliasMutation(time.Now()) {
			return IPCResponse{OK: false, Status: 429, Code: "rate_limited", Error: "too many alias changes; please wait"}
		}
		updatedAlias, err := d.settings.RegenerateAlias()
		if err != nil {
			return IPCResponse{OK: false, Status: 500, Code: "internal", Error: err.Error()}
		}
		d.recordAliasChange(c.peer.AppID, updatedAlias)
		d.applyUpdatedAlias(updatedAlias)
		st := d.SnapshotForClient(c)
		return IPCResponse{OK: true, Seq: st.Seq, State: &st}

	case "set_auto_accept":
		if req.AutoAccept == nil {
			return IPCResponse{OK: false, Status: 400, Code: "invalid_request", Error: "missing autoAcceptTrusted"}
		}
		if err := d.settings.SetAppAutoAccept(c.peer.AppID, *req.AutoAccept); err != nil {
			return IPCResponse{OK: false, Status: 500, Code: "internal", Error: err.Error()}
		}
		d.BroadcastState()
		st := d.SnapshotForClient(c)
		return IPCResponse{OK: true, Seq: st.Seq, State: &st}

	case "forget_trusted":
		if err := d.settings.ForgetDeviceForApp(c.peer.AppID, req.Fingerprint); err != nil {
			return IPCResponse{OK: false, Status: 500, Code: "internal", Error: err.Error()}
		}
		d.BroadcastState()
		st := d.SnapshotForClient(c)
		return IPCResponse{OK: true, Seq: st.Seq, State: &st}

	case "debug_status":
		if !isDebugAuthorized(c.peer) {
			return IPCResponse{OK: false, Status: 403, Code: "forbidden", Error: "Diagnostics access is restricted to MGU LocalSend"}
		}
		dbg := d.buildDebugSnapshot()
		return IPCResponse{OK: true, Debug: &dbg}

	case "debug_force_reset":
		if !isDebugAuthorized(c.peer) {
			return IPCResponse{OK: false, Status: 403, Code: "forbidden", Error: "Diagnostics access is restricted to MGU LocalSend"}
		}
		dlog.Warnf("debug_force_reset invoked by app=%s uid=%d", c.peer.AppID, c.peer.UID)
		d.forceResetAllSessions(c.id)
		dbg := d.buildDebugSnapshot()
		st := d.SnapshotForClient(c)
		return IPCResponse{OK: true, Seq: st.Seq, Debug: &dbg, State: &st}

	case "set_debug_log":
		if !isDebugAuthorized(c.peer) {
			return IPCResponse{OK: false, Status: 403, Code: "forbidden", Error: "Diagnostics access is restricted to MGU LocalSend"}
		}
		if req.DebugLog == nil {
			return IPCResponse{OK: false, Status: 400, Code: "invalid_request", Error: "missing debugLog"}
		}
		if err := d.settings.SetDebugLog(*req.DebugLog); err != nil {
			return IPCResponse{OK: false, Status: 500, Code: "internal", Error: err.Error()}
		}
		dlog.SetVerbose(*req.DebugLog)
		dlog.Infof("diagnostic logging set to %v by app=%s", *req.DebugLog, c.peer.AppID)
		d.BroadcastState()
		dbg := d.buildDebugSnapshot()
		st := d.SnapshotForClient(c)
		return IPCResponse{OK: true, Seq: st.Seq, Debug: &dbg, State: &st}

	case "debug_get_log":
		if !isDebugAuthorized(c.peer) {
			return IPCResponse{OK: false, Status: 403, Code: "forbidden", Error: "Diagnostics access is restricted to MGU LocalSend"}
		}
		return IPCResponse{OK: true, LogText: dlog.ReadTail(daemonLogDefaultTailB)}

	default:
		return IPCResponse{OK: false, Status: 400, Code: "unknown_op", Error: "unknown operation: " + req.Op}
	}
}

func (c *ipcClient) allowAliasMutation(now time.Time) bool {
	cutoff := now.Add(-aliasRateWindow)
	kept := c.aliasTimes[:0]
	for _, ts := range c.aliasTimes {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	c.aliasTimes = kept
	if len(c.aliasTimes) >= aliasMaxPerMinute {
		return false
	}
	c.aliasTimes = append(c.aliasTimes, now)
	return true
}

func (d *Daemon) recordAliasChange(appID, alias string) {
	nowMs := time.Now().UnixMilli()
	d.mu.Lock()
	d.aliasChangedBy = appID
	d.aliasChangedAt = nowMs
	d.mu.Unlock()
	dlog.Infof("alias changed by app=%s alias=%q", appID, alias)
}

func (d *Daemon) applyUpdatedAlias(alias string) {
	d.proto.UpdateAlias(alias)
	d.mu.Lock()
	active := d.sharingActive
	d.mu.Unlock()
	if active {
		go d.discovery.TriggerRefresh()
	}
	d.BroadcastState()
}

func (d *Daemon) handleStartReceive(c *ipcClient, req IPCRequest) IPCResponse {
	// Block preemption while another client has an active transfer or an unanswered incoming prompt (409).
	pend, activeTr := d.proto.SnapshotStatus()
	if (activeTr != nil && activeTr.ownerClientID != c.id) || (pend != nil && pend.ownerClientID != c.id) {
		return IPCResponse{OK: false, Status: 409, Code: "busy", Error: "Another transfer is currently in progress"}
	}

	appDataDir, cleanSub, err := d.resolver.ValidateReceiveDir(c.peer, req.DestSubdir)
	if err != nil {
		return IPCResponse{OK: false, Status: 403, Code: "forbidden", Error: err.Error()}
	}

	dur := time.Duration(clampDurationSec(req.DurationSec, DefaultReceiveSec)) * time.Second
	allowAuto := true
	if req.AllowAutoAccept != nil {
		allowAuto = *req.AllowAutoAccept
	}
	appName := sanitizeAppName(req.AppName)
	exts := normalizeExtensions(req.AcceptExtensions)
	leaseID := "rcv_" + randomID(6)

	if err := d.ensureNetworkUpPinned(); err != nil {
		return IPCResponse{OK: false, Status: 503, Code: "network_unavailable", Error: err.Error()}
	}

	d.mu.Lock()
	// Check atomically under d.mu whether another client currently has an active transfer.
	if d.stopped {
		d.netPinCount--
		d.mu.Unlock()
		d.maybeStopNetwork()
		return IPCResponse{OK: false, Status: 503, Code: "network_unavailable", Error: "daemon is shutting down"}
	}
	if (d.transferActive && d.transferOwnerID != c.id) || d.proto.HasPendingForOther(c.id) {
		d.netPinCount--
		d.mu.Unlock()
		d.maybeStopNetwork()
		return IPCResponse{OK: false, Status: 409, Code: "busy", Error: "Another transfer is currently in progress"}
	}

	revokedClientID := ""
	if d.receiveLease != nil {
		stopReceiveLeaseTimers(d.receiveLease)
		if d.receiveLease.OwnerClientID != c.id {
			revokedClientID = d.receiveLease.OwnerClientID
		}
	}

	lease := &ReceiveLease{
		LeaseID:          leaseID,
		OwnerClientID:    c.id,
		OwnerPeer:        c.peer,
		AppName:          appName,
		AppDataDir:       appDataDir,
		DestSubdir:       cleanSub,
		AcceptExtensions: exts,
		MaxFileBytes:     clampMaxFileBytes(req.MaxFileBytes),
		MaxFiles:         clampMaxFiles(req.MaxFiles),
		AllowAutoAccept:  allowAuto,
		ExpiresAt:        time.Now().Add(dur),
		Draining:         false,
	}
	lease.timer = time.AfterFunc(dur, func() {
		d.onReceiveLeaseExpired(leaseID)
	})
	d.receiveLease = lease
	d.netPinCount--
	deviceModel := d.desiredDeviceModelLocked()
	d.mu.Unlock()

	dlog.Infof("receive lease started app=%s dest=%s dur=%s preempted=%v", c.peer.AppID, cleanSub, dur, revokedClientID != "")
	if revokedClientID != "" {
		d.proto.AbortPendingForOwner(revokedClientID)
		d.sendEventToClient(revokedClientID, IPCResponse{
			Type:   "receive_revoked",
			OK:     true,
			Reason: "preempted",
		})
	}
	d.proto.UpdateDeviceModel(deviceModel)
	d.discovery.SetDeviceModel(deviceModel)
	d.BroadcastState()

	st := d.SnapshotForClient(c)
	return IPCResponse{OK: true, Seq: st.Seq, State: &st}
}

func (d *Daemon) armDrainFallbackLocked(rl *ReceiveLease) {
	if rl == nil {
		return
	}
	if rl.drainTimer != nil {
		rl.drainTimer.Stop()
	}
	grace := d.drainFallbackGrace
	if grace <= 0 {
		grace = 10 * time.Second
	}
	wait := d.proto.InboundStallTimeout() + grace
	leaseID := rl.LeaseID
	rl.drainTimer = time.AfterFunc(wait, func() {
		d.onDrainingLeaseFallbackExpired(leaseID)
	})
}

func (d *Daemon) onDrainingLeaseFallbackExpired(leaseID string) {
	d.mu.Lock()
	rl := d.receiveLease
	if rl == nil || rl.LeaseID != leaseID || !rl.Draining {
		d.mu.Unlock()
		return
	}
	ownerID := rl.OwnerClientID
	stopReceiveLeaseTimers(rl)
	d.receiveLease = nil
	deviceModel := d.desiredDeviceModelLocked()
	d.mu.Unlock()

	dlog.Warnf("draining receive lease %s fallback expired; releasing lease", leaseID)
	d.proto.AbortClientTransfers(ownerID)
	d.proto.UpdateDeviceModel(deviceModel)
	d.discovery.SetDeviceModel(deviceModel)
	d.maybeStopNetwork()
	d.BroadcastState()
}

func (d *Daemon) handleStopReceive(c *ipcClient, ifIdle bool) IPCResponse {
	d.mu.Lock()
	if d.receiveLease == nil || d.receiveLease.OwnerClientID != c.id {
		d.mu.Unlock()
		st := d.SnapshotForClient(c)
		return IPCResponse{OK: true, State: &st}
	}
	if d.receiveLease.timer != nil {
		d.receiveLease.timer.Stop()
		d.receiveLease.timer = nil
	}
	hasOwnInbound := d.transferActive && d.transferDir == "in" && d.transferOwnerID == c.id
	if ifIdle && hasOwnInbound {
		d.receiveLease.Draining = true
		d.armDrainFallbackLocked(d.receiveLease)
		deviceModel := d.desiredDeviceModelLocked()
		d.mu.Unlock()

		d.proto.AbortPendingForOwner(c.id)
		d.proto.UpdateDeviceModel(deviceModel)
		d.discovery.SetDeviceModel(deviceModel)
		d.BroadcastState()
		st := d.SnapshotForClient(c)
		return IPCResponse{OK: true, State: &st}
	}

	stopReceiveLeaseTimers(d.receiveLease)
	d.receiveLease = nil
	deviceModel := d.desiredDeviceModelLocked()
	d.mu.Unlock()

	d.proto.AbortClientTransfers(c.id)
	d.proto.UpdateDeviceModel(deviceModel)
	d.discovery.SetDeviceModel(deviceModel)
	d.maybeStopNetwork()
	d.BroadcastState()

	st := d.SnapshotForClient(c)
	return IPCResponse{OK: true, Seq: st.Seq, State: &st}
}

func (d *Daemon) onReceiveLeaseExpired(leaseID string) {
	d.mu.Lock()
	rl := d.receiveLease
	if rl == nil || rl.LeaseID != leaseID {
		d.mu.Unlock()
		return
	}
	ownerID := rl.OwnerClientID
	if d.transferActive && d.transferDir == "in" && d.transferOwnerID == ownerID {
		// Active inbound bytes moving -> drain cleanly until transfer finishes (with fallback timer).
		rl.Draining = true
		d.armDrainFallbackLocked(rl)
		deviceModel := d.desiredDeviceModelLocked()
		d.mu.Unlock()
		d.proto.UpdateDeviceModel(deviceModel)
		d.discovery.SetDeviceModel(deviceModel)
		d.BroadcastState()
		return
	}
	stopReceiveLeaseTimers(rl)
	d.receiveLease = nil
	deviceModel := d.desiredDeviceModelLocked()
	d.mu.Unlock()

	d.proto.AbortPendingForOwner(ownerID)
	d.proto.UpdateDeviceModel(deviceModel)
	d.discovery.SetDeviceModel(deviceModel)
	d.maybeStopNetwork()
	d.BroadcastState()
}

func (d *Daemon) finalizeDrainingOrExpiredReceive(ownerClientID string) {
	d.mu.Lock()
	rl := d.receiveLease
	if rl == nil || rl.OwnerClientID != ownerClientID || (!rl.Draining && time.Now().Before(rl.ExpiresAt)) {
		d.mu.Unlock()
		time.AfterFunc(100*time.Millisecond, d.maybeStopNetwork)
		return
	}
	stopReceiveLeaseTimers(rl)
	d.receiveLease = nil
	deviceModel := d.desiredDeviceModelLocked()
	d.mu.Unlock()

	d.proto.UpdateDeviceModel(deviceModel)
	d.discovery.SetDeviceModel(deviceModel)
	// Allow the final /upload HTTP 200 OK response to flush before tearing down firewall/server.
	time.AfterFunc(100*time.Millisecond, d.maybeStopNetwork)
}

func (d *Daemon) handleSend(c *ipcClient, peerID string, specs []SendSpec) IPCResponse {
	handedOff := false
	defer func() {
		if !handedOff {
			closeSendSpecs(specs)
		}
	}()

	if strings.TrimSpace(peerID) == "" {
		return IPCResponse{OK: false, Status: 400, Code: "invalid_request", Error: "missing peerId"}
	}
	if _, activeTr := d.proto.SnapshotStatus(); activeTr != nil {
		return IPCResponse{OK: false, Status: 409, Code: "busy", Error: "Another transfer is currently in progress"}
	}

	var sendLeaseID string
	d.mu.Lock()
	wasActive := d.sharingActive
	d.mu.Unlock()

	if !wasActive {
		sendLeaseID = "send_" + randomID(4)
		leaseDur := 90 * time.Second
		if len(specs) > 1 {
			leaseDur = 600 * time.Second
		}
		if err := d.acquireDiscoveryLease(c, sendLeaseID, leaseDur); err != nil {
			return IPCResponse{OK: false, Status: 503, Code: "network_unavailable", Error: err.Error()}
		}
		waitCtx, waitCancel := context.WithTimeout(context.Background(), 3*time.Second)
		if c != nil {
			go func() {
				select {
				case <-c.doneCh:
					waitCancel()
				case <-waitCtx.Done():
				}
			}()
		}
		_, _ = d.discovery.WaitForPeer(waitCtx, peerID)
		waitCancel()
	}

	peer, ok := d.discovery.GetPeer(peerID)
	if !ok {
		if sendLeaseID != "" {
			d.releaseDiscoveryLease(c, sendLeaseID)
		}
		return IPCResponse{OK: false, Status: 404, Code: "peer_unavailable", Error: "Device is no longer available"}
	}
	if !strings.EqualFold(peer.Protocol, "https") {
		if sendLeaseID != "" {
			d.releaseDiscoveryLease(c, sendLeaseID)
		}
		return IPCResponse{OK: false, Status: 403, Code: "insecure_peer", Error: "Encryption must be enabled on the receiving device"}
	}

	armedCh := make(chan armResult, 1)
	ownerID := ""
	ownerApp := ""
	if c != nil {
		ownerID = c.id
		ownerApp = c.peer.AppID
	}
	handedOff = true
	go func() {
		defer func() {
			if sendLeaseID != "" {
				d.releaseDiscoveryLease(c, sendLeaseID)
			}
		}()
		_, _ = d.proto.sendFilesInternal(context.Background(), peer, specs, ownerID, ownerApp, armedCh)
	}()

	res := <-armedCh
	if res.err != nil {
		code := res.code
		if code == "" {
			code = "internal"
		}
		return IPCResponse{OK: false, Status: res.status, Code: code, Error: res.err.Error()}
	}

	st := d.SnapshotForClient(c)
	return IPCResponse{OK: true, Seq: st.Seq, TransferID: res.transferID, State: &st}
}

// --- Strictly On-Demand Discovery & Receive Session Lifecycle ---

func (d *Daemon) acquireDiscoveryLease(c *ipcClient, leaseID string, maxDur time.Duration) error {
	if err := d.ensureNetworkUpPinned(); err != nil {
		return err
	}
	d.mu.Lock()
	if d.stopped {
		d.netPinCount--
		d.mu.Unlock()
		d.maybeStopNetwork()
		return fmt.Errorf("daemon is shutting down")
	}
	if prev, ok := d.discoveryLeases[leaseID]; ok && prev.timer != nil {
		prev.timer.Stop()
	}
	d.nextLeaseGen++
	gen := d.nextLeaseGen
	d.discoveryLeases[leaseID] = discoveryLeaseEntry{
		gen: gen,
		timer: time.AfterFunc(maxDur, func() {
			d.expireDiscoveryLease(c, leaseID, gen)
		}),
	}
	if c != nil {
		c.leases[leaseID] = struct{}{}
	}
	d.netPinCount--
	d.mu.Unlock()

	d.BroadcastState()
	return nil
}

func (d *Daemon) expireDiscoveryLease(c *ipcClient, leaseID string, gen uint64) {
	d.mu.Lock()
	cur, ok := d.discoveryLeases[leaseID]
	if !ok || cur.gen != gen {
		d.mu.Unlock()
		return
	}
	delete(d.discoveryLeases, leaseID)
	if c != nil {
		delete(c.leases, leaseID)
	}
	d.mu.Unlock()

	d.maybeStopNetwork()
	d.BroadcastState()
}

func (d *Daemon) releaseDiscoveryLease(c *ipcClient, leaseID string) {
	d.mu.Lock()
	if cur, ok := d.discoveryLeases[leaseID]; ok && cur.timer != nil {
		cur.timer.Stop()
	}
	delete(d.discoveryLeases, leaseID)
	if c != nil {
		delete(c.leases, leaseID)
	}
	d.mu.Unlock()

	d.maybeStopNetwork()
	d.BroadcastState()
}

func (d *Daemon) onClientDisconnect(c *ipcClient) {
	d.mu.Lock()
	delete(d.clients, c)
	for id := range c.leases {
		if cur, ok := d.discoveryLeases[id]; ok && cur.timer != nil {
			cur.timer.Stop()
		}
		delete(d.discoveryLeases, id)
	}
	c.leases = map[string]struct{}{}

	ownedReceive := false
	if d.receiveLease != nil && d.receiveLease.OwnerClientID == c.id {
		stopReceiveLeaseTimers(d.receiveLease)
		d.receiveLease = nil
		ownedReceive = true
	}
	deviceModel := d.desiredDeviceModelLocked()
	d.mu.Unlock()

	d.proto.AbortClientTransfers(c.id)
	if ownedReceive {
		d.proto.UpdateDeviceModel(deviceModel)
		d.discovery.SetDeviceModel(deviceModel)
	}
	d.maybeStopNetwork()
	d.BroadcastState()
}

func (d *Daemon) maybeStopNetwork() {
	d.mu.Lock()
	shouldStop := !d.stopped && d.netState == netUp && d.receiveLease == nil && len(d.discoveryLeases) == 0 && !d.transferActive && d.netPinCount == 0
	d.mu.Unlock()
	if shouldStop {
		d.stopSession(false)
	}
}

func (d *Daemon) buildDebugSnapshot() DebugSnapshot {
	_, tr := d.proto.SnapshotStatus()

	d.mu.Lock()
	active := d.sharingActive
	localIP := d.localIP
	port := d.actualPort
	discCount := len(d.discoveryLeases)

	var rcvInfo *DebugReceiveInfo
	rcvOwnerID := ""
	if rl := d.receiveLease; rl != nil {
		rcvOwnerID = rl.OwnerClientID
		state := "idle"
		if tr != nil && tr.Direction == "in" && tr.ownerClientID == rl.OwnerClientID {
			if rl.Draining {
				state = "draining"
			} else {
				state = "transferring"
			}
		} else if rl.Draining {
			state = "draining"
		}
		rem := 0
		if !rl.Draining {
			if secs := int(time.Until(rl.ExpiresAt).Seconds() + 0.5); secs > 0 {
				rem = secs
			}
		}
		rcvInfo = &DebugReceiveInfo{
			OwnerApp:     rl.OwnerPeer.AppID,
			OwnerUID:     rl.OwnerPeer.UID,
			AppName:      rl.AppName,
			State:        state,
			RemainingSec: rem,
			DestSubdir:   rl.DestSubdir,
		}
	}

	clients := make([]DebugClientInfo, 0, len(d.clients))
	for cl := range d.clients {
		clients = append(clients, DebugClientInfo{
			AppID:           cl.peer.AppID,
			UID:             cl.peer.UID,
			PID:             cl.peer.PID,
			DiscoveryLeases: len(cl.leases),
			OwnsReceive:     rcvOwnerID != "" && cl.id == rcvOwnerID,
		})
	}
	aliasChangedBy := d.aliasChangedBy
	aliasChangedAt := d.aliasChangedAt
	d.mu.Unlock()

	sort.Slice(clients, func(i, j int) bool {
		if clients[i].AppID != clients[j].AppID {
			return clients[i].AppID < clients[j].AppID
		}
		return clients[i].PID < clients[j].PID
	})

	var trInfo *DebugTransferInfo
	if tr != nil {
		trInfo = &DebugTransferInfo{
			OwnerApp:   tr.ownerApp,
			Direction:  tr.Direction,
			State:      tr.State,
			PeerAlias:  tr.PeerAlias,
			FilesDone:  tr.FilesDone,
			FilesTotal: tr.FilesTotal,
			Percent:    tr.Percent,
		}
	}

	peerCount := 0
	if active {
		peerCount = len(d.discovery.Peers())
	}

	return DebugSnapshot{
		SharingActive:     active,
		DebugLog:          d.settings.Snapshot().DebugLog,
		LocalIP:           localIP,
		Port:              port,
		PeerCount:         peerCount,
		DiscoveryLeaseCnt: discCount,
		ReceiveLease:      rcvInfo,
		ActiveTransfer:    trInfo,
		ConnectedClients:  clients,
		AliasChangedBy:    aliasChangedBy,
		AliasChangedAt:    aliasChangedAt,
	}
}

func (d *Daemon) forceResetAllSessions(callerClientID string) {
	d.mu.Lock()
	revokedID := ""
	if d.receiveLease != nil {
		stopReceiveLeaseTimers(d.receiveLease)
		if d.receiveLease.OwnerClientID != callerClientID {
			revokedID = d.receiveLease.OwnerClientID
		}
		d.receiveLease = nil
	}
	for _, entry := range d.discoveryLeases {
		if entry.timer != nil {
			entry.timer.Stop()
		}
	}
	d.discoveryLeases = map[string]discoveryLeaseEntry{}
	for cl := range d.clients {
		cl.leases = map[string]struct{}{}
	}
	d.mu.Unlock()

	if revokedID != "" {
		d.sendEventToClient(revokedID, IPCResponse{
			Type:   "receive_revoked",
			OK:     true,
			Reason: "reset",
		})
	}
	d.proto.UpdateDeviceModel("BMW iDrive")
	d.discovery.SetDeviceModel("BMW iDrive")
	d.stopSession(true)
}

// ensureNetworkUpPinned brings the LocalSend network stack up outside d.mu using singleflight
// coordination, and leaves d.netPinCount incremented by 1 on success so maybeStopNetwork cannot
// tear down the network before the caller installs its lease under d.mu.
func (d *Daemon) ensureNetworkUpPinned() error {
	d.mu.Lock()
	for {
		if d.stopped {
			d.mu.Unlock()
			return fmt.Errorf("daemon is shutting down")
		}
		switch d.netState {
		case netUp:
			d.netPinCount++
			d.mu.Unlock()
			return nil
		case netStarting:
			gen := d.netStartGen
			d.netCond.Wait()
			if d.netStartGen == gen && d.netState == netDown && d.netErr != nil {
				err := d.netErr
				d.mu.Unlock()
				return err
			}
		case netStopping:
			d.netCond.Wait()
		case netDown:
			d.netState = netStarting
			d.netStartGen++
			d.netErr = nil
			iface := d.iface
			port := d.port
			listenFn := d.listenTCPFn
			d.mu.Unlock()

			localIP, actualPort, err := d.startNetworkStack(iface, port, listenFn)

			d.mu.Lock()
			if err != nil {
				d.netState = netDown
				d.sharingActive = false
				d.netErr = err
				d.netCond.Broadcast()
				d.mu.Unlock()
				return err
			}
			if d.stopped {
				d.netState = netStopping
				d.sharingActive = false
				d.mu.Unlock()
				d.teardownNetworkStack(nil)
				d.mu.Lock()
				d.netState = netDown
				d.netCond.Broadcast()
				d.mu.Unlock()
				return fmt.Errorf("daemon is shutting down")
			}
			stopCh := make(chan struct{})
			d.actualPort = actualPort
			d.localIP = localIP.String()
			d.fwWatchStop = stopCh
			d.sharingActive = true
			d.netState = netUp
			d.netPinCount++
			d.netCond.Broadcast()
			d.mu.Unlock()

			dlog.Infof("sharing network up on %s:%d (iface=%s)", localIP.String(), actualPort, iface)
			go d.firewallWatchLoop(stopCh)
			return nil
		}
	}
}

func (d *Daemon) startNetworkStack(iface string, port int, listenFn func(bindIP net.IP, port int) (net.Listener, int, error)) (net.IP, int, error) {
	localIP, err := resolveInterfaceIPv4(iface)
	if err != nil {
		return nil, 0, fmt.Errorf("Connect your phone to CarPlay or car Wi-Fi first")
	}
	if err := d.firewall.Enable(); err != nil {
		dlog.Warnf("firewall enable warning: %v", err)
	}
	var actualPort int
	if listenFn != nil {
		ln, pnum, lerr := listenFn(localIP, port)
		if lerr != nil {
			_ = d.firewall.Disable()
			return nil, 0, fmt.Errorf("could not start sharing: %w", lerr)
		}
		if err := d.proto.StartServerOnListener(ln); err != nil {
			_ = ln.Close()
			_ = d.firewall.Disable()
			return nil, 0, fmt.Errorf("could not start sharing: %w", err)
		}
		actualPort = pnum
	} else {
		var serr error
		actualPort, serr = d.proto.StartServer(localIP, port)
		if serr != nil {
			_ = d.firewall.Disable()
			return nil, 0, fmt.Errorf("could not start sharing: %w", serr)
		}
	}
	if err := d.discovery.Start(localIP, actualPort); err != nil {
		d.proto.StopServer()
		_ = d.firewall.Disable()
		return nil, 0, fmt.Errorf("could not start discovery: %w", err)
	}
	return localIP, actualPort, nil
}

func (d *Daemon) teardownNetworkStack(fwStop chan struct{}) {
	if fwStop != nil {
		close(fwStop)
	}
	d.discovery.Stop()
	d.proto.StopServer()
	if err := d.firewall.Disable(); err != nil {
		dlog.Warnf("firewall disable warning: %v", err)
	}
}

func (d *Daemon) firewallWatchLoop(stopCh <-chan struct{}) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			d.mu.Lock()
			active := d.sharingActive && !d.stopped
			d.mu.Unlock()
			if !active {
				return
			}
			if err := d.firewall.Ensure(); err != nil {
				dlog.Warnf("firewall ensure warning: %v", err)
			}
		}
	}
}

func (d *Daemon) stopSession(force bool) {
	d.mu.Lock()
	for d.netState == netStarting || d.netState == netStopping {
		d.netCond.Wait()
	}
	if d.netState != netUp {
		d.mu.Unlock()
		d.resetIdleTimer()
		return
	}
	if !force && (d.receiveLease != nil || len(d.discoveryLeases) > 0 || d.transferActive || d.netPinCount > 0) {
		d.mu.Unlock()
		return
	}
	d.netState = netStopping
	d.sharingActive = false
	d.transferActive = false
	d.transferOwnerID = ""
	d.transferDir = ""
	d.localIP = ""
	fwStop := d.fwWatchStop
	d.fwWatchStop = nil
	d.mu.Unlock()

	d.teardownNetworkStack(fwStop)
	dlog.Infof("sharing network stopped")

	d.mu.Lock()
	d.netState = netDown
	d.netCond.Broadcast()
	d.mu.Unlock()

	d.BroadcastState()
	d.resetIdleTimer()
}

func (d *Daemon) resetIdleTimer() {
	if d.idleExitDur <= 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped {
		return
	}
	if d.idleTimer != nil {
		d.idleTimer.Stop()
		d.idleTimer = nil
	}
	if d.sharingActive || len(d.clients) > 0 {
		return
	}
	d.idleTimer = time.AfterFunc(d.idleExitDur, func() {
		d.mu.Lock()
		idle := !d.stopped && !d.sharingActive && len(d.clients) == 0
		cb := d.onIdleExit
		d.mu.Unlock()
		if idle && cb != nil {
			dlog.Infof("idle for %s with zero active sessions; exiting cleanly", d.idleExitDur)
			cb()
		}
	})
}
