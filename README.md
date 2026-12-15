# MGU LocalSend (`mgu-localsend`)

> **Unofficial Client:** MGU LocalSend is an independent, unofficial open-source client implementing the LocalSend protocol (v2.2) for BMW iDrive. It is not affiliated with or endorsed by the official LocalSend project.

Two-way local Wi-Fi file sharing between your iPhone, Android phone, Mac, or PC and your BMW iDrive 7 head unit—over the car's own Wi-Fi connection (including active Wireless CarPlay), with no cloud account, no extra hardware, and zero standby battery drain.

---

## Features

- **Two-way wireless transfers:** Send files from LocalSend on your phone or laptop directly to your BMW, and send files from your BMW (app files, USB drive files, or received files) straight back to your phone.
- **Strictly on-demand & battery-safe:**
  - Zero background process at boot (socket-activated on demand and auto-exits when idle).
  - Receiving is **off by default** and turns on only when you tap **Start Receiving** (`3 / 5 / 10` minutes, default `5` minutes) or open **Send** to discover nearby devices.
  - Stops immediately when you tap **Stop Receiving**, when the timer ends, or when the car shuts down.
- **Familiar LocalSend layout with native BMW iDrive 7 controls:** Uses BMW's native left vertical toolbar (**Receive**, **Send**, **Settings**) paired with an interactive right-hand pane, modal **Incoming Transfer** accept/decline popups, **File Details** (showing storage location with **Copy to USB Drive**, **Send to Device**, and two-tap **Delete**), real **App Files** and **USB Drive** pickers, random car names, and an **About** screen.
- **Optional sharing for other apps:** Ships a tiny zero-dependency client library (`client/mgu_localsend_client.js`) so other BMW iDrive apps (capture tools, file managers, dashcams) can offer phone sharing when LocalSend Service is installed—without forcing every user to install it.

---

## Components

| Component | Kind | Description |
|---|---|---|
| `mgu-localsend` | MGU Store `tool` (`optional: true`, `mguProvides: "localsend"`) | Static `linux/amd64` Go service activated on demand via `/run/mgu-localsend/localsend.sock`. Powered by a BMW-patched fork of [`localgo`](https://github.com/chyiz/localgo) for LocalSend v2.2 protocol, discovery, and verified-certificate mTLS transfers, plus scoped `wlan_bridge` firewall rules and capped inbox/outbox storage. |
| `localsend` | MGU Store `app` (`startType: "manually"`, `requires: mgu-localsend`) | Standalone iDrive 7 app with native BMW toolbar navigation (**Receive**, **Send**, **Settings**), incoming transfer popups, file details with USB export, App/USB pickers, and About credits. |
| `client/mgu_localsend_client.js` | Embeddable JS client (Node 8) | Zero-dependency helper for any OAP app to probe availability, queue files offline to App Files, send files, or claim received files. |

---

## Using `mgu_localsend_client.js` as an Optional Dependency in Your App

Copy `client/mgu_localsend_client.js` into your app folder. Do **not** add `mgu-localsend` to `requires` or `mguNeeds` if you want LocalSend support to stay optional:

```js
var localsend = require('./mgu_localsend_client');

// Check at runtime whether the user installed LocalSend Service
localsend.isAvailable().then(function (ok) {
    if (!ok) return; // Hide or show "Install LocalSend in Store"

    // Hand off a file from your app's data directory to MGU LocalSend's App Files picker
    // (works offline without opening any Wi-Fi ports!)
    return localsend.enqueueOutbox(myCapturePath, { title: 'My Capture' });
});
```

---

## Build & Test

```sh
npm run build   # Builds static linux/amd64 daemon, tool .tgz, and OAP app .tgz
npm test        # Runs Go tests (-race) and Node client/UI tests
```

## Open-Source Credits & License

- **MGU LocalSend** — Licensed under **GNU General Public License v3.0 (GPL-3.0)** — see [LICENSE](LICENSE).
- [**localgo**](https://github.com/bethropolis/localgo) ([fork](https://github.com/chyiz/localgo)) — MIT License. LocalSend protocol, discovery, and transfer library.
- [**idrive7-apps kit**](https://github.com/cauliflowermossgrape/idrive7-apps) — MIT License. BMW iDrive 7 OAP runtime and build tools.
- [**LocalSend Protocol Specification**](https://github.com/localsend/protocol) — Apache-2.0 License.
