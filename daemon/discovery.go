package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	lgconfig "github.com/bethropolis/localgo/pkg/config"
	lgdisc "github.com/bethropolis/localgo/pkg/discovery"
	lglogging "github.com/bethropolis/localgo/pkg/logging"
	lgmodel "github.com/bethropolis/localgo/pkg/model"
)

const (
	LocalSendMulticastIP = "224.0.0.167"
	LocalSendDefaultPort = 53317
	LocalSendProtocolVer = lgconfig.ProtocolVersion
)

// PeerInfo describes a discovered LocalSend peer on the car Wi-Fi network.
type PeerInfo struct {
	ID          string `json:"id"` // normalized uppercase fingerprint (or ip:port fallback)
	IP          string `json:"ip"`
	Port        int    `json:"port"`
	Protocol    string `json:"protocol"` // "https" or "http"
	Alias       string `json:"alias"`
	Version     string `json:"version"`
	DeviceModel string `json:"deviceModel,omitempty"`
	DeviceType  string `json:"deviceType,omitempty"`
	Fingerprint string `json:"fingerprint"`
	Download    bool   `json:"download"`
	Trusted     bool   `json:"trusted"`
	LastSeen    int64  `json:"lastSeen"`
}

// Discovery manages on-demand LocalSend peer discovery using localgo's multicast
// and HTTP discovery engines plus BMW MGU /proc/net/arp neighbor probing.
// It ONLY runs while an active sharing session is open.
type Discovery struct {
	mu           sync.RWMutex
	iface        string
	localIP      net.IP
	port         int
	identity     *Identity
	settings     *SettingsStore
	arpFile      string
	onPeerChange func()
	dialContext  func(ctx context.Context, network, addr string) (net.Conn, error)

	multicast   *lgdisc.MulticastDiscovery
	httpDisc    *lgdisc.HTTPDiscovery
	cancel      context.CancelFunc
	wg          sync.WaitGroup
	running     bool
	deviceModel string
	peers       map[string]PeerInfo
	peerNotify  chan struct{} // closed & replaced under mu whenever peers change or Stop runs
}

// NewDiscovery creates a discovery controller (starts stopped until Start() is called).
func NewDiscovery(iface string, port int, identity *Identity, settings *SettingsStore, onPeerChange func()) *Discovery {
	if fn, err := identity.SecurityContext().ClientCertificateFunc(); err == nil {
		lgdisc.SetClientCertificate(fn)
	}
	return &Discovery{
		iface:        iface,
		port:         port,
		identity:     identity,
		settings:     settings,
		arpFile:      "/proc/net/arp",
		onPeerChange: onPeerChange,
		deviceModel:  "BMW iDrive",
		peers:        map[string]PeerInfo{},
		peerNotify:   make(chan struct{}),
	}
}

// wakePeerWaitersLocked broadcasts to all WaitForPeer goroutines. Caller must hold d.mu.
func (d *Discovery) wakePeerWaitersLocked() {
	if d.peerNotify != nil {
		close(d.peerNotify)
	}
	d.peerNotify = make(chan struct{})
}

// SetDialContext overrides the outbound dialer used for HTTP /register discovery (used in tests).
func (d *Discovery) SetDialContext(fn func(ctx context.Context, network, addr string) (net.Conn, error)) {
	d.mu.Lock()
	d.dialContext = fn
	d.mu.Unlock()
}

// SetDeviceModel updates the advertised LocalSend deviceModel (e.g. "BMW · Cluster Metrics"
// while an app holds the active receive lease, or "BMW iDrive" otherwise).
func (d *Discovery) SetDeviceModel(model string) {
	clean := strings.TrimSpace(model)
	if clean == "" {
		clean = "BMW iDrive"
	}
	d.mu.Lock()
	changed := d.deviceModel != clean
	d.deviceModel = clean
	running := d.running
	d.mu.Unlock()
	if changed && running {
		go d.TriggerRefresh()
	}
}

func (d *Discovery) currentAdvertised() (string, int) {
	d.mu.RLock()
	m := d.deviceModel
	port := d.port
	d.mu.RUnlock()
	if m == "" {
		m = "BMW iDrive"
	}
	return m, port
}

func (d *Discovery) buildMulticastDto(announce bool) lgmodel.MulticastDto {
	m, port := d.currentAdvertised()
	return d.buildMulticastDtoWithModel(announce, m, port)
}

