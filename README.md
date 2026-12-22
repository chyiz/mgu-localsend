<div align="center">

<img src="docs/images/icon.png" alt="MGU LocalSend icon" width="96" height="96" />

# MGU LocalSend

**Shared two-way local Wi-Fi file transfer service for BMW iDrive apps — no cloud, no QR-code web uploads, no USB cable, zero standby battery drain**

![Target: BMW iDrive 7 / MGU](https://img.shields.io/badge/target-BMW%20iDrive%207%20%7C%20MGU-2563eb?style=flat-square)
![Protocol: LocalSend v2.2](https://img.shields.io/badge/protocol-LocalSend%20v2.2-14b8a6?style=flat-square)
![License: MIT](https://img.shields.io/badge/license-MIT-2563eb?style=flat-square)

</div>

**What this project is for:** The main purpose of this project is the shared **MGU LocalSend Service** (`mgu-localsend`), so other BMW iDrive apps can integrate direct two-way wireless file transfers over car Wi-Fi and replace QR-code web upload workflows.

On its own, the standalone **MGU LocalSend** app (`localsend`) is not particularly useful for everyday file management — it primarily serves as a **proof of concept / reference client** and a **settings & debugging tool** for the LocalSend service (testing transfers, renaming the car, managing trusted devices, and exporting diagnostic logs).

For more practical day-to-day apps built on top of **MGU LocalSend Service**, check out:
- **[Dashcam Sender](https://github.com/chyiz/idrive7-dashcam-sender)** — Browse, play, convert, and wirelessly export BMW Drive Recorder videos straight to your phone.
- **[Picture Frame](https://github.com/chyiz/idrive7-picture-frame)** — Turn your iDrive display into a full-screen photo frame and send photos from your phone wirelessly.

> **Unofficial Client:** MGU LocalSend is an independent, unofficial open-source client implementing the LocalSend protocol (v2.2) for BMW iDrive. It is not affiliated with or endorsed by the official LocalSend project.
>
> **Trademark Notice:** BMW and iDrive are trademarks of BMW AG. This project is not affiliated with or endorsed by BMW AG.

---

## Installation

### Requirements

- **BMW head unit:** BMW MGU with **[MGU Store](https://github.com/robertnisipeanu/mgu-store)** installed:
  - **MGU LocalSend** standalone app (`localsend`): **iDrive 7**
  - **MGU LocalSend Service** background tool (`mgu-localsend`): **iDrive 7** and **iDrive 8**
- **Phone or laptop:** The official [LocalSend](https://localsend.org) app connected to your car's Wi-Fi network (including active Wireless CarPlay), with **Encryption enabled** (default) and **default port `53317`**.

### Option A: Wireless via MGU Store (Recommended)

1. Make sure **[MGU Store](https://github.com/robertnisipeanu/mgu-store)** is installed and your car has internet access (phone hotspot, Wi-Fi, or LTE uplink).
2. Open **MGU Store** on iDrive and go to **Settings → Add source**.
3. Enter `chyiz/mgu-apps` and select **Releases** as the channel.
4. Go to the **Store** tab (or tap **Settings → Check now**):
   - **If you only want wireless sharing inside other apps** (such as [Dashcam Sender](https://github.com/chyiz/idrive7-dashcam-sender) or [Picture Frame](https://github.com/chyiz/idrive7-picture-frame)), install **MGU LocalSend Service** (`mgu-localsend`) on its own — or let MGU Store install it automatically with those apps.
   - **If you want to test transfers directly, adjust car name/settings, or collect service diagnostic logs**, install the standalone **MGU LocalSend** app (`localsend`) — MGU Store automatically installs **MGU LocalSend Service** alongside it.
5. Launch **MGU LocalSend** from the BMW Apps menu whenever you want to test transfers or debug the service.

### Option B: Offline USB Stick

1. Download the release assets from [`chyiz/mgu-apps` Releases](https://github.com/chyiz/mgu-apps/releases):
   - `catalog.json` and `localsend.png` from the **`catalog`** release.
   - `mgu-localsend@<version>.tgz` from the latest **`mgu-localsend@*`** release.
   - `localsend@<version>.tgz` from the latest **`localsend@*`** release.
2. Copy those files onto a FAT32/exFAT USB stick inside `mgu-repo/mgu-apps/`.
3. Plug the USB stick into your BMW and install from **MGU Store → USB**.

---

## Using the Standalone App (Proof of Concept & Service Debugging)

The standalone **MGU LocalSend** app lets you test two-way transfers directly, configure your car name and trusted devices, and collect diagnostic logs for **MGU LocalSend Service**. Connect your phone or laptop to the car's Wi-Fi (or Wireless CarPlay), open **LocalSend** on your device, and open **MGU LocalSend** on iDrive. Use the vertical toolbar on the right to switch between **Receive**, **Send**, and **Settings**.

### 1. Receive Files from Your Phone or Laptop

1. On the **Receive** tab, tap **Start Receiving**. Your car becomes discoverable under its friendly car name (for example, *Calm Cedar*) and automatically goes offline again when the countdown expires (`3`, `5`, or `10` minutes in **Settings**).
2. In LocalSend on your phone or laptop, pick the files you want to send and select your car's name.

<p align="center">
  <img src="docs/images/receive.png" alt="MGU LocalSend Receive tab on BMW iDrive 7" width="100%" />
  <br />
  <em><strong>Receive tab:</strong> On-demand discoverable window with live auto-off countdown, car name, and quick access to Received Files.</em>
</p>

3. Confirm the transfer on your iDrive screen with **Accept Once**, **Accept & Trust**, or **Decline**. Once accepted and transferring, you can switch to Navigation while the transfer finishes in the background.

<p align="center">
  <img src="docs/images/incoming-popup.png" alt="MGU LocalSend Incoming Transfer approval popup" width="100%" />
  <br />
  <em><strong>Incoming Transfer popup:</strong> Review sender, file count, size, and filenames, then choose <strong>Accept Once</strong>, <strong>Accept &amp; Trust</strong>, or <strong>Decline</strong>.</em>
</p>

### 2. Send Files from Your Car to a Phone or Laptop

1. Switch to the **Send** tab in the right-hand toolbar. Your car starts searching for nearby LocalSend devices automatically.
2. Choose **Select from USB Drive** to browse folders on a connected USB stick, or **Select from Received Files** to pick a file already saved on the car.
3. Select your phone or laptop under **Nearby Devices** to send immediately, and accept the transfer on your phone.

<p align="center">
  <img src="docs/images/send.png" alt="MGU LocalSend Send tab on BMW iDrive 7" width="100%" />
  <br />
  <em><strong>Send tab:</strong> Pick a file from a USB drive or Received Files, then tap a nearby phone or laptop to send it over car Wi-Fi.</em>
</p>

### 3. Copy Received Files to USB or Manage Storage

Open **Received Files** from the **Receive** tab and select any item to inspect its details, copy it to `LocalSend/` on an inserted USB drive, forward it to another device, or remove it from the car.

<p align="center">
  <img src="docs/images/file-details.png" alt="MGU LocalSend File Details screen" width="100%" />
  <br />
  <em><strong>File Details:</strong> Copy received files straight to an inserted USB drive, forward them to another device, or delete them with two-tap confirmation.</em>
</p>

---

## Features

- **Two-way wireless transfers:** Send files from LocalSend on your iPhone, Android phone, Mac, or PC to your BMW, and send files from a USB drive or Received Files back to your phone over car Wi-Fi (including Wireless CarPlay).
- **On-demand & battery-safe:**
  - Zero background process at boot — the service starts only when an app connects and exits automatically when idle.
  - Receiving is **off by default** and activates only for a timed window (`3 / 5 / 10` minutes, default `5` minutes).
  - Shuts down automatically when you tap **Stop Receiving**, leave an idle session, finish a background transfer, or turn off the car.
- **Per-app isolated folders & trust:** Every iDrive app using LocalSend saves incoming files exclusively into its own private storage folder and keeps its own trusted-device list.
- **Explicit trust choices:** Incoming transfers prompt with **Accept Once**, **Accept & Trust**, or **Decline**. Optional **Auto-Accept Trusted Devices** can be toggled in **Settings** for devices you explicitly trusted.
- **Background transfer continuation:** Once an inbound or outbound transfer is underway, you can switch to BMW Navigation while the active transfer completes in the background.
- **Native BMW iDrive 7 experience:** Built with BMW's side toolbar (**Receive**, **Send**, **Settings**), modal transfer popups, USB folder browser, random car name generator, **Session Diagnostics**, and **About** credits.
- **Shared wireless transfer service for other iDrive apps:** Includes a zero-dependency client (`client/mgu_localsend_client.js`) so other iDrive apps — such as [Dashcam Sender](https://github.com/chyiz/idrive7-dashcam-sender) and [Picture Frame](https://github.com/chyiz/idrive7-picture-frame) — can replace QR-code web uploads with direct wireless sending and receiving whenever **MGU LocalSend Service** is installed.

---

## Limitations

- **English-only interface:** The standalone iDrive 7 app is currently available in English only.
- **Single transfer at a time:** One active inbound or outbound transfer runs at a time across apps; starting another while one is active waits or reports busy.
- **Default port `53317`:** LocalSend on your phone or laptop must use the default port (`53317`) with **Encryption** enabled.
- **Transfer limits:** Batches are capped at 64 files and individual files are capped at the receiving app's configured limit (default 512 MiB, hard ceiling 4 GiB, plus available storage headroom on the car).

---

## Troubleshooting

- **Phone cannot see the car (or car cannot see the phone):**
  - Confirm your phone or laptop is connected to the car's Wi-Fi (or Wireless CarPlay) and LocalSend is open in the foreground.
  - On iOS, ensure **Local Network** permission is allowed for LocalSend.
  - Verify LocalSend on your phone uses default port **`53317`** and has **Encryption** turned on.
- **Collecting diagnostic logs:**
  - Open **Settings → Session Diagnostics** in MGU LocalSend.
  - Enable **Diagnostic Logging**, reproduce the issue, and tap **Send Diagnostic Log** to send a combined troubleshooting log straight to your phone.
  - If another app left a transfer session active, use **Reset Active Session** (press twice) on the same screen.

---

## Architecture & Security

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

- **Kernel-identified app sandboxes:** Connecting apps are authenticated by the kernel (`SO_PEERCRED` / `SO_PEERGROUPS`). Each app receives files strictly inside its own `os.Root`-confined data folder and maintains its own trusted-device list. Outbound files are validated and opened once via `os.Root` and uploaded from the pinned file descriptor.
- **Untrusted wireless peers:** Devices on car Wi-Fi cannot upload unless an app explicitly opens a timed Receive window and you choose **Accept Once** or **Accept & Trust** (or enable **Auto-Accept Trusted Devices** for previously trusted fingerprints).
- **Encrypted & pinned transfers:** Outbound sends require HTTPS with TLS certificate fingerprint pinning; protocol downgrade from HTTPS to HTTP and unverified peer IP replacement are rejected.
- **On-demand firewall & service sandboxing:** Temporary `wlan_bridge` nftables rules are added only while a session is active and removed on idle exit, car power-down, or crash (`ExecStopPost`). The service runs under strict systemd sandboxing (`ProtectSystem=strict`, `NoNewPrivileges=yes`, minimal 4-capability bounding set).

See [SECURITY.md](SECURITY.md) for the full threat model and private vulnerability reporting, and [docs/IPC.md](docs/IPC.md) for the wire protocol specification.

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
- **Headless build tag (`-tags headless`):** Gates terminal UI libraries (`charmbracelet/*`, `atotto/clipboard`, `vbauerster/mpb`) behind `!headless`, shrinking the stripped `linux/amd64` service binary with zero TUI dependencies linked.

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
