package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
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

// AnnouncePayload is the LocalSend v2.1/v2.2 UDP multicast & /register JSON message.
type AnnouncePayload struct {
	Alias       string `json:"alias"`
	Version     string `json:"version"`
	DeviceModel string `json:"deviceModel,omitempty"`
	DeviceType  string `json:"deviceType,omitempty"`
	Fingerprint string `json:"fingerprint"`
	Port        int    `json:"port"`
	Protocol    string `json:"protocol"`
	Download    bool   `json:"download"`
	Announce    bool   `json:"announce,omitempty"`
}

// Discovery manages on-demand LocalSend peer discovery (UDP multicast + ARP unicast fallback).
// It ONLY runs while an active sharing session is open.
type Discovery struct {
	mu           sync.RWMutex
	iface        string
	localIP      net.IP
	port         int
	identity     *Identity
	settings     *SettingsStore
	httpClient   *http.Client
	arpFile      string
	onPeerChange func()

	udpConn *net.UDPConn
	stopCh  chan struct{}
	wg      sync.WaitGroup
	running bool
	peers   map[string]PeerInfo
}

// NewDiscovery creates a discovery controller (starts stopped until Start() is called).
func NewDiscovery(iface string, port int, identity *Identity, settings *SettingsStore, httpClient *http.Client, onPeerChange func()) *Discovery {
	return &Discovery{
		iface:        iface,
		port:         port,
		identity:     identity,
		settings:     settings,
		httpClient:   httpClient,
		arpFile:      "/proc/net/arp",
		onPeerChange: onPeerChange,
		peers:        map[string]PeerInfo{},
	}
}

// LocalInfo builds our own LocalSend announcement / register payload.
func (d *Discovery) LocalInfo(announce bool) AnnouncePayload {
	cfg := d.settings.Snapshot()
	return AnnouncePayload{
		Alias:       cfg.Alias,
		Version:     "2.1",
		DeviceModel: "BMW iDrive",
		DeviceType:  "headless",
		Fingerprint: d.identity.Fingerprint,
		Port:        d.port,
		Protocol:    "https",
		Download:    false,
		Announce:    announce,
	}
}

// Start opens UDP multicast on localIP and begins listening + initial announce + ARP probe.
func (d *Discovery) Start(localIP net.IP) error {
	d.mu.Lock()
	if d.running {
		d.mu.Unlock()
		return nil
	}
	d.localIP = localIP
	d.peers = map[string]PeerInfo{}
	d.stopCh = make(chan struct{})

	grp := net.ParseIP(LocalSendMulticastIP)
	conn, err := listenMulticastUDP(localIP, grp, d.port)
	if err != nil {
		// Multicast might fail in restricted test sandboxes; continue with HTTP/ARP fallback.
		d.udpConn = nil
	} else {
		d.udpConn = conn
	}
	d.running = true
	stopCh := d.stopCh
	d.mu.Unlock()

	if conn != nil {
		d.wg.Add(1)
		go d.readLoop(conn, stopCh)
	}

	// Periodic sparse re-announce (every 20s) + stale peer pruning ONLY while session is active.
	d.wg.Add(1)
	go d.keepAliveLoop(stopCh)

	// Immediate discovery burst on session start.
	go d.TriggerRefresh()
	return nil
}

// Stop closes UDP multicast, stops background goroutines, and clears ephemeral peer list.
func (d *Discovery) Stop() {
	d.mu.Lock()
	if !d.running {
		d.mu.Unlock()
		return
	}
	d.running = false
	close(d.stopCh)
	conn := d.udpConn
	d.udpConn = nil
	d.peers = map[string]PeerInfo{}
	d.mu.Unlock()

	if conn != nil {
		_ = conn.Close()
	}
	d.wg.Wait()
}

// TriggerRefresh broadcasts one UDP multicast announce AND probes active ARP neighbors on wlan_bridge.
func (d *Discovery) TriggerRefresh() {
	d.mu.RLock()
	running := d.running
	conn := d.udpConn
	iface := d.iface
	localIP := d.localIP
	d.mu.RUnlock()
	if !running {
		return
	}

	if conn != nil {
		d.sendMulticast(conn, true)
	}

	// Unicast fallback: probe live ARP neighbors on wlan_bridge (e.g. CarPlay iPhone 172.16.222.105).
	neighbors := readARPNeighbors(d.arpFile, iface)
	localStr := ""
	if localIP != nil {
		localStr = localIP.String()
	}
	for _, ip := range neighbors {
		if ip == localStr {
			continue
		}
		go d.probeUnicastPeer(ip, d.port)
	}
}

