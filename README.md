# MGU LocalSend (`mgu-localsend`)

> **Unofficial Client:** MGU LocalSend is an independent, unofficial open-source client implementing the LocalSend protocol (v2.2) for BMW iDrive. It is not affiliated with or endorsed by the official LocalSend project.

Two-way local Wi-Fi file sharing between your iPhone, Android phone, Mac, or PC and your BMW iDrive 7 head unit—over the car's own Wi-Fi connection (including active Wireless CarPlay), with no cloud account, no extra hardware, and zero standby battery drain.

---

## Features

- **Two-way wireless transfers:** Send files from LocalSend on your phone or laptop directly to your BMW, and send files from your BMW (USB drive files or received files) straight back to your phone.
- **Per-app isolated folders & trust:** Each iDrive app that receives files over LocalSend saves directly into its own private app data folder with its own trusted-device list—never into a shared cross-app folder.
- **Background transfer continuation:** Once an upload or download is accepted and underway, you can switch to BMW Navigation while the active transfer finishes in the background.
- **Strictly on-demand & battery-safe:**
  - Zero background process at boot (socket-activated on demand and auto-exits when idle).
  - Receiving is **off by default** and turns on only when you tap **Start Receiving** (`3 / 5 / 10` minutes, default `5` minutes) or open **Send** to discover nearby devices.
  - Stops automatically when you leave an idle session, tap **Stop Receiving**, finish a background transfer, or turn off the car.
- **Native BMW iDrive 7 layout:** Uses BMW's native left vertical toolbar (**Receive**, **Send**, **Settings**) paired with an interactive right-hand pane, modal **Incoming Transfer** accept/decline popups, **File Details** (with **Copy to USB Drive**, **Send to Device**, and two-tap **Delete**), a **USB Drive** folder browser, random car names, **Session Diagnostics**, and an **About** screen.
- **Optional wireless sharing for any iDrive app:** Ships a single-file zero-dependency client (`client/mgu_localsend_client.js`) so other BMW iDrive apps (dashcam exporters, driving telemetry recorders, cluster customizers) can send or receive files over LocalSend whenever **MGU LocalSend Service** is installed—without requiring users to install the standalone MGU LocalSend app.

---

## Components

| Component | Kind | Description |
|---|---|---|
| `mgu-localsend` | MGU Store `tool` (`optional: true`, `mguProvides: "localsend"`) | Static `linux/amd64` Go service activated on demand via `/run/mgu-localsend/localsend.sock`. Powered by a BMW-patched fork of [`localgo`](https://github.com/chyiz/localgo) for LocalSend v2.2 protocol, discovery, verified-certificate mTLS transfers, per-app receive leases, and scoped `wlan_bridge` firewall rules. |
| `localsend` | MGU Store `app` (`startType: "manually"`, `requires: mgu-localsend`) | Standalone iDrive 7 app with native BMW toolbar navigation (**Receive**, **Send**, **Settings**), incoming transfer popups, USB folder browsing & USB export, Session Diagnostics, and About credits. |
| `client/mgu_localsend_client.js` | Embeddable JS client (Node 8) | Zero-dependency helper for any OAP app to probe availability, discover nearby devices, send single or multiple files, or open an exclusive per-app receive session. |

---

## Integrating `mgu_localsend_client.js` in Your BMW iDrive App

Copy `client/mgu_localsend_client.js` into your app folder. Do **not** add `mgu-localsend` to `requires` if you want LocalSend support to stay optional:

### Sending Files to a Phone or Laptop

```js
var localsend = require('./mgu_localsend_client');

localsend.probeService({ minVersion: '0.2.4' }).then(function (info) {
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
        appName: 'Cluster Metrics',
        acceptExtensions: ['.json']
    });
});
client.on('state', function (st) {
    if (st.pendingIncoming) {
        // Prompt user in your app UI, then accept or decline:
        // client.respondIncoming(st.pendingIncoming.transferId, true);
    }
});
client.on('transfer_done', function (ev) {
    // ev.files => [{ fileName, path, size, sha256, senderAlias }]
});
// When your receive screen hides (e.g. user switches to Navigation):
// client.stopReceive({ ifIdle: true }); // Stops if idle, or finishes an active transfer in background
```

---

## Build & Test

```sh
npm run build   # Builds static linux/amd64 daemon, tool .tgz, and OAP app .tgz
npm test        # Runs Go tests (-race) and Node client/UI tests
```

## Open-Source Credits & License

- **MGU LocalSend** (service, app, and `client/mgu_localsend_client.js`) — Licensed under the **MIT License** — see [LICENSE](LICENSE). Third-party apps embedding `mgu_localsend_client.js` may use any license (open-source or proprietary).
- [**localgo**](https://github.com/bethropolis/localgo) ([fork](https://github.com/chyiz/localgo)) — MIT License. LocalSend protocol, discovery, and transfer library.
- [**idrive7-apps kit**](https://github.com/cauliflowermossgrape/idrive7-apps) — MIT License. BMW iDrive 7 OAP runtime and build tools.
- [**LocalSend Protocol Specification**](https://github.com/localsend/protocol) — Apache-2.0 License.