func (d *Discovery) buildMulticastDtoWithModel(announce bool, modelName string, port int) lgmodel.MulticastDto {
	cfg := d.settings.Snapshot()
	if modelName == "" {
		modelName = "BMW iDrive"
	}
	return lgmodel.MulticastDto{
		Alias:       cfg.Alias,
		Version:     LocalSendProtocolVer,
		DeviceModel: &modelName,
		DeviceType:  lgmodel.DeviceTypeHeadless,
		Fingerprint: strings.ToLower(d.identity.Fingerprint),
		Port:        port,
		Protocol:    lgmodel.ProtocolTypeHTTPS,
		Download:    false,
		Announce:    announce,
	}
}

func (d *Discovery) buildRegisterDto() lgmodel.RegisterDto {
	m, port := d.currentAdvertised()
	return d.buildRegisterDtoWithModel(m, port)
}

func (d *Discovery) buildRegisterDtoWithModel(modelName string, port int) lgmodel.RegisterDto {
	cfg := d.settings.Snapshot()
	if modelName == "" {
		modelName = "BMW iDrive"
	}
	return lgmodel.RegisterDto{
		Alias:       cfg.Alias,
		Version:     LocalSendProtocolVer,
		DeviceModel: &modelName,
		DeviceType:  lgmodel.DeviceTypeHeadless,
		Fingerprint: strings.ToLower(d.identity.Fingerprint),
		Port:        port,
		Protocol:    lgmodel.ProtocolTypeHTTPS,
		Download:    false,
	}
}

// Start opens localgo UDP multicast (pinned to wlan_bridge via IP_MULTICAST_IF)
// and begins initial announcement + /proc/net/arp neighbor probing.
func (d *Discovery) Start(localIP net.IP, port int) error {
	d.mu.Lock()
	if d.running {
		d.mu.Unlock()
		return nil
	}
	if port > 0 {
		d.port = port
	}
	d.localIP = localIP
	d.peers = map[string]PeerInfo{}

	if fn, err := d.identity.SecurityContext().ClientCertificateFunc(); err == nil {
		lgdisc.SetClientCertificate(fn)
	}

	ctx, cancel := context.WithCancel(context.Background())
	d.cancel = cancel

	logger := lglogging.NewQuiet()
	httpCfg := &lgdisc.HTTPDiscoveryConfig{
		RequestTimeout: 2500 * time.Millisecond,
		DialContext:    d.dialContext,
	}
	httpDisc := lgdisc.NewHTTPDiscovery(httpCfg, d.buildRegisterDtoWithModel(d.deviceModel, d.port), nil, logger)
	d.httpDisc = httpDisc

	mcCfg := lgdisc.DefaultMulticastConfig()
	mcCfg.Port = d.port
	mcCfg.MulticastAddr = fmt.Sprintf("%s:%d", LocalSendMulticastIP, d.port)
	if d.iface != "" && net.ParseIP(d.iface) == nil {
		mcCfg.InterfaceName = d.iface
	}
	mc := lgdisc.NewMulticastDiscovery(mcCfg, d.buildMulticastDtoWithModel(false, d.deviceModel, d.port), logger)
	mc.SetHTTPDiscoverer(httpDisc)
	mc.AddDeviceHandler(func(dev *lgmodel.Device) {
		d.RecordDevice(dev)
	})
	if err := mc.StartListening(ctx); err != nil {
		// Multicast may be unavailable in restricted sandboxes; continue with HTTP/ARP discovery.
		dlog.Debugf("discovery multicast unavailable on iface=%s: %v (continuing with HTTP/ARP)", d.iface, err)
		d.multicast = nil
	} else {
		d.multicast = mc
	}

	d.running = true
	d.mu.Unlock()

	d.wg.Add(1)
	go d.keepAliveLoop(ctx)

	go d.TriggerRefresh()
	return nil
}

// Stop closes localgo multicast sockets, stops background goroutines, and clears ephemeral peers.
func (d *Discovery) Stop() {
	d.mu.Lock()
	if !d.running {
		d.mu.Unlock()
		return
	}
	d.running = false
	cancel := d.cancel
	mc := d.multicast
	d.cancel = nil
	d.multicast = nil
	d.httpDisc = nil
	d.peers = map[string]PeerInfo{}
	d.wakePeerWaitersLocked()
	d.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if mc != nil {
		mc.Stop()
	}
	d.wg.Wait()
}

