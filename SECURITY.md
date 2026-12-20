# Security Policy

## Scope

MGU LocalSend consists of:

1. **`mgu-localsend` service** — a socket-activated Go service on BMW MGU (Linux 4.14 / systemd 237) that manages temporary `wlan_bridge` nftables rules, LocalSend v2.2 TLS networking, and per-app file delivery.
2. **`localsend` app** — an unprivileged BMW iDrive 7 OAP Node 8 application communicating with the service over `/run/mgu-localsend/localsend.sock`.
3. **`client/mgu_localsend_client.js`** — an embeddable Node 8 IPC client for third-party BMW iDrive apps.

Because the service handles untrusted wireless network peers and holds limited elevated capabilities (`CAP_NET_ADMIN`, `CAP_CHOWN`, `CAP_DAC_OVERRIDE`, `CAP_DAC_READ_SEARCH`), vulnerabilities in IPC authentication, file sandboxing, network handling, or systemd confinement are treated as high priority.

## Security Architecture Summary

- **Least-privilege service confinement:** `mgu-localsend.service` runs with `NoNewPrivileges=yes`, `ProtectSystem=strict`, `ReadWritePaths=/var/opt/mgu-localsend /var/opt/public/oap`, `ProtectHome=yes`, `ProtectKernelTunables=yes`, `ProtectControlGroups=yes`, `RestrictAddressFamilies=AF_UNIX AF_INET AF_NETLINK`, and a 4-capability `CapabilityBoundingSet`.
- **On-demand attack surface:** Zero service process runs when idle; no TCP/UDP port is open and no `wlan_bridge` firewall rule is installed unless an app holds an active discovery or receive lease. `ExecStopPost` removes firewall rules even after an abrupt crash or `SIGKILL`.
- **Kernel-authenticated per-app sandboxes:** IPC clients are identified via `SO_PEERCRED` / `SO_PEERGROUPS`. Received files are delivered exclusively inside each app's own `os.Root`-confined data directory with non-overwriting atomic links (`O_EXCL` / `Root.Link`), and outbound sends open and pin validated file descriptors once via `os.Root` to prevent symlink-swap races.
- **Wireless peer protections:** Inbound uploads require an active receive lease and explicit approval (**Accept Once**, **Accept & Trust**, or **Decline**), unless the sender's TLS certificate fingerprint is already in the receiving app's trusted list and auto-accept is enabled. Outbound transfers require HTTPS with TLS certificate fingerprint pinning; HTTP downgrade and unverified IP hijacking in the peer table are blocked.

## Reporting a Vulnerability

Please report security vulnerabilities **privately** using GitHub Security Advisories:

- https://github.com/chyiz/mgu-localsend/security/advisories/new

Please do **not** open public GitHub issues for suspected security bugs. Include a clear description of the issue, affected version(s), and reproduction steps. We will acknowledge receipt and coordinate a fix before public disclosure.
