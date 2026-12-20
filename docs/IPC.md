# MGU LocalSend IPC Contract (`docs/IPC.md`)

This document specifies the Unix-socket IPC protocol exposed by the `mgu-localsend` service and consumed by `client/mgu_localsend_client.js` (and any BMW iDrive app that integrates with LocalSend).

---

## 1. Transport & Framing

- **Socket path:** `/run/mgu-localsend/localsend.sock` (mode `0660`, group `tm_oap_app`).
- **Lifecycle:** Socket-activated on demand by `mgu-localsend.socket`. When no client is connected and no session is active, the service exits cleanly after the idle timeout (`--idle-exit 30s`).
- **Encoding:** UTF-8 newline-delimited JSON (**NDJSON**), one JSON object per `\n`-terminated line.
- **Line limits:**
  - Incoming client requests are capped at **256 KiB** per line. Oversized requests receive `{ "type": "reply", "ok": false, "status": 413, "code": "request_too_large" }` and the connection is closed.
  - The JS reference client caps its inbound read buffer at **512 KiB**; overflow destroys the socket with `lastError = 'protocol_error'`.
- **Ordering:** Requests on a single connection are processed serially and replies are delivered in request order.

---

## 2. Client Identity & File Sandboxing

Every connecting client is authenticated via kernel `SO_PEERCRED` (`uid`, `gid`, `pid`) and `SO_PEERGROUPS` (with `/proc/<pid>/status` fallback). Connections whose peer identity cannot be resolved are closed immediately.

- Numeric UIDs are mapped to OAP app IDs from the head unit's app registry (or `root` for UID `0`).
- **Receive isolation:** Incoming files are delivered into `/var/opt/public/oap/oap_<uid>/data/<destSubdir>/` inside an `os.Root`-confined directory tree, owned by the receiving app's UID/GID. Other apps cannot read or overwrite another app's receive directory, and each app has its own trusted-device list and `autoAcceptTrusted` toggle.
- **Outbound file access:** `send_file` and `send_multiple_files` validate and open each file once via `os.Root` and stream from the pinned file descriptor:
  - Caller's own `/var/opt/public/oap/oap_<uid>/data/`
  - Caller-owned files in `/tmp` or `/dev/shm` (`stat.Uid == peer.UID`)
  - Mounted USB drives under `/media`
  - Shared head-unit roots (`/var/opt/hdshare`, `/mnt/share`) only when the caller's UID/GID/supplementary groups hold POSIX DAC/ACL traverse (`+x`) on every ancestor directory and read (`+r`) on the file.

---

## 3. Envelope Format

### Request (Client → Service)

```json
{ "rid": "r1", "op": "start_discovery", "durationSec": 180 }
```

### Reply (Service → Client)

```json
{
  "type": "reply",
  "rid": "r1",
  "ok": true,
  "seq": 14,
  "state": { "...": "..." }
}
```

On error:

```json
{
  "type": "reply",
  "rid": "r2",
  "ok": false,
  "status": 409,
  "code": "busy",
  "error": "another transfer is currently in progress"
}
```

- `code` is a stable, machine-readable string intended for programmatic handling and UI copy mapping.
- `error` is a developer/log detail string and should **not** be displayed directly to end users.

### Push Events (Service → Client)

```json
{ "type": "state", "seq": 15, "state": { "...": "..." } }
{ "type": "transfer_done", "ok": true, "transfer": { "...": "..." }, "files": [ "..." ] }
{ "type": "receive_revoked", "reason": "preempted" }
```

---

## 4. Versioning, Capabilities & State Ordering

- **`apiVersion`:** Integer protocol version returned on `ping` replies and every `state` snapshot (currently `1`). Additive backward-compatible fields may be introduced within `apiVersion: 1`.
- **`capabilities`:** Array of feature flags advertised on `ping` and `state`:
  - `send_multi` — supports `send_multiple_files`
  - `receive_exclusive` — supports per-app exclusive receive leases and `ifIdle` background draining
  - `trust_choice` — supports explicit `trust` boolean on `respond_incoming`
  - `seq_state` — stamps monotonic `seq` on coalesced state snapshots
  - `error_codes` — returns machine-readable `code` / `errorCode` on errors
- **Client feature gating:** Prefer `probeService({ minApi: 1 })` and `info.capabilities` over parsing daemon semver strings (`minVersion` remains supported for backward compatibility).
- **Coalesced ordered state:** Every state-bearing reply or `state` event carries a daemon-wide monotonic uint64 `seq`. State pushes are coalesced per client and built at write time so bursts never drop the latest state. Clients ignore any state whose `seq <= lastAppliedSeq`.

---

## 5. Operations Reference

