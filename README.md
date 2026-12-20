# MGU LocalSend (`mgu-localsend`)

> **Unofficial Client:** MGU LocalSend is an independent, unofficial open-source client implementing the LocalSend protocol (v2.2) for BMW iDrive. It is not affiliated with or endorsed by the official LocalSend project.
>
> **Trademark Notice:** BMW and iDrive are trademarks of BMW AG. This project is not affiliated with or endorsed by BMW AG.

Two-way local Wi-Fi file sharing between your iPhone, Android phone, Mac, or PC and your BMW iDrive 7 head unit—over the car's own Wi-Fi connection (including active Wireless CarPlay), with no cloud account, no extra hardware, and zero standby battery drain.

---

## Features

- **Two-way wireless transfers:** Send files from LocalSend on your phone or laptop directly to your BMW, and send files from your BMW (USB drive files or received files) straight back to your phone.
- **Per-app isolated folders & trust:** Each iDrive app that receives files over LocalSend saves directly into its own private app data folder with its own trusted-device list—never into a shared cross-app folder.
- **Explicit trust choices:** Incoming transfers prompt with **Accept Once**, **Accept & Trust**, or **Decline**, so one-off transfers never add a device to your trusted list unless you choose to.
- **Background transfer continuation:** Once an upload or download is accepted and underway, you can switch to BMW Navigation while the active transfer finishes in the background.
- **On-demand & battery-safe:**
  - Zero background process at boot (socket-activated on demand and auto-exits when idle).
  - Receiving is **off by default** and turns on only when you tap **Start Receiving** (`3 / 5 / 10` minutes, default `5` minutes) or open **Send** to discover nearby devices.
  - Stops automatically when you leave an idle session, tap **Stop Receiving**, finish a background transfer, or turn off the car.
- **Native BMW iDrive 7 layout:** Uses BMW's native side toolbar (**Receive**, **Send**, **Settings**) paired with an interactive main pane, modal **Incoming Transfer** popups, **File Details** (with **Copy to USB Drive**, **Send to Device**, and two-tap **Delete**), a **USB Drive** folder browser, random car names, **Session Diagnostics**, and an **About** screen.
- **Optional wireless sharing for any iDrive app:** Ships a single-file zero-dependency client (`client/mgu_localsend_client.js`) so other BMW iDrive apps (dashcam exporters, driving telemetry recorders, picture frames) can send or receive files over LocalSend whenever **MGU LocalSend Service** is installed—without requiring users to install the standalone MGU LocalSend app.

---

## Architecture

```text
+-----------------------------------+      +------------------------------------+
| MGU LocalSend App (iDrive 7 OAP)  |      | Any Other iDrive App (Optional)    |
|  - Native side toolbar UI         |      |  - Embeds mgu_localsend_client.js  |
|  - Local received/ & USB browsing |      |  - Own private data/ & trust list  |
+-----------------+-----------------+      +------------------+-----------------+
                  |                                           |
                  +------- Unix Socket (NDJSON, SO_PEERCRED) -+
                           /run/mgu-localsend/localsend.sock
                                          |
                                          v
                  +-------------------------------------------+
                  | mgu-localsend (socket-activated Go tool)  |
                  |  - Least-privilege systemd sandbox        |
                  |  - Per-app os.Root file confinement       |
                  |  - Temporary wlan_bridge nftables rules   |
                  |  - MGU-adapted localgo (HTTPS + mTLS)     |
                  +---------------------+---------------------+
                                        |
                    Car Wi-Fi / CarPlay Wi-Fi (TCP/UDP 53317)
                                        |
                                        v
                  +-------------------------------------------+
                  | Phone or Laptop running LocalSend (v2.2)  |
                  +-------------------------------------------+
```

---

## Install & Requirements

### Requirements

- **Head unit:** BMW MGU head unit with MGU Store installed:
  - Standalone app (`localsend`): **iDrive 7**
  - Background service tool (`mgu-localsend`): **iDrive 7** and **iDrive 8**
- **Phone or laptop:** Official LocalSend app (v2 protocol) connected to the car's Wi-Fi network (including Wireless CarPlay) with **Encryption enabled** (default) and **default port `53317`**.

### Installation (via MGU Store)

