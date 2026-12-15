# LocalSend for BMW iDrive (`mgu-localsend`)

Two-way local Wi-Fi file sharing between your iPhone, Android phone, Mac, or PC and your BMW iDrive 7 head unit—over the car's own Wi-Fi connection (including active Wireless CarPlay), with no cloud account, no extra hardware, and zero standby battery drain.

---

## Features

- **Two-way wireless transfers:** Send files from LocalSend on your phone or laptop directly to your BMW, and send files from your BMW (app outbox items or a plugged-in USB drive) straight back to your phone.
- **Strictly on-demand & battery-safe:**
  - Zero background process at boot (socket-activated on demand and auto-exits when idle).
  - Sharing is **off by default** and turns on only when you start a timed sharing window (`3 / 5 / 10` minutes, default `5` minutes) or send a file.
  - Stops immediately when you tap **Stop Sharing**, when the timer ends, or when the car shuts down.
- **Native iDrive interface:** Works smoothly with both the iDrive rotary controller and touchscreen, with random LocalSend-style device names, two-tap safety confirmations, Inbox management, and USB export.
- **Optional sharing for other apps:** Ships a tiny zero-dependency client library (`client/mgu_localsend_client.js`) so other BMW iDrive apps (capture tools, file managers, dashcams) can offer phone sharing when LocalSend Service is installed—without forcing every user to install it.

---

## Components

| Component | Kind | Description |
|---|---|---|
| `mgu-localsend` | MGU Store `tool` (`optional: true`, `mguProvides: "localsend"`) | Static `linux/amd64` Go service activated on demand via `/run/mgu-localsend/localsend.sock`. Manages temporary `wlan_bridge` firewall rules, persistent TLS identity, LocalSend v2.1/v2.2 mTLS transfers, and capped inbox/outbox storage. |
| `localsend` | MGU Store `app` (`startType: "manually"`, `requires: mgu-localsend`) | Standalone iDrive 7 app for starting/stopping sharing windows, approving incoming transfers, sending queued or USB files, and managing received files. |
| `client/mgu_localsend_client.js` | Embeddable JS client (Node 8) | Zero-dependency helper for any OAP app to probe availability, queue files offline to the outbox, send files, or claim received files. |

---

## Using `mgu_localsend_client.js` as an Optional Dependency in Your App

Copy `client/mgu_localsend_client.js` into your app folder. Do **not** add `mgu-localsend` to `requires` or `mguNeeds` if you want LocalSend support to stay optional:

```js
var localsend = require('./mgu_localsend_client');

// Check at runtime whether the user installed LocalSend Service
localsend.isAvailable().then(function (ok) {
    if (!ok) return; // Hide or show "Install LocalSend in Store"

    // Hand off a file from your app's data directory to LocalSend's "Send Files" list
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

## License

Licensed under the **GNU General Public License v3.0 (GPL-3.0)** — see [LICENSE](LICENSE).
