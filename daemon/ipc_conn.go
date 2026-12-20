package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"time"
)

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
