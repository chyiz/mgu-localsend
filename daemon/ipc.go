package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const DaemonVersion = "0.2.0"

// Daemon coordinates on-demand LocalSend sessions, firewall rules, storage, and Unix socket IPC.
type Daemon struct {
	mu           sync.Mutex
	iface        string
	port         int
	actualPort   int
	localIP      string
	idleExitDur  time.Duration
	identity     *Identity
	settings     *SettingsStore
	storage      *Storage
	firewall     Firewall
	resolver     *PeerResolver
	discovery    *Discovery
	proto        *ProtocolEngine
	onIdleExit   func()

	// Session state (strictly on-demand; off by default)
	sharingActive  bool
	windowActive   bool // explicit timed Receive/Discover window
	sharingUntil   time.Time
	transferActive bool
	oneshotLeases  map[string]struct{}
	sessionCancel  context.CancelFunc

	// IPC state
	clients   map[*ipcClient]struct{}
	idleTimer *time.Timer
	stopped   bool
	// Optional test seam: override listener factory for in-memory net.Pipe tests.
	listenTCPFn func(bindIP net.IP, port int) (net.Listener, int, error)
}

type ipcClient struct {
	id        string
	conn      net.Conn
	peer      PeerIdentity
	sendCh    chan []byte
	doneCh    chan struct{}
	closeOnce sync.Once
	leases    map[string]struct{}
	subscribe bool
}

// DaemonState is the full state snapshot pushed to connected OAP apps.
type DaemonState struct {
	Version           string           `json:"version"`
	ProtocolVersion   string           `json:"protocolVersion"`
	Alias             string           `json:"alias"`
	Fingerprint       string           `json:"fingerprint"`
	Active            bool             `json:"active"`
	RemainingSec      int              `json:"remainingSec"`
	AutoOffSec        int              `json:"autoOffSec"`
	AutoAcceptTrusted bool             `json:"autoAcceptTrusted"`
	LocalIP           string           `json:"localIp,omitempty"`
	Port              int              `json:"port"`
	Peers             []PeerInfo       `json:"peers"`
	PendingIncoming   *PendingIncoming `json:"pendingIncoming,omitempty"`
	ActiveTransfer    *ActiveTransfer  `json:"activeTransfer,omitempty"`
	Trusted           []TrustedDevice  `json:"trusted"`
	Storage           StorageStats     `json:"storage"`
	USBDrives         []USBDrive       `json:"usbDrives"`
}

// IPCFileSpec describes one file entry in a multi-file send_multiple_files request.
type IPCFileSpec struct {
	Path     string `json:"path"`
	Title    string `json:"title,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

const maxSendBatchFiles = 64

// IPCRequest is one newline-delimited JSON command from an OAP app.
type IPCRequest struct {
	RID         string        `json:"rid,omitempty"`
	Op          string        `json:"op"`
	DurationSec int           `json:"durationSec,omitempty"`
	Mode        string        `json:"mode,omitempty"` // "window" (default) or "oneshot"
	TransferID  string        `json:"transferId,omitempty"`
	Accept      bool          `json:"accept,omitempty"`
	PeerID      string        `json:"peerId,omitempty"`
	Path        string        `json:"path,omitempty"`
	Title       string        `json:"title,omitempty"`
	MimeType    string        `json:"mimeType,omitempty"`
	Files       []IPCFileSpec `json:"files,omitempty"`
	FileID      string        `json:"fileId,omitempty"`
	Drive       string `json:"drive,omitempty"`
	RelPath     string `json:"relPath,omitempty"`
	Ext         string `json:"ext,omitempty"`
	DestRelPath string `json:"destRelPath,omitempty"`
	RemoveAfter bool   `json:"removeAfter,omitempty"`
	Bucket      string `json:"bucket,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	Alias       *string `json:"alias,omitempty"`
	AutoOffSec  *int    `json:"autoOffSec,omitempty"`
	AutoAccept  *bool   `json:"autoAcceptTrusted,omitempty"`
}