1. Open **MGU Store** on your BMW or web interface.
2. Install **MGU LocalSend Service** (`mgu-localsend`).
3. Install **MGU LocalSend** (`localsend`) if you want the standalone iDrive 7 app.
4. Open **MGU LocalSend** from the BMW Apps menu when you want to send or receive files.

---

## Security Model

- **Kernel-identified app sandboxes:** Connecting apps are authenticated by the kernel (`SO_PEERCRED` / `SO_PEERGROUPS`). Each app receives files strictly inside its own `os.Root`-confined data folder and maintains its own trusted-device list. Outbound files are validated and opened once via `os.Root` and uploaded from the pinned file descriptor.
- **Untrusted wireless peers:** Devices on car Wi-Fi cannot upload unless an app explicitly opens a timed Receive window and you choose **Accept Once** or **Accept & Trust** (or you enable **Auto-Accept Trusted Devices** for previously trusted fingerprints).
- **Encrypted & pinned transfers:** Outbound sends require HTTPS with TLS certificate fingerprint pinning; protocol downgrade from HTTPS to HTTP and unverified peer IP replacement are rejected.
- **On-demand firewall & service sandboxing:** Temporary `wlan_bridge` nftables rules are added only while a session is active and removed on idle exit, car power-down, or crash (`ExecStopPost`). The service runs under strict systemd sandboxing (`ProtectSystem=strict`, `NoNewPrivileges=yes`, minimal 4-capability bounding set).

See [SECURITY.md](SECURITY.md) for the full threat model and private vulnerability reporting, and [docs/IPC.md](docs/IPC.md) for the wire protocol specification.

---

## Limitations

- **English-only interface:** The standalone iDrive 7 app UI is currently available in English only.
- **Single transfer at a time:** One active inbound or outbound transfer runs at a time across apps; starting another transfer while one is active waits or reports busy.
- **Default port `53317`:** Firewall rules are scoped to LocalSend's default port `53317` on `wlan_bridge`. Custom LocalSend ports on the phone are not supported.
- **Transfer limits:** Batches are capped at 64 files and individual files are capped at the receiving app's configured limit (default 512 MiB, hard ceiling 4 GiB, plus available storage headroom on the head unit).

---

## Troubleshooting

- **Phone cannot see the car (or car cannot see the phone):**
  - Confirm your phone or laptop is connected to the car's Wi-Fi (or Wireless CarPlay) and LocalSend is open in the foreground.
  - On iOS, ensure **Local Network** permission is allowed for LocalSend.
  - Check that LocalSend on your phone uses the default port (`53317`) and **Encryption** is turned on.
- **Collecting logs:**
  - Open **Settings → Session Diagnostics** in MGU LocalSend.
  - Enable **Diagnostic Logging**, reproduce the issue, and tap **Send Diagnostic Log** to send a combined app + service troubleshooting log straight to your phone.
  - If another app left a session active, use **Reset Active Session** (press twice) on the same screen.

---

## Components

