package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	lgmodel "github.com/bethropolis/localgo/pkg/model"
)

func TestNFTFirewallEnableEnsureDisable(t *testing.T) {
	var mu sync.Mutex
	inChain := ""
	outChain := ""
	var inserted []string
	var deleted []string

	mockRunner := func(stdin string, args ...string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		joined := strings.Join(args, " ")
		switch {
		case joined == "list table ip filter":
			return "table ip filter {}", nil
		case joined == "-a list chain ip filter input":
			return inChain, nil
		case joined == "-a list chain ip filter output":
			return outChain, nil
		case joined == "-f -":
			for _, line := range strings.Split(strings.TrimSpace(stdin), "\n") {
				if strings.HasPrefix(line, "insert ") {
					inserted = append(inserted, line)
					if strings.Contains(line, " filter input ") {
						inChain += line + " # handle 101\n"
					}
					if strings.Contains(line, " filter output ") {
						outChain += line + " # handle 201\n"
					}
				} else if strings.HasPrefix(line, "delete ") {
					deleted = append(deleted, line)
					if strings.Contains(line, " filter input ") {
						inChain = ""
					}
					if strings.Contains(line, " filter output ") {
						outChain = ""
					}
				}
			}
			return "", nil
		}
		return "", nil
	}

	fw := NewNFTFirewall("wlan_bridge", 53317, mockRunner)
	if err := fw.Enable(); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if len(inserted) != 5 {
		t.Fatalf("expected 5 nft rules inserted, got %d: %v", len(inserted), inserted)
	}
	if err := fw.Ensure(); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if len(inserted) != 5 {
		t.Fatalf("Ensure unexpectedly re-inserted rules: %d", len(inserted))
	}

	inChain = ""
	outChain = ""
	if err := fw.Ensure(); err != nil {
		t.Fatalf("Ensure after reload: %v", err)
	}
	if len(inserted) != 10 {
		t.Fatalf("expected Ensure to re-insert 5 rules after reload, got total %d", len(inserted))
	}

	if err := fw.Disable(); err != nil {
		t.Fatalf("Disable: %v", err)
	}
	if len(deleted) == 0 || inChain != "" || outChain != "" {
		t.Fatalf("expected all rules deleted, deleted=%v in=%q out=%q", deleted, inChain, outChain)
	}
}

func TestParseARPTable(t *testing.T) {
	sample := `IP address       HW type     Flags       HW address            Mask     Device
160.48.199.16    0x1         0x2         02:00:00:00:00:01     *        vlan73
172.16.222.105   0x1         0x2         02:00:00:00:00:02     *        wlan_bridge
172.16.222.106   0x1         0x2         02:00:00:00:00:03     *        wlan_bridge
172.16.222.107   0x1         0x0         00:00:00:00:00:00     *        wlan_bridge
`
	ips := parseARPTable(sample, "wlan_bridge")
	if len(ips) != 2 || ips[0] != "172.16.222.105" || ips[1] != "172.16.222.106" {
		t.Fatalf("unexpected ARP parse result: %v", ips)
	}
}

func TestDiscoveryBlocksDowngradeHijackAndRefusesHTTPPeers(t *testing.T) {
	dir := t.TempDir()
	d, cleanup := startTestDaemon(t, dir, &spyFirewall{}, newMemNet(), 54638, 0, nil)
	defer cleanup()

	c := newTestRPCClientAs(t, d, PeerIdentity{UID: 12305, GID: 12305, AppID: "localsend"})
	defer c.Close()
	if r := c.call(t, IPCRequest{Op: "start_discovery", DurationSec: 60}); !r.OK {
		t.Fatalf("start_discovery: %+v", r)
	}

	fp := strings.Repeat("AB", 32)
	_ = d.settings.TrustDeviceForApp("localsend", fp, "My iPhone", "iPhone")

	// 1. Register legitimate HTTPS peer.
	d.discovery.RecordDevice(&lgmodel.Device{
		IP:          "172.16.222.105",
		Port:        53317,
		Protocol:    lgmodel.ProtocolTypeHTTPS,
		Alias:       "My iPhone",
		Fingerprint: fp,
	})
	p, ok := d.discovery.GetPeer(fp)
	if !ok || p.Protocol != "https" || p.IP != "172.16.222.105" {
		t.Fatalf("unexpected initial peer: ok=%v peer=%+v", ok, p)
	}

	// 2. Attempt HTTPS -> HTTP downgrade on same fingerprint: must be ignored.
	d.discovery.RecordDevice(&lgmodel.Device{
		IP:          "172.16.222.105",
		Port:        53317,
		Protocol:    lgmodel.ProtocolTypeHTTP,
		Alias:       "My iPhone",
		Fingerprint: fp,
	})
	p, _ = d.discovery.GetPeer(fp)
	if p.Protocol != "https" {
		t.Fatalf("expected HTTPS->HTTP downgrade blocked, got protocol=%q", p.Protocol)
	}

	// 3. Attempt unverified IP hijack on live fingerprinted peer: must be ignored.
	d.discovery.RecordDevice(&lgmodel.Device{
		IP:          "172.16.222.250",
		Port:        53317,
		Protocol:    lgmodel.ProtocolTypeHTTPS,
		Alias:       "Evil Phone",
		Fingerprint: fp,
	})
	p, _ = d.discovery.GetPeer(fp)
	if p.IP != "172.16.222.105" {
		t.Fatalf("expected unverified IP hijack blocked, got ip=%q", p.IP)
	}

	// 4. Plain HTTP peer must NEVER be marked Trusted, and send_file to it must be rejected (403 insecure_peer).
	httpFP := strings.Repeat("CD", 32)
	_ = d.settings.TrustDeviceForApp("localsend", httpFP, "Plain Mac", "macOS")
	d.discovery.RecordDevice(&lgmodel.Device{
		IP:          "172.16.222.106",
		Port:        53317,
		Protocol:    lgmodel.ProtocolTypeHTTP,
		Alias:       "Plain Mac",
		Fingerprint: httpFP,
	})
	for _, peer := range d.discovery.PeersForApp("localsend") {
		if peer.ID == httpFP && peer.Trusted {
			t.Fatalf("plain HTTP peer must never be reported as Trusted")
		}
	}
	sample := filepath.Join(dir, "oap", "oap_12305", "data", "note.txt")
	_ = os.WriteFile(sample, []byte("secret"), 0o640)
	res := c.call(t, IPCRequest{Op: "send_file", PeerID: httpFP, Path: sample})
	if res.OK || res.Status != 403 || res.Code != "insecure_peer" {
		t.Fatalf("expected 403 insecure_peer sending to plain HTTP peer, got %+v", res)
	}
}
