package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

func openReadableFileErrorResponse(err error) IPCResponse {
	if errors.Is(err, errFileNotFound) {
		return IPCResponse{OK: false, Status: 404, Code: "file_not_found", Error: err.Error()}
	}
	return IPCResponse{OK: false, Status: 403, Code: "forbidden", Error: err.Error()}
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
	if sec < minLeaseDurationSec {
		sec = minLeaseDurationSec
	}
	if sec > maxLeaseDurationSec {
		sec = maxLeaseDurationSec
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

func (d *Daemon) dispatch(c *ipcClient, req IPCRequest) IPCResponse {
	switch req.Op {
	case OpPing:
		st := d.SnapshotForClient(c)
		return IPCResponse{
			OK:           true,
			Version:      DaemonVersion,
			APIVersion:   DaemonAPIVersion,
			Capabilities: append([]string(nil), daemonCapabilities...),
			Seq:          st.Seq,
			State:        &st,
		}

	case OpState:
		st := d.SnapshotForClient(c)
		return IPCResponse{OK: true, Seq: st.Seq, State: &st}

	case OpStartDiscovery:
		dur := time.Duration(clampDurationSec(req.DurationSec, DefaultDiscoverySec)) * time.Second
		if err := d.acquireDiscoveryLease(c, "disc_"+c.id, dur); err != nil {
			return IPCResponse{OK: false, Status: 503, Code: "network_unavailable", Error: err.Error()}
		}
		st := d.SnapshotForClient(c)
		return IPCResponse{OK: true, Seq: st.Seq, State: &st}

	case OpStopDiscovery:
		d.releaseDiscoveryLease(c, "disc_"+c.id)
		st := d.SnapshotForClient(c)
		return IPCResponse{OK: true, Seq: st.Seq, State: &st}

	case OpRefreshPeers:
		d.mu.Lock()
		active := d.sharingActive
		d.mu.Unlock()
		if !active {
			return IPCResponse{OK: false, Status: 400, Code: "invalid_request", Error: "start discovery or receiving before refreshing peers"}
		}
		go d.discovery.TriggerRefresh()
		st := d.SnapshotForClient(c)
		return IPCResponse{OK: true, Seq: st.Seq, State: &st}

	case OpStartReceive:
		return d.handleStartReceive(c, req)

	case OpStopReceive:
		return d.handleStopReceive(c, req.IfIdle)

	case OpRespondIncoming:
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

	case OpCancelTransfer:
		if status, err := d.proto.CancelTransferForClient(c.id); err != nil {
			code := "internal"
			if status == 403 {
				code = "forbidden"
			}
			return IPCResponse{OK: false, Status: status, Code: code, Error: err.Error()}
		}
		st := d.SnapshotForClient(c)
		return IPCResponse{OK: true, Seq: st.Seq, State: &st}

	case OpSendFile:
		if strings.TrimSpace(req.PeerID) == "" {
			return IPCResponse{OK: false, Status: 400, Code: "invalid_request", Error: "missing peerId"}
		}
		f, realPath, info, err := d.resolver.OpenReadableFile(c.peer, req.Path, true)
		if err != nil {
			return openReadableFileErrorResponse(err)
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

	case OpSendMultipleFiles:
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
				return openReadableFileErrorResponse(err)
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

	case OpSetAlias:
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

	case OpNewRandomName:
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

	case OpSetAutoAccept:
		if req.AutoAccept == nil {
			return IPCResponse{OK: false, Status: 400, Code: "invalid_request", Error: "missing autoAcceptTrusted"}
		}
		if err := d.settings.SetAppAutoAccept(c.peer.AppID, *req.AutoAccept); err != nil {
			return IPCResponse{OK: false, Status: 500, Code: "internal", Error: err.Error()}
		}
		d.BroadcastState()
		st := d.SnapshotForClient(c)
		return IPCResponse{OK: true, Seq: st.Seq, State: &st}

	case OpForgetTrusted:
		if err := d.settings.ForgetDeviceForApp(c.peer.AppID, req.Fingerprint); err != nil {
			return IPCResponse{OK: false, Status: 500, Code: "internal", Error: err.Error()}
		}
		d.BroadcastState()
		st := d.SnapshotForClient(c)
		return IPCResponse{OK: true, Seq: st.Seq, State: &st}

	case OpDebugStatus:
		if !isDebugAuthorized(c.peer) {
			return IPCResponse{OK: false, Status: 403, Code: "forbidden", Error: "diagnostics access restricted"}
		}
		dbg := d.buildDebugSnapshot()
		return IPCResponse{OK: true, Debug: &dbg}

	case OpDebugForceReset:
		if !isDebugAuthorized(c.peer) {
			return IPCResponse{OK: false, Status: 403, Code: "forbidden", Error: "diagnostics access restricted"}
		}
		dlog.Warnf("debug_force_reset invoked by app=%s uid=%d", c.peer.AppID, c.peer.UID)
		d.forceResetAllSessions(c.id)
		dbg := d.buildDebugSnapshot()
		st := d.SnapshotForClient(c)
		return IPCResponse{OK: true, Seq: st.Seq, Debug: &dbg, State: &st}

	case OpSetDebugLog:
		if !isDebugAuthorized(c.peer) {
			return IPCResponse{OK: false, Status: 403, Code: "forbidden", Error: "diagnostics access restricted"}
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

	case OpDebugGetLog:
		if !isDebugAuthorized(c.peer) {
			return IPCResponse{OK: false, Status: 403, Code: "forbidden", Error: "diagnostics access restricted"}
		}
		return IPCResponse{OK: true, LogText: dlog.ReadTail(daemonLogDefaultTailB)}

	default:
		return IPCResponse{OK: false, Status: 400, Code: "unknown_op", Error: "unknown operation: " + req.Op}
	}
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
		leaseDur := sendLeaseShortDur
		if len(specs) > 1 {
			leaseDur = sendLeaseBatchDur
		}
		if err := d.acquireDiscoveryLease(c, sendLeaseID, leaseDur); err != nil {
			return IPCResponse{OK: false, Status: 503, Code: "network_unavailable", Error: err.Error()}
		}
		waitCtx, waitCancel := context.WithTimeout(context.Background(), sendPeerWaitTimeout)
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
		return IPCResponse{OK: false, Status: 404, Code: "peer_unavailable", Error: "peer is no longer available"}
	}
	if !strings.EqualFold(peer.Protocol, "https") {
		if sendLeaseID != "" {
			d.releaseDiscoveryLease(c, sendLeaseID)
		}
		return IPCResponse{OK: false, Status: 403, Code: "insecure_peer", Error: "encryption must be enabled on the receiving device"}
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