// IPCResponse is one newline-delimited JSON reply or push event sent back to a client.
type IPCResponse struct {
	RID       string       `json:"rid,omitempty"`
	Type      string       `json:"type,omitempty"` // "reply", "state", "transfer_done"
	OK        bool         `json:"ok"`
	Error     string       `json:"error,omitempty"`
	Version   string       `json:"version,omitempty"`
	State     *DaemonState `json:"state,omitempty"`
	Item      *SpoolItem   `json:"item,omitempty"`
	Items     []SpoolItem  `json:"items,omitempty"`
	USBDrives []USBDrive   `json:"usbDrives,omitempty"`
	Entries   []USBEntry   `json:"entries,omitempty"`
	Transfer  *ActiveTransfer `json:"transfer,omitempty"`
	DestPath  string       `json:"destPath,omitempty"`
}

// NewDaemon wires together identity, settings, storage, firewall, discovery, and protocol.
// Importantly, NO network port or nftables rule is opened at construction time!
func NewDaemon(iface string, port int, idleExitDur time.Duration, identity *Identity, settings *SettingsStore, storage *Storage, fw Firewall, resolver *PeerResolver, onIdleExit func()) *Daemon {
	d := &Daemon{
		iface:         iface,
		port:          port,
		actualPort:    port,
		idleExitDur:   idleExitDur,
		identity:      identity,
		settings:      settings,
		storage:       storage,
		firewall:      fw,
		resolver:      resolver,
		onIdleExit:    onIdleExit,
		oneshotLeases: map[string]struct{}{},
		clients:       map[*ipcClient]struct{}{},
	}

	d.proto = NewProtocolEngine(identity, settings, storage, ProtocolHooks{
		OnStateChange: func() {
			d.BroadcastState()
		},
		OnTransferActive: func(active bool) {
			d.mu.Lock()
			d.transferActive = active
			d.mu.Unlock()
			d.BroadcastState()
		},
		OnTransferDone: func(tr ActiveTransfer, saved []SpoolItem) {
			ev := IPCResponse{
				Type:     "transfer_done",
				OK:       tr.State == "done",
				Error:    tr.Error,
				Transfer: &tr,
				Items:    saved,
			}
			// Scope outbound transfer_done strictly to the initiating IPC client so other
			// background OAP apps (e.g. standalone LocalSend) do not pop duplicate modals.
			if tr.Direction == "out" && tr.ownerClientID != "" {
				d.sendEventToClient(tr.ownerClientID, ev)
			} else {
				d.broadcastEvent(ev)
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
	clients := make([]*ipcClient, 0, len(d.clients))
	for c := range d.clients {
		clients = append(clients, c)
	}
	d.clients = map[*ipcClient]struct{}{}
	d.mu.Unlock()

	d.stopSessionLockedOuter()
	for _, c := range clients {
		c.close()
	}
}

// Snapshot returns the full state for UI rendering.
func (d *Daemon) Snapshot() DaemonState {
	cfg := d.settings.Snapshot()
	pend, tr := d.proto.SnapshotStatus()

	d.mu.Lock()
	active := d.sharingActive
	rem := 0
	if active && d.windowActive {
		if secs := int(time.Until(d.sharingUntil).Seconds() + 0.5); secs > 0 {
			rem = secs
		}
	}
	localIP := d.localIP
	actualPort := d.actualPort
	d.mu.Unlock()

	peers := []PeerInfo{}
	if active {
		peers = d.discovery.Peers()
	}
	trusted := make([]TrustedDevice, 0, len(cfg.Trusted))
	for _, td := range cfg.Trusted {
		trusted = append(trusted, td)
	}
	sort.Slice(trusted, func(i, j int) bool { return trusted[i].AddedAt > trusted[j].AddedAt })

	return DaemonState{
		Version:           DaemonVersion,
		ProtocolVersion:   LocalSendProtocolVer,
		Alias:             cfg.Alias,
		Fingerprint:       d.identity.Fingerprint,
		Active:            active,
		RemainingSec:      rem,
		AutoOffSec:        cfg.AutoOffSec,
		AutoAcceptTrusted: cfg.AutoAcceptTrusted,
		LocalIP:           localIP,
		Port:              actualPort,
		Peers:             peers,
		PendingIncoming:   pend,
		ActiveTransfer:    tr,
		Trusted:           trusted,
		Storage:           d.storage.Stats(),
		USBDrives:         d.storage.ListUSBDrives(),
	}
}

// BroadcastState pushes an updated state snapshot to all subscribed clients.
func (d *Daemon) BroadcastState() {
	st := d.Snapshot()
	d.broadcastEvent(IPCResponse{Type: "state", OK: true, State: &st})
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

func (d *Daemon) broadcastEvent(ev IPCResponse) {
	raw, err := json.Marshal(ev)
	if err != nil {
		return
	}
	raw = append(raw, '\n')

	d.mu.Lock()
	clients := make([]*ipcClient, 0, len(d.clients))
	for c := range d.clients {
		if c.subscribe {
			clients = append(clients, c)
		}
	}
	d.mu.Unlock()

	for _, c := range clients {
		c.enqueueRaw(raw, ev.Type == "state")
	}
}

func (c *ipcClient) enqueueRaw(raw []byte, droppable bool) {
	if droppable {
		select {
		case c.sendCh <- raw:
		default:
			// Drop stale state push if this client is slow; never block transfers.
		}
		return
	}
	select {
	case c.sendCh <- raw:
	case <-c.doneCh:
	}
}

func (c *ipcClient) writeJSON(resp IPCResponse) {
	raw, err := json.Marshal(resp)
	if err != nil {
		return
	}
	c.enqueueRaw(append(raw, '\n'), false)
}

func (c *ipcClient) writeLoop() {
	for {
		select {
		case raw := <-c.sendCh:
			_ = c.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
			if _, err := c.conn.Write(raw); err != nil {
				_ = c.conn.Close()
				return
			}
		case <-c.doneCh:
			return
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
	peer := d.resolver.Identify(conn)
	d.ServeConn(conn, peer)
}

// ServeConn handles one NDJSON IPC stream (used by both Unix sockets and in-memory tests).
func (d *Daemon) ServeConn(conn net.Conn, peer PeerIdentity) {
	client := &ipcClient{
		id:        "cli_" + randomID(6),
		conn:      conn,
		peer:      peer,
		sendCh:    make(chan []byte, 32),
		doneCh:    make(chan struct{}),
		leases:    map[string]struct{}{},
		subscribe: true,
	}
	go client.writeLoop()

	d.mu.Lock()
	d.clients[client] = struct{}{}
	if d.idleTimer != nil {
		d.idleTimer.Stop()
		d.idleTimer = nil
	}
	d.mu.Unlock()

	defer func() {
		client.close()
		d.releaseClientLeases(client)
		d.mu.Lock()
		delete(d.clients, client)
		d.mu.Unlock()
		d.resetIdleTimer()
	}()

	reader := bufio.NewReaderSize(conn, 64*1024)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if err != io.EOF {
				// Client closed or timed out.
			}
			return
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var req IPCRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			client.writeJSON(IPCResponse{Type: "reply", OK: false, Error: "invalid json request"})
			continue
		}
		resp := d.dispatch(client, req)
		resp.RID = req.RID
		resp.Type = "reply"
		client.writeJSON(resp)
	}
}

func (d *Daemon) dispatch(c *ipcClient, req IPCRequest) IPCResponse {
	switch req.Op {
	case "ping":
		st := d.Snapshot()
		return IPCResponse{OK: true, Version: DaemonVersion, State: &st}

	case "state":
		st := d.Snapshot()
		return IPCResponse{OK: true, State: &st}

	case "start_sharing":
		dur := req.DurationSec
		if dur <= 0 {
			dur = d.settings.Snapshot().AutoOffSec
		}
		if dur < 15 {
			dur = 15
		}
		if dur > 600 {
			dur = 600
		}
		oneshot := req.Mode == "oneshot"
		if err := d.startSharing(c, time.Duration(dur)*time.Second, oneshot); err != nil {
			return IPCResponse{OK: false, Error: err.Error()}
		}
		st := d.Snapshot()
		return IPCResponse{OK: true, State: &st}

	case "stop_sharing":
		d.stopSessionLockedOuter()
		st := d.Snapshot()
		return IPCResponse{OK: true, State: &st}

	case "refresh_peers":
		d.mu.Lock()
		active := d.sharingActive
		d.mu.Unlock()
		if !active {
			return IPCResponse{OK: false, Error: "Start sharing first to search for nearby devices"}
		}
		go d.discovery.TriggerRefresh()
		st := d.Snapshot()
		return IPCResponse{OK: true, State: &st}

	case "respond_incoming":
		if err := d.proto.RespondIncoming(req.TransferID, req.Accept); err != nil {
			return IPCResponse{OK: false, Error: err.Error()}
		}
		st := d.Snapshot()
		return IPCResponse{OK: true, State: &st}

	case "cancel_transfer":
		d.proto.CancelActiveTransfer()
		st := d.Snapshot()
		return IPCResponse{OK: true, State: &st}

	case "enqueue_outbox":
		// Pure offline operation — never opens Wi-Fi port or nftables rules!
		realPath, _, err := d.resolver.ValidateReadableFile(c.peer, req.Path, false)
		if err != nil {
			return IPCResponse{OK: false, Error: err.Error()}
		}
		item, err := d.storage.EnqueueOutbox(realPath, req.Title, req.MimeType, c.peer.AppID)
		if err != nil {
			return IPCResponse{OK: false, Error: err.Error()}
		}
		d.BroadcastState()
		return IPCResponse{OK: true, Item: &item}

	case "list_outbox":
		return IPCResponse{OK: true, Items: d.storage.List("outbox", req.Ext)}

	case "delete_outbox":
		if err := d.storage.Delete("outbox", req.FileID); err != nil {
			return IPCResponse{OK: false, Error: err.Error()}
		}
		d.BroadcastState()
		return IPCResponse{OK: true}

	case "list_inbox":
		return IPCResponse{OK: true, Items: d.storage.List("inbox", req.Ext)}

	case "delete_inbox":
		if err := d.storage.Delete("inbox", req.FileID); err != nil {
			return IPCResponse{OK: false, Error: err.Error()}
		}
		d.BroadcastState()
		return IPCResponse{OK: true}

	case "clear_inbox":
		if err := d.storage.Clear("inbox"); err != nil {
			return IPCResponse{OK: false, Error: err.Error()}
		}
		d.BroadcastState()
		return IPCResponse{OK: true}

	case "clear_all":
		bucket := req.Bucket
		if bucket == "" {
			bucket = "all"
		}
		if bucket != "inbox" && bucket != "outbox" && bucket != "all" {
			return IPCResponse{OK: false, Error: "invalid bucket"}
		}
		if err := d.storage.Clear(bucket); err != nil {
			return IPCResponse{OK: false, Error: err.Error()}
		}
		d.BroadcastState()
		st := d.Snapshot()
		return IPCResponse{OK: true, State: &st}

	case "claim_inbox":
		destPath, err := d.resolver.ValidateClaimDest(c.peer, req.DestRelPath)
		if err != nil {
			return IPCResponse{OK: false, Error: err.Error()}
		}
		item, err := d.storage.ClaimInboxToApp(req.FileID, destPath, c.peer, req.RemoveAfter)
		if err != nil {
			return IPCResponse{OK: false, Error: err.Error()}
		}
		if req.RemoveAfter {
			d.BroadcastState()
		}
		return IPCResponse{OK: true, Item: &item, DestPath: destPath}

	case "export_inbox_usb":
		destPath, err := d.storage.ExportInboxToUSB(req.FileID, req.Drive)
		if err != nil {
			return IPCResponse{OK: false, Error: err.Error()}
		}
		return IPCResponse{OK: true, DestPath: destPath}

	case "list_usb":
		return IPCResponse{OK: true, USBDrives: d.storage.ListUSBDrives()}

	case "browse_usb":
		entries, err := d.storage.BrowseUSB(req.Drive, req.RelPath)
		if err != nil {
			return IPCResponse{OK: false, Error: err.Error()}
		}
		return IPCResponse{OK: true, Entries: entries}

	case "send_file":
		realPath, _, err := d.resolver.ValidateReadableFile(c.peer, req.Path, true)
		if err != nil {
			return IPCResponse{OK: false, Error: err.Error()}
		}
		name := req.Title
		if name == "" {
			name = filepath.Base(realPath)
		}
		return d.handleSend(c, req.PeerID, []SendSpec{{Path: realPath, FileName: name, MimeType: req.MimeType}})

	case "send_multiple_files":
		if len(req.Files) == 0 {
			return IPCResponse{OK: false, Error: "no files selected"}
		}
		if len(req.Files) > maxSendBatchFiles {
			return IPCResponse{OK: false, Error: fmt.Sprintf("too many files in one transfer (max %d)", maxSendBatchFiles)}
		}
		specs := make([]SendSpec, 0, len(req.Files))
		seen := make(map[string]struct{}, len(req.Files))
		for _, f := range req.Files {
			realPath, _, err := d.resolver.ValidateReadableFile(c.peer, f.Path, true)
			if err != nil {
				return IPCResponse{OK: false, Error: err.Error()}
			}
			if _, dup := seen[realPath]; dup {
				continue
			}
			seen[realPath] = struct{}{}
			name := f.Title
			if name == "" {
				name = filepath.Base(realPath)
			}
			specs = append(specs, SendSpec{Path: realPath, FileName: name, MimeType: f.MimeType})
		}
		if len(specs) == 0 {
			return IPCResponse{OK: false, Error: "no files selected"}
		}
		return d.handleSend(c, req.PeerID, specs)

	case "send_outbox":
		item, fullPath, err := d.storage.GetPath("outbox", req.FileID)
		if err != nil {
			return IPCResponse{OK: false, Error: err.Error()}
		}
		return d.handleSend(c, req.PeerID, []SendSpec{{Path: fullPath, FileName: item.FileName, MimeType: item.MimeType}})

	case "send_inbox":
		item, fullPath, err := d.storage.GetPath("inbox", req.FileID)
		if err != nil {
			return IPCResponse{OK: false, Error: err.Error()}
		}
		return d.handleSend(c, req.PeerID, []SendSpec{{Path: fullPath, FileName: item.FileName, MimeType: item.MimeType}})

	case "send_usb":
		fullPath, _, err := d.storage.ResolveUSBFile(req.Drive, req.RelPath)
		if err != nil {
			return IPCResponse{OK: false, Error: err.Error()}
		}
		return d.handleSend(c, req.PeerID, []SendSpec{{Path: fullPath, FileName: filepath.Base(fullPath)}})

	case "set_settings":
		updated, err := d.settings.Update(req.Alias, req.AutoOffSec, req.AutoAccept)
		if err != nil {
			return IPCResponse{OK: false, Error: err.Error()}
		}
		d.proto.UpdateAlias(updated.Alias)
		d.BroadcastState()
		st := d.Snapshot()
		return IPCResponse{OK: true, State: &st}

	case "new_random_name":
		updated, err := d.settings.RegenerateAlias()
		if err != nil {
			return IPCResponse{OK: false, Error: err.Error()}
		}
		d.proto.UpdateAlias(updated.Alias)
		d.mu.Lock()
		active := d.sharingActive
		d.mu.Unlock()
		if active {
			go d.discovery.TriggerRefresh()
		}
		d.BroadcastState()
		st := d.Snapshot()
		return IPCResponse{OK: true, State: &st}

	case "forget_trusted":
		if _, err := d.settings.ForgetDevice(req.Fingerprint); err != nil {
			return IPCResponse{OK: false, Error: err.Error()}
		}
		d.BroadcastState()
		st := d.Snapshot()
		return IPCResponse{OK: true, State: &st}

	default:
		return IPCResponse{OK: false, Error: "unknown operation: " + req.Op}
	}
}

func (d *Daemon) handleSend(c *ipcClient, peerID string, specs []SendSpec) IPCResponse {
	var oneshotLeaseID string
	d.mu.Lock()
	wasActive := d.sharingActive
	d.mu.Unlock()

	if !wasActive {
		// Auto-activate a short one-shot lease and tear down right after sending.
		oneshotLeaseID = "send_" + randomID(4)
		leaseDur := 90 * time.Second
		if len(specs) > 1 {
			leaseDur = 600 * time.Second
		}
		if err := d.acquireOneshotLease(c, oneshotLeaseID, leaseDur); err != nil {
			return IPCResponse{OK: false, Error: err.Error()}
		}
		// Give discovery a brief moment to locate peers if none known yet.
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if _, ok := d.discovery.GetPeer(peerID); ok || (peerID == "" && len(d.discovery.Peers()) > 0) {
				break
			}
			time.Sleep(150 * time.Millisecond)
		}
	}

	var peer PeerInfo
	var ok bool
	if peerID != "" {
		peer, ok = d.discovery.GetPeer(peerID)
	} else if peers := d.discovery.Peers(); len(peers) == 1 {
		peer, ok = peers[0], true
	}
	if !ok {
		if oneshotLeaseID != "" {
			d.releaseOneshotLease(c, oneshotLeaseID)
		}
		return IPCResponse{OK: false, Error: "Device is no longer available"}
	}

	// Run transfer asynchronously so IPC stays responsive (progress & cancel work live),
	// but wait until activeTr/outCancel are armed so immediate cancel_transfer works cleanly
	// and concurrent-transfer / file-stat errors fail synchronously.
	armedCh := make(chan error, 1)
	ownerID := ""
	if c != nil {
		ownerID = c.id
	}
	go func() {
		defer func() {
			if oneshotLeaseID != "" {
				d.releaseOneshotLease(c, oneshotLeaseID)
			}
		}()
		_, _ = d.proto.sendFilesInternal(context.Background(), peer, specs, ownerID, armedCh)
	}()

	if armErr := <-armedCh; armErr != nil {
		return IPCResponse{OK: false, Error: armErr.Error()}
	}

	st := d.Snapshot()
	return IPCResponse{OK: true, State: &st}
}

// --- Strictly On-Demand Session Lifecycle ---

func (d *Daemon) startSharing(c *ipcClient, dur time.Duration, oneshot bool) error {
	if oneshot {
		return d.acquireOneshotLease(c, "client_"+randomID(4), dur)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.ensureNetworkUpLocked(); err != nil {
		return err
	}
	d.windowActive = true
	d.sharingUntil = time.Now().Add(dur)
	go d.BroadcastState()
	return nil
}

func (d *Daemon) acquireOneshotLease(c *ipcClient, leaseID string, maxDur time.Duration) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.ensureNetworkUpLocked(); err != nil {
		return err
	}
	d.oneshotLeases[leaseID] = struct{}{}
	if c != nil {
		c.leases[leaseID] = struct{}{}
	}
	// Safety cap even if client forgets to release lease.
	go func() {
		time.Sleep(maxDur)
		d.releaseOneshotLease(c, leaseID)
	}()
	go d.BroadcastState()
	return nil
}

func (d *Daemon) releaseOneshotLease(c *ipcClient, leaseID string) {
	d.mu.Lock()
	delete(d.oneshotLeases, leaseID)
	if c != nil {
		delete(c.leases, leaseID)
	}
	shouldStop := d.sharingActive && !d.windowActive && len(d.oneshotLeases) == 0 && !d.transferActive
	d.mu.Unlock()
	if shouldStop {
		d.stopSessionLockedOuter()
	}
}

func (d *Daemon) releaseClientLeases(c *ipcClient) {
	d.mu.Lock()
	for id := range c.leases {
		delete(d.oneshotLeases, id)
	}
	c.leases = map[string]struct{}{}
	shouldStop := d.sharingActive && !d.windowActive && len(d.oneshotLeases) == 0 && !d.transferActive
	d.mu.Unlock()
	if shouldStop {
		d.stopSessionLockedOuter()
	}
}

func (d *Daemon) ensureNetworkUpLocked() error {
	if d.sharingActive {
		return nil
	}
	localIP, err := resolveInterfaceIPv4(d.iface)
	if err != nil {
		return fmt.Errorf("Connect your phone to CarPlay or car Wi-Fi first")
	}
	if err := d.firewall.Enable(); err != nil {
		log.Printf("firewall enable warning: %v", err)
	}
	var actualPort int
	if d.listenTCPFn != nil {
		ln, pnum, lerr := d.listenTCPFn(localIP, d.port)
		if lerr != nil {
			_ = d.firewall.Disable()
			return fmt.Errorf("could not start sharing: %w", lerr)
		}
		if err := d.proto.StartServerOnListener(ln); err != nil {
			_ = ln.Close()
			_ = d.firewall.Disable()
			return fmt.Errorf("could not start sharing: %w", err)
		}
		actualPort = pnum
	} else {
		var serr error
		actualPort, serr = d.proto.StartServer(localIP, d.port)
		if serr != nil {
			_ = d.firewall.Disable()
			return fmt.Errorf("could not start sharing: %w", serr)
		}
	}
	d.actualPort = actualPort
	d.localIP = localIP.String()
	d.discovery.port = actualPort
	if err := d.discovery.Start(localIP); err != nil {
		d.proto.StopServer()
		_ = d.firewall.Disable()
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	d.sessionCancel = cancel
	d.sharingActive = true
	if d.idleTimer != nil {
		d.idleTimer.Stop()
		d.idleTimer = nil
	}
	go d.sessionWatchdog(ctx)
	return nil
}

func (d *Daemon) sessionWatchdog(ctx context.Context) {
	tick := time.NewTicker(1 * time.Second)
	defer tick.Stop()
	fwTick := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			fwTick++
			d.mu.Lock()
			if !d.sharingActive {
				d.mu.Unlock()
				return
			}
			// Pause countdown while bytes are actively transferring so large files never abort.
			if d.transferActive && d.windowActive {
				d.sharingUntil = d.sharingUntil.Add(1 * time.Second)
			}
			expired := d.windowActive && !d.transferActive && time.Now().After(d.sharingUntil) && len(d.oneshotLeases) == 0
			shouldBroadcast := d.windowActive && !expired
			d.mu.Unlock()

			if expired {
				log.Printf("sharing window expired; stopping network and clearing nft rules")
				d.stopSessionLockedOuter()
				return
			}
			// Re-verify firewall every 15s ONLY while active (resilience against firewalldz reload).
			if fwTick%15 == 0 {
				if err := d.firewall.Ensure(); err != nil {
					log.Printf("firewall ensure warning: %v", err)
				}
			}
			if shouldBroadcast {
				d.BroadcastState()
			}
		}
	}
}

func (d *Daemon) stopSessionLockedOuter() {
	d.mu.Lock()
	if !d.sharingActive {
		d.mu.Unlock()
		_ = d.firewall.Disable()
		return
	}
	d.sharingActive = false
	d.windowActive = false
	d.oneshotLeases = map[string]struct{}{}
	cancel := d.sessionCancel
	d.sessionCancel = nil
	d.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	d.discovery.Stop()
	d.proto.StopServer()
	_ = d.firewall.Disable()

	d.BroadcastState()
	d.resetIdleTimer()
}

// resetIdleTimer schedules clean self-exit (exit 0) after idleExitDur when zero clients
// are connected and no sharing session is active, ensuring 0% standby battery impact.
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
	if len(d.clients) == 0 && !d.sharingActive && !d.transferActive {
		d.idleTimer = time.AfterFunc(d.idleExitDur, func() {
			d.mu.Lock()
			idle := !d.stopped && len(d.clients) == 0 && !d.sharingActive && !d.transferActive
			d.mu.Unlock()
			if idle && d.onIdleExit != nil {
				log.Printf("idle for %s with zero active sessions; exiting cleanly", d.idleExitDur)
				d.onIdleExit()
			}
		})
	}
}

// Unused import safeguard for os if needed later.
var _ = os.ErrNotExist
