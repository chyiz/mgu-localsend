package main

import (
	"sort"
	"time"
)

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