// TriggerRefresh updates our alias DTO, broadcasts a multicast announcement,
// and probes active /proc/net/arp neighbors on wlan_bridge via HTTP /register.
func (d *Discovery) TriggerRefresh() {
	d.mu.RLock()
	running := d.running
	mc := d.multicast
	httpDisc := d.httpDisc
	iface := d.iface
	localIP := d.localIP
	port := d.port
	d.mu.RUnlock()
	if !running {
		return
	}

	if mc != nil {
		mc.SetDto(d.buildMulticastDto(false))
		_ = mc.SendDiscoveryAnnouncement()
	}

	// Unicast fallback: probe live ARP neighbors on wlan_bridge (e.g. CarPlay iPhone 172.16.222.105).
	if httpDisc != nil {
		neighbors := readARPNeighbors(d.arpFile, iface)
		dlog.Debugf("discovery refresh iface=%s arpNeighbors=%d", iface, len(neighbors))
		localStr := ""
		if localIP != nil {
			localStr = localIP.String()
		}
		for _, ipStr := range neighbors {
			if ipStr == localStr {
				continue
			}
			go d.probeUnicastPeer(ipStr, port)
		}
	}
}

func (d *Discovery) probeUnicastPeer(ipStr string, port int) {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return
	}
	d.mu.RLock()
	httpDisc := d.httpDisc
	d.mu.RUnlock()
	if httpDisc == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	if dev, err := httpDisc.FetchDeviceInfo(ctx, ip, port); err == nil && dev != nil {
		d.RecordDevice(dev)
	}
}

// ProbePeer proactively queries one peer IP:port via HTTP /register (useful for tests & manual probes).
func (d *Discovery) ProbePeer(proto, ipStr string, port int) error {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return fmt.Errorf("invalid ip %q", ipStr)
	}
	d.mu.RLock()
	httpDisc := d.httpDisc
	d.mu.RUnlock()
	if httpDisc == nil {
		return fmt.Errorf("discovery not active")
	}
	// Refresh our DTO in case alias changed.
	httpCfg := &lgdisc.HTTPDiscoveryConfig{
		RequestTimeout: 2500 * time.Millisecond,
		DialContext:    d.dialContext,
	}
	hd := lgdisc.NewHTTPDiscovery(httpCfg, d.buildRegisterDto(), nil, lglogging.NewQuiet())
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	dev, err := hd.RegisterWithDevice(ctx, ip, port, proto)
	if err != nil {
		return err
	}
	d.RecordDevice(dev)
	return nil
}

// RecordDevice records a peer discovered via localgo multicast or HTTP /register.
func (d *Discovery) RecordDevice(dev *lgmodel.Device) (PeerInfo, bool) {
	if dev == nil {
		return PeerInfo{}, false
	}
	fp := strings.ToUpper(strings.TrimSpace(dev.Fingerprint))
	if fp != "" && fp == d.identity.Fingerprint {
		return PeerInfo{}, false // Ignore self
	}
	alias := sanitizeDisplayLabel(dev.Alias, 40)
	if alias == "" {
		alias = dev.IP
	}
	port := dev.Port
	if port <= 0 {
		port = LocalSendDefaultPort
	}
	proto := strings.ToLower(strings.TrimSpace(string(dev.Protocol)))
	if proto != "http" && proto != "https" {
		proto = "https"
	}
	id := fp
	if id == "" {
		id = fmt.Sprintf("%s:%d", dev.IP, port)
	}
	modelStr := ""
	if dev.DeviceModel != nil {
		modelStr = sanitizeDisplayLabel(*dev.DeviceModel, 48)
	}

	nowMs := time.Now().UnixMilli()
	peer := PeerInfo{
		ID:          id,
		IP:          dev.IP,
		Port:        port,
		Protocol:    proto,
		Alias:       alias,
		Version:     sanitizeDisplayLabel(dev.Version, 16),
		DeviceModel: modelStr,
		DeviceType:  sanitizeDisplayLabel(string(dev.DeviceType), 24),
		Fingerprint: fp,
		Download:    dev.Download,
		LastSeen:    nowMs,
	}

	d.mu.Lock()
	if !d.running {
		d.mu.Unlock()
		return peer, false
	}
	prev, existed := d.peers[id]
	if existed {
		// Block HTTPS -> HTTP protocol downgrade for an existing peer.
		if prev.Protocol == "https" && peer.Protocol != "https" {
			d.mu.Unlock()
			dlog.Warnf("discovery ignored protocol downgrade for peer %s (%s -> %s)", id, prev.Protocol, peer.Protocol)
			return prev, false
		}
		// Block unverified IP hijack for a live fingerprinted peer (same fingerprint from a different IP).
		if fp != "" && prev.IP != "" && peer.IP != "" && prev.IP != peer.IP && (nowMs-prev.LastSeen) < 90*1000 {
			d.mu.Unlock()
			dlog.Warnf("discovery ignored unverified IP change for peer %s (%s -> %s)", id, prev.IP, peer.IP)
			return prev, false
		}
	}
	d.peers[id] = peer
	changed := !existed || prev.Alias != peer.Alias || prev.IP != peer.IP || prev.Port != peer.Port || prev.Protocol != peer.Protocol || prev.DeviceModel != peer.DeviceModel
	if changed {
		d.wakePeerWaitersLocked()
	}
	d.mu.Unlock()

	if changed && d.onPeerChange != nil {
		d.onPeerChange()
	}
	return peer, true
}