// RecordPeer adds or updates a peer learned via UDP multicast or HTTP /register.
func (d *Discovery) RecordPeer(ip string, msg AnnouncePayload) (PeerInfo, bool) {
	fp := strings.ToUpper(strings.TrimSpace(msg.Fingerprint))
	if fp != "" && fp == d.identity.Fingerprint {
		return PeerInfo{}, false // Ignore self
	}
	if strings.TrimSpace(msg.Alias) == "" {
		msg.Alias = ip
	}
	port := msg.Port
	if port <= 0 {
		port = LocalSendDefaultPort
	}
	proto := strings.ToLower(strings.TrimSpace(msg.Protocol))
	if proto != "http" && proto != "https" {
		proto = "https"
	}
	id := fp
	if id == "" {
		id = fmt.Sprintf("%s:%d", ip, port)
	}

	peer := PeerInfo{
		ID:          id,
		IP:          ip,
		Port:        port,
		Protocol:    proto,
		Alias:       strings.TrimSpace(msg.Alias),
		Version:     strings.TrimSpace(msg.Version),
		DeviceModel: strings.TrimSpace(msg.DeviceModel),
		DeviceType:  strings.TrimSpace(msg.DeviceType),
		Fingerprint: fp,
		Download:    msg.Download,
		Trusted:     d.settings.IsTrusted(fp),
		LastSeen:    time.Now().UnixMilli(),
	}

	d.mu.Lock()
	if !d.running {
		d.mu.Unlock()
		return peer, false
	}
	prev, existed := d.peers[id]
	d.peers[id] = peer
	changed := !existed || prev.Alias != peer.Alias || prev.IP != peer.IP || prev.Port != peer.Port || prev.Protocol != peer.Protocol || prev.Trusted != peer.Trusted
	d.mu.Unlock()

	if changed && d.onPeerChange != nil {
		d.onPeerChange()
	}
	return peer, true
}

// Peers returns currently known peers sorted by alias.
func (d *Discovery) Peers() []PeerInfo {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]PeerInfo, 0, len(d.peers))
	for _, p := range d.peers {
		p.Trusted = d.settings.IsTrusted(p.Fingerprint)
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Alias) < strings.ToLower(out[j].Alias)
	})
	return out
}

// GetPeer retrieves one peer by ID (fingerprint or ip:port).
func (d *Discovery) GetPeer(id string) (PeerInfo, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	p, ok := d.peers[id]
	if ok {
		p.Trusted = d.settings.IsTrusted(p.Fingerprint)
	}
	return p, ok
}

func (d *Discovery) readLoop(conn *net.UDPConn, stopCh <-chan struct{}) {
	defer d.wg.Done()
	buf := make([]byte, 4096)
	for {
		_ = conn.SetReadDeadline(time.Now().Add(1 * time.Second))
		n, addr, err := conn.ReadFromUDP(buf)
		select {
		case <-stopCh:
			return
		default:
		}
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		if n == 0 || addr == nil {
			continue
		}
		var msg AnnouncePayload
		if json.Unmarshal(buf[:n], &msg) != nil {
			continue
		}
		peer, ok := d.RecordPeer(addr.IP.String(), msg)
		if !ok {
			continue
		}
		// LocalSend v2: when another peer broadcasts announce=true, reply via HTTP /register
		// (falling back to UDP announce=false) so it discovers us immediately.
		if msg.Announce {
			go d.replyToPeer(peer, conn)
		}
	}
}

func (d *Discovery) keepAliveLoop(stopCh <-chan struct{}) {
	defer d.wg.Done()
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			d.pruneStale(90 * time.Second)
			d.mu.RLock()
			conn := d.udpConn
			d.mu.RUnlock()
			if conn != nil {
				d.sendMulticast(conn, true)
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

func (d *Discovery) sendMulticast(conn *net.UDPConn, announce bool) {
	raw, err := json.Marshal(d.LocalInfo(announce))
	if err != nil {
		return
	}
	dst := &net.UDPAddr{IP: net.ParseIP(LocalSendMulticastIP), Port: d.port}
	_, _ = conn.WriteToUDP(raw, dst)
}

func (d *Discovery) replyToPeer(peer PeerInfo, conn *net.UDPConn) {
	if err := d.postRegister(peer.Protocol, peer.IP, peer.Port); err != nil && conn != nil {
		// Fallback to UDP multicast reply with announce=false
		d.sendMulticast(conn, false)
	}
}

func (d *Discovery) probeUnicastPeer(ip string, port int) {
	// Try HTTPS first (LocalSend default), then HTTP fallback.
	if err := d.postRegister("https", ip, port); err != nil {
		_ = d.postRegister("http", ip, port)
	}
}

func (d *Discovery) postRegister(proto, ip string, port int) error {
	payload, err := json.Marshal(d.LocalInfo(false))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	url := fmt.Sprintf("%s://%s:%d/api/localsend/v2/register", proto, ip, port)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("register HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if err != nil {
		return err
	}
	var peerMsg AnnouncePayload
	if err := json.Unmarshal(body, &peerMsg); err != nil {
		return err
	}
	if peerMsg.Port <= 0 {
		peerMsg.Port = port
	}
	if peerMsg.Protocol == "" {
		peerMsg.Protocol = proto
	}
	d.RecordPeer(ip, peerMsg)
	return nil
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
