package main

import (
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// Lock ordering across daemon components:
//
//	Daemon.mu -> ProtocolEngine.mu -> Discovery.mu / SettingsStore.mu
//
// Locks are never acquired in reverse order. External hooks and callbacks
// (OnStateChange, OnTransferActive, OnTransferDone, ResolveReceivePolicy,
// firewall commands, and network startup/teardown) are always invoked with
// locks released so blocking I/O cannot deadlock or stall IPC dispatch.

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

// NewDaemon wires together identity, settings, storage, firewall, discovery, and protocol.
// No network listener or firewall rule is opened until a client requests an active session.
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

func (d *Daemon) desiredDeviceModelLocked() string {
	if d.receiveLease != nil && !d.receiveLease.Draining && d.receiveLease.AppName != "" {
		return "BMW · " + d.receiveLease.AppName
	}
	return "BMW iDrive"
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
		return nil, 0, fmt.Errorf("car Wi-Fi interface %s unavailable: %w", iface, err)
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