// Peers returns currently known peers sorted by alias (without per-app trust flags).
func (d *Discovery) Peers() []PeerInfo {
	return d.PeersForApp("")
}

// PeersForApp returns currently known peers sorted by alias, projecting Trusted strictly for appID.
func (d *Discovery) PeersForApp(appID string) []PeerInfo {
	d.mu.RLock()
	out := make([]PeerInfo, 0, len(d.peers))
	for _, p := range d.peers {
		out = append(out, p)
	}
	d.mu.RUnlock()

	for i := range out {
		out[i].Trusted = appID != "" && out[i].Protocol == "https" && out[i].Fingerprint != "" && d.settings.IsTrustedForApp(appID, out[i].Fingerprint)
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Alias) < strings.ToLower(out[j].Alias)
	})
	return out
}

// GetPeer retrieves one peer by ID (fingerprint or ip:port).
func (d *Discovery) GetPeer(id string) (PeerInfo, bool) {
	d.mu.RLock()
	p, ok := d.peers[id]
	d.mu.RUnlock()
	return p, ok
}

// WaitForPeer blocks until peerID appears in the discovery table, discovery stops, or ctx finishes.
func (d *Discovery) WaitForPeer(ctx context.Context, peerID string) (PeerInfo, bool) {
	for {
		d.mu.RLock()
		if p, ok := d.peers[peerID]; ok {
			d.mu.RUnlock()
			return p, true
		}
		if !d.running {
			d.mu.RUnlock()
			return PeerInfo{}, false
		}
		ch := d.peerNotify
		d.mu.RUnlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return d.GetPeer(peerID)
		}
	}
}

func (d *Discovery) keepAliveLoop(ctx context.Context) {
	defer d.wg.Done()
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.pruneStale(90 * time.Second)
			d.mu.RLock()
			mc := d.multicast
			d.mu.RUnlock()
			if mc != nil {
				mc.SetDto(d.buildMulticastDto(false))
				_ = mc.SendDiscoveryAnnouncement()
			}
		}
	}
}

func (d *Discovery) pruneStale(maxAge time.Duration) {
	cutoff := time.Now().Add(-maxAge).UnixMilli()
	d.mu.Lock()
	changed := false
	for id, p := range d.peers {
		if p.LastSeen < cutoff {
			delete(d.peers, id)
			changed = true
		}
	}
	d.mu.Unlock()
	if changed && d.onPeerChange != nil {
		d.onPeerChange()
	}
}

// readARPNeighbors parses Linux /proc/net/arp for reachable IPv4 hosts on iface.
func readARPNeighbors(arpPath, iface string) []string {
	raw, err := os.ReadFile(arpPath)
	if err != nil {
		return nil
	}
	return parseARPTable(string(raw), iface)
}

func parseARPTable(text, iface string) []string {
	var ips []string
	seen := map[string]struct{}{}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if i == 0 {
			continue // header
		}
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		ip, flags, mac, dev := fields[0], fields[2], fields[3], fields[5]
		if iface != "" && dev != iface {
			continue
		}
		if flags == "0x0" || mac == "00:00:00:00:00:00" {
			continue
		}
		if parsed := net.ParseIP(ip); parsed == nil || parsed.To4() == nil {
			continue
		}
		if _, dup := seen[ip]; dup {
			continue
		}
		seen[ip] = struct{}{}
		ips = append(ips, ip)
	}
	return ips
}

// resolveInterfaceIPv4 returns the first non-loopback IPv4 address on ifaceName.
// If ifaceName is "lo" or "127.0.0.1", returns 127.0.0.1 (for tests).
func resolveInterfaceIPv4(ifaceName string) (net.IP, error) {
	if ip := net.ParseIP(ifaceName); ip != nil && ip.To4() != nil {
		return ip.To4(), nil
	}
	if ifaceName == "lo" || ifaceName == "lo0" {
		return net.IPv4(127, 0, 0, 1), nil
	}
	iface, err := net.InterfaceByName(ifaceName)
	if err != nil {
		return nil, fmt.Errorf("interface %s not available: %w", ifaceName, err)
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return nil, err
	}
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip4 := ip.To4(); ip4 != nil {
			return ip4, nil
		}
	}
	return nil, fmt.Errorf("no IPv4 address on %s", ifaceName)
}