| `op` | Parameters | Access | Success Payload | Common Error Codes |
|---|---|---|---|---|
| `ping` | — | Any app | `version`, `apiVersion`, `capabilities`, `seq`, `state` | — |
| `state` | — | Any app | `seq`, `state` | — |
| `start_discovery` | `durationSec?` (15–600, default 180) | Any app | `seq`, `state` | `network_unavailable` (503) |
| `stop_discovery` | — | Any app | `seq`, `state` | — |
| `refresh_peers` | — | Any app (session active) | `seq`, `state` | `invalid_request` (400) |
| `start_receive` | `durationSec?` (15–600, default 300), `destSubdir?` (default `"received"`), `appName?`, `acceptExtensions?`, `maxFileBytes?`, `maxFiles?`, `allowAutoAccept?` (default `true`) | Any app | `seq`, `state` | `busy` (409), `forbidden` (403), `network_unavailable` (503) |
| `stop_receive` | `ifIdle?` (boolean) | Receive owner | `seq`, `state` | — |
| `respond_incoming` | `transferId` (required), `accept` (bool), `trust?` (bool, default `true` when omitted) | Receive owner | `seq`, `state` | `invalid_request` (400), `forbidden` (403), `busy` (409), `transfer_expired` (410) |
| `cancel_transfer` | — | Active transfer owner | `seq`, `state` | `forbidden` (403) |
| `send_file` | `peerId` (required), `path` (required), `title?`, `mimeType?` | Any app (readable path) | `transferId`, `seq`, `state` | `invalid_request` (400), `forbidden` (403), `peer_unavailable` (404), `insecure_peer` (403), `busy` (409), `network_unavailable` (503) |
| `send_multiple_files` | `peerId` (required), `files` (`[{ path, title?, mimeType? }]`, max 64) | Any app (readable paths) | `transferId`, `seq`, `state` | Same as `send_file` |
| `set_alias` | `alias` (string, sanitized) | Any app (10 changes/min) | `seq`, `state` | `invalid_request` (400), `rate_limited` (429), `internal` (500) |
| `new_random_name` | — | Any app (10 changes/min) | `seq`, `state` | `rate_limited` (429), `internal` (500) |
| `set_auto_accept` | `autoAcceptTrusted` (bool) | Any app (own scope) | `seq`, `state` | `invalid_request` (400), `internal` (500) |
| `forget_trusted` | `fingerprint` (string) | Any app (own scope) | `seq`, `state` | `internal` (500) |
| `debug_status` | — | `localsend` or `root` | `debug` | `forbidden` (403) |
| `debug_force_reset` | — | `localsend` or `root` | `debug`, `seq`, `state` | `forbidden` (403) |
| `set_debug_log` | `debugLog` (bool) | `localsend` or `root` | `debug`, `seq`, `state` | `forbidden` (403), `invalid_request` (400), `internal` (500) |
| `debug_get_log` | — | `localsend` or `root` | `logText` | `forbidden` (403) |

---

## 6. Events Reference

### `state`

Pushed whenever network status, peers, leases, pending incoming prompts, transfer progress (throttled ~200 ms), or settings change.

| Field | Type | Description |
|---|---|---|
| `version` | string | Service semver string |
| `apiVersion` | number | Integer IPC contract version (`1`) |
| `capabilities` | string[] | Supported feature capabilities |
| `seq` | number | Monotonic state sequence number |
| `protocolVersion` | string | LocalSend protocol version (`"2.2"`) |
| `alias` | string | Global car name advertised on LocalSend |
| `fingerprint` | string | Car's uppercase SHA-256 TLS certificate fingerprint |
| `active` | bool | True when the LocalSend listener, discovery, and firewall rules are active |
| `discovering` | bool | True when **this** client holds a discovery/send lease |
| `receiving` | bool | True when **this** client owns the active non-draining receive lease |
| `draining` | bool | True when **this** client released its receive lease with `ifIdle: true` while an inbound transfer finishes |
| `receiveOwner` | string | `"self"`, `"other"`, or `"none"` |
| `busy` | bool | True when **another** client has an active transfer underway |
| `remainingSec` | number | Seconds remaining on this client's active receive lease (0 if not owner) |
| `autoAcceptTrusted` | bool | Calling app's auto-accept setting |
| `debugLog` | bool | Whether verbose daemon diagnostic logging is enabled |
| `localIp`, `port` | string, number | Active car Wi-Fi bind IP and TCP port (53317) when active |
| `peers` | PeerInfo[] | Discovered peers when `active` is true (`trusted` is scoped to calling app) |
| `pendingIncoming` | object \| null | **Owner-only:** incoming transfer awaiting `respond_incoming` (`transferId`, `senderAlias`, `totalFiles`, `totalBytes`, `files`) |
| `activeTransfer` | object \| null | **Owner-only:** in-flight transfer progress (`transferId`, `direction`, `state`, `peerAlias`, `currentFile`, `filesDone`, `filesTotal`, `bytesDone`, `bytesTotal`, `percent`, `errorCode`) |
| `trusted` | TrustedDevice[] | Calling app's trusted devices |

