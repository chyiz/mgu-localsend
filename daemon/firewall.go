package main

import (
	"bytes"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
)

const nftRuleComment = "mgu-localsend"

// Firewall manages temporary nftables rules for on-demand LocalSend sessions.
// Rules exist ONLY while a session is active and are deleted immediately when idle/stopped.
type Firewall interface {
	Enable() error
	Ensure() error
	Disable() error
}

// NoopFirewall is used for local desktop testing (--no-nft).
type NoopFirewall struct{}

func (NoopFirewall) Enable() error  { return nil }
func (NoopFirewall) Ensure() error  { return nil }
func (NoopFirewall) Disable() error { return nil }

// NFTRunner executes nft commands (replaceable in unit tests).
type NFTRunner func(stdin string, args ...string) (string, error)

func execNFT(stdin string, args ...string) (string, error) {
	bin := "nft"
	if p, err := exec.LookPath("/usr/sbin/nft"); err == nil {
		bin = p
	}
	cmd := exec.Command(bin, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if err != nil {
		return out.String(), fmt.Errorf("nft %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(out.String()))
	}
	return out.String(), nil
}

// NFTFirewall inserts and cleans up scoped rules in the BMW MGU's `table ip filter`.
// Both input and output chains on MGU end in `jump logblocked` (drop), while stock
// stateful rules (`ct state { established, related } accept`, handles 88 & 143 on MGU)
// already permit return traffic for initiated connections. On-demand rules are inserted
// at the top of both chains solely for wlan_bridge + the LocalSend port (53317) + IGMP.
// Peers must use the default LocalSend port 53317 because outbound discovery and transfer
// rules are intentionally scoped to that port.
type NFTFirewall struct {
	mu    sync.Mutex
	iface string
	port  int
	run   NFTRunner
}

// NewNFTFirewall creates a firewall manager targeting iface (default "wlan_bridge") and port (53317).
func NewNFTFirewall(iface string, port int, run NFTRunner) *NFTFirewall {
	if iface == "" {
		iface = "wlan_bridge"
	}
	if port <= 0 {
		port = 53317
	}
	if run == nil {
		run = execNFT
	}
	return &NFTFirewall{iface: iface, port: port, run: run}
}

// Enable removes any stale mgu-localsend rules and atomically inserts the 5 scoped rules.
func (f *NFTFirewall) Enable() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Clean first so rules never duplicate.
	_ = f.disableLocked()
	return f.insertLocked()
}

// Ensure checks if our tagged rules are still present (e.g., after a firewalldz reload)
// and re-inserts them if missing.
func (f *NFTFirewall) Ensure() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	inHandles, err := f.listHandlesLocked("input")
	if err != nil {
		return err
	}
	outHandles, err := f.listHandlesLocked("output")
	if err != nil {
		return err
	}
	if len(inHandles) == 2 && len(outHandles) == 3 {
		return nil
	}
	_ = f.disableLocked()
	return f.insertLocked()
}

// Disable deletes every rule tagged with comment "mgu-localsend" in ip filter input & output.
func (f *NFTFirewall) Disable() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.disableLocked()
}

func (f *NFTFirewall) insertLocked() error {
	// Skip gracefully if the unit has no `table ip filter` (e.g., non-MGU dev Linux host).
	if _, err := f.run("", "list", "table", "ip", "filter"); err != nil {
		return nil
	}
	var b strings.Builder
	q := strconv.Quote(f.iface)
	c := strconv.Quote(nftRuleComment)
	fmt.Fprintf(&b, "insert rule ip filter input iifname %s udp dport %d accept comment %s\n", q, f.port, c)
	fmt.Fprintf(&b, "insert rule ip filter input iifname %s tcp dport %d accept comment %s\n", q, f.port, c)
	fmt.Fprintf(&b, "insert rule ip filter output oifname %s udp dport %d accept comment %s\n", q, f.port, c)
	fmt.Fprintf(&b, "insert rule ip filter output oifname %s tcp dport %d accept comment %s\n", q, f.port, c)
	fmt.Fprintf(&b, "insert rule ip filter output oifname %s ip protocol igmp accept comment %s\n", q, c)
	_, err := f.run(b.String(), "-f", "-")
	return err
}

func (f *NFTFirewall) disableLocked() error {
	var firstErr error
	for _, chain := range []string{"input", "output"} {
		handles, err := f.listHandlesLocked(chain)
		if err != nil {
			continue
		}
		if len(handles) == 0 {
			continue
		}
		var b strings.Builder
		for _, h := range handles {
			fmt.Fprintf(&b, "delete rule ip filter %s handle %s\n", chain, h)
		}
		if _, err := f.run(b.String(), "-f", "-"); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (f *NFTFirewall) listHandlesLocked(chain string) ([]string, error) {
	out, err := f.run("", "-a", "list", "chain", "ip", "filter", chain)
	if err != nil {
		return nil, err
	}
	return parseNFTHandles(out, nftRuleComment), nil
}

// parseNFTHandles extracts handle numbers from `nft -a list chain` lines containing comment "<tag>".
func parseNFTHandles(output, tag string) []string {
	needle := strconv.Quote(tag)
	var handles []string
	for _, line := range strings.Split(output, "\n") {
		if !strings.Contains(line, needle) {
			continue
		}
		fields := strings.Fields(line)
		for i := 0; i < len(fields)-1; i++ {
			if fields[i] == "handle" {
				if _, err := strconv.Atoi(fields[i+1]); err == nil {
					handles = append(handles, fields[i+1])
				}
				break
			}
		}
	}
	return handles
}