| Component | Kind | Description |
|---|---|---|
| `mgu-localsend` | MGU Store `tool` (`optional: true`, `mguProvides: "localsend"`) | Static `linux/amd64` Go service activated on demand via `/run/mgu-localsend/localsend.sock`. Powered by an MGU-adapted fork of [`localgo`](https://github.com/chyiz/localgo) for LocalSend v2.2 protocol, discovery, certificate-pinned TLS transfers, per-app receive leases, and scoped `wlan_bridge` firewall rules. |
| `localsend` | MGU Store `app` (`startType: "manually"`, `requires: mgu-localsend`) | Standalone iDrive 7 app with native BMW side toolbar navigation (**Receive**, **Send**, **Settings**), 3-button incoming transfer popups, USB folder browsing & USB export, Session Diagnostics, and About credits. |
| `client/mgu_localsend_client.js` | Embeddable JS client (Node 8) | Zero-dependency helper for any OAP app to probe availability (`apiVersion` / `capabilities`), discover nearby devices, send single or multiple files, or open an exclusive per-app receive session. |

---

## Integrating `mgu_localsend_client.js` in Your BMW iDrive App

Copy `client/mgu_localsend_client.js` into your app folder. Do **not** add `mgu-localsend` to `requires` if you want LocalSend support to stay optional. Full wire specification: [docs/IPC.md](docs/IPC.md).

### Sending Files to a Phone or Laptop

```js
var localsend = require('./mgu_localsend_client');

localsend.probeService({ minApi: 1 }).then(function (info) {
    if (!info.available || !info.compatible) return; // Prompt to install or update MGU LocalSend Service

    var client = new localsend.LocalSendClient({ autoReconnect: false });
    client.on('connected', function () {
        client.startDiscovery(180); // Discover nearby LocalSend devices without accepting inbound uploads
    });
    client.on('state', function (st) {
        // Render st.peers; when user taps a device:
        // client.sendFile(peer.id, myFilePath, { title: 'TripLog.jsonl' });
        // or client.sendMultipleFiles(peer.id, [{ path: p1, title: 'Clip1.mp4' }, ...]);
    });
    client.on('transfer_done', function (ev) {
        client.stopDiscovery().catch(function () {});
        client.close();
    });
    client.start();
});
```

### Receiving Files Directly Into Your App's Private Data Folder

```js
var client = new localsend.LocalSendClient({ autoReconnect: false });
client.on('connected', function () {
    // Files are delivered directly into <yourAppDataDir>/imports/
    client.startReceive({
        durationSec: 300,
        destSubdir: 'imports',
        appName: 'My App',
        acceptExtensions: ['.json']
    });
});
client.on('state', function (st) {
    if (st.pendingIncoming) {
        // Prompt user in your app UI, then accept once, accept & trust, or decline:
        // client.respondIncoming(st.pendingIncoming.transferId, true, { trust: false });
    }
});
client.on('transfer_done', function (ev) {
    // ev.files => [{ fileName, path, size, sha256, senderAlias }]
});
// When your receive screen hides (e.g. user switches to Navigation):
// client.stopReceive({ ifIdle: true }); // Stops if idle, or finishes an active transfer in background
```

---

## Upstream `localgo` Fork Transparency

`daemon/go.mod` replaces `github.com/bethropolis/localgo` with [`github.com/chyiz/localgo`](https://github.com/chyiz/localgo) (`mgu` branch) to support embedded headless server integration and security hardening:

- **Programmatic incoming transfer approval & hooks:** `PendingRegistry` and transfer event hooks (`TransferHook`) so the iDrive UI approves transfers over IPC instead of a terminal prompt.
- **Custom listener & history control:** `SetListener` (binding strictly to the active car Wi-Fi IP/port) and history sentinel support for headless deployments.
- **Pinned file-descriptor uploads & typed HTTP errors:** `send.WithSources` (streaming from already-validated `io.ReadSeeker` / `*os.File` descriptors) and `*send.HTTPStatusError` for reliable status classification.
- **Session-linked cancellation:** `CreateSessionWithID`, `SessionContext`, `CancelSession`, and `TypeTransferCancelled` events so cancelling an inbound transfer immediately aborts in-flight `/upload` streams.
- **Headless build tag (`-tags headless`):** Gates terminal UI libraries (`charmbracelet/*`, `atotto/clipboard`, `vbauerster/mpb`) behind `!headless`, shrinking the stripped `linux/amd64` service binary from ~12 MB to ~11 MB (~4.6 MB packed) with zero TUI dependencies linked.

We plan to contribute the generalizable headless, fd-source, cancellation, and build-tag improvements back to upstream `bethropolis/localgo`.

---

## Build & Test

See [CONTRIBUTING.md](CONTRIBUTING.md) for the full developer guide, Node 8.16.2 (`ES2017`) constraints, and integration test setup.

```sh
npm run build   # Builds static headless linux/amd64 daemon, tool .tgz, and OAP app .tgz
npm test        # Runs Go tests (-race) and Node client/UI tests
```

## Open-Source Credits & License

- **MGU LocalSend** (service, app, and `client/mgu_localsend_client.js`) — Licensed under the **MIT License** — see [LICENSE](LICENSE). Third-party apps embedding `mgu_localsend_client.js` may use any license (open-source or proprietary).
- [**localgo**](https://github.com/bethropolis/localgo) ([MGU-adapted fork](https://github.com/chyiz/localgo)) — MIT License. LocalSend protocol, discovery, and transfer library.
- [**idrive7-apps kit**](https://github.com/cauliflowermossgrape/idrive7-apps) — MIT License. BMW iDrive 7 OAP runtime and build tools.
- [**LocalSend Protocol Specification**](https://github.com/localsend/protocol) — Apache-2.0 License.