### `transfer_done`

Sent **only** to the client that owns the transfer (never broadcast).

```json
{
  "type": "transfer_done",
  "ok": true,
  "code": "",
  "errorCode": "",
  "transfer": {
    "transferId": "tr_abc123",
    "direction": "in",
    "state": "done",
    "peerAlias": "Clean Lemon",
    "filesDone": 1,
    "filesTotal": 1,
    "bytesDone": 4096,
    "bytesTotal": 4096,
    "percent": 100
  },
  "files": [
    {
      "fileName": "route.gpx",
      "path": "/var/opt/public/oap/oap_12305/data/received/route.gpx",
      "size": 4096,
      "sha256": "...",
      "senderAlias": "Clean Lemon",
      "createdAt": 1766188800000
    }
  ]
}
```

- `transfer.state` is one of `"done"`, `"partial"`, `"cancelled"`, or `"error"`.
- On `"partial"`, `files` lists the files that were safely delivered before the remaining files failed or were cancelled.

### `receive_revoked`

Sent to the previous receive lease owner when its lease is preempted by another app (`reason: "preempted"`) or forcibly cleared via `debug_force_reset` (`reason: "reset"`).

---

## 7. Error Codes

| Code | Typical Status | Meaning |
|---|---|---|
| `invalid_request` | 400 | Missing/invalid JSON or parameter |
| `unknown_op` | 400 | Unrecognized `op` |
| `request_too_large` | 413 | NDJSON request exceeded 256 KiB |
| `forbidden` | 403 | Sandbox path denied, diagnostics restricted, or caller is not lease/transfer owner |
| `insecure_peer` | 403 | Target peer does not advertise HTTPS encryption |
| `peer_unavailable` | 404 | Target `peerId` is not currently discovered |
| `busy` | 409 | Another transfer or pending incoming prompt is in progress |
| `transfer_expired` | 410 | Pending incoming prompt timed out before response |
| `rate_limited` | 429 | Alias mutation rate limit (10/min) or remote peer rate limit exceeded |
| `network_unavailable` | 503 | Car Wi-Fi interface unavailable, firewall setup failed, or daemon shutting down |
| `peer_declined` | — (`transfer_done`) | Receiving device declined the transfer (HTTP 403) |
| `peer_busy` | — (`transfer_done`) | Receiving device is busy with another transfer (HTTP 409) |
| `pin_required` | — (`transfer_done`) | Receiving device requires a PIN (HTTP 401) |
| `checksum_mismatch` | — (`transfer_done`) | File hash verification failed on receiving device (HTTP 422) |
| `peer_error` | — (`transfer_done`) | Receiving device returned another HTTP error |
| `tls_mismatch` | — (`transfer_done`) | Peer TLS certificate fingerprint did not match |
| `peer_unreachable` | — (`transfer_done`) | Network error reaching the receiving device |
| `disk_full` | — (`transfer_done`) | Insufficient free disk headroom on the car to stage and deliver incoming files |
| `delivery_failed` | — (`transfer_done`) | Error finalizing or moving incoming files into the app's directory |
| `partial` | — (`transfer_done`) | Only part of a multi-file inbound transfer completed |
| `timeout` | — (`transfer_done`) | Transfer stalled or timed out |
| `cancelled` | — (`transfer_done`) | Transfer cancelled by caller or remote peer |
| `internal` | 500 | Unexpected service-side I/O or persistence error |

---

## 8. Leases, Backpressure & Disconnect Semantics

- **Discovery leases:** Multiple apps may hold discovery leases concurrently (15–600 s TTL). Holding only a discovery lease enables peer discovery and outbound sending while rejecting all inbound upload attempts.
- **Exclusive receive lease:** At most one app may own the receive lease at a time. Calling `start_receive` while another app holds an **idle** receive lease preempts it (sending `receive_revoked` with `reason: "preempted"`). Preemption is refused (`409 busy`) while the current owner has an active transfer or a pending incoming prompt waiting for user input.
- **Background draining (`stop_receive { ifIdle: true }`):** If no inbound transfer is underway, the receive lease ends immediately. If an inbound transfer is already in progress, the lease enters `draining: true` so the active transfer finishes cleanly while new inbound uploads are rejected; once finished, the lease and network tear down automatically.
- **Backpressure:** Each client has a bounded 32-slot outbound queue for replies and owner events, plus a 1-slot coalesced state trigger. Replies and `transfer_done` events are never dropped silently; if a client stalls and cannot accept writes within the deadline (2 s write / 250 ms enqueue), the daemon closes its connection.
- **Disconnect cleanup:** When a client disconnects (cleanly, via crash, or via stall disconnect), all of its discovery leases, receive lease, pending prompts, and active transfers are immediately cancelled and cleaned up. When zero leases remain, the HTTPS listener, discovery sockets, and nftables firewall rules tear down immediately.
