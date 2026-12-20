package main

import (
	"time"
)

// DaemonVersion is injected at build time from daemon/component.json via -ldflags.
var DaemonVersion = "dev"

// DaemonAPIVersion is the integer IPC wire contract version advertised on ping and state.
const DaemonAPIVersion = 1

// Typed wire constants for transfer states, directions, receive ownership, and IPC ops.
const (
	DirectionIn  = "in"
	DirectionOut = "out"

	TransferStateWaiting   = "waiting"
	TransferStateActive    = "transferring"
	TransferStateDone      = "done"
	TransferStateCancelled = "cancelled"
	TransferStateError     = "error"
	TransferStatePartial   = "partial"

	ReceiveOwnerNone  = "none"
	ReceiveOwnerSelf  = "self"
	ReceiveOwnerOther = "other"

	OpPing              = "ping"
	OpState             = "state"
	OpStartDiscovery    = "start_discovery"
	OpStopDiscovery     = "stop_discovery"
	OpRefreshPeers      = "refresh_peers"
	OpStartReceive      = "start_receive"
	OpStopReceive       = "stop_receive"
	OpRespondIncoming   = "respond_incoming"
	OpCancelTransfer    = "cancel_transfer"
	OpSendFile          = "send_file"
	OpSendMultipleFiles = "send_multiple_files"
	OpSetAlias          = "set_alias"
	OpNewRandomName     = "new_random_name"
	OpSetAutoAccept     = "set_auto_accept"
	OpForgetTrusted     = "forget_trusted"
	OpDebugStatus       = "debug_status"
	OpDebugForceReset   = "debug_force_reset"
	OpSetDebugLog       = "set_debug_log"
	OpDebugGetLog       = "debug_get_log"

	DefaultMainAppUID   = 12201
	minLeaseDurationSec = 15
	maxLeaseDurationSec = 600
	sendLeaseShortDur   = 90 * time.Second
	sendLeaseBatchDur   = 600 * time.Second
	sendPeerWaitTimeout = 3 * time.Second
	ipcWriteQueueSize   = 32
)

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
