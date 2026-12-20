package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

func main() {
	sockPath := flag.String("socket", "/run/mgu-localsend/localsend.sock", "Unix socket path (when not systemd socket-activated)")
	dataDir := flag.String("data-dir", "/var/opt/mgu-localsend", "Persistent data directory for identity, settings, and temporary transfer staging")
	iface := flag.String("iface", "wlan_bridge", "Network interface for LocalSend traffic")
	port := flag.Int("port", LocalSendDefaultPort, "LocalSend TCP/UDP port (default 53317)")
	oapRoot := flag.String("oap-root", "/var/opt/public/oap", "BMW OAP apps root directory")
	usbRoot := flag.String("usb-root", "/media", "USB drives mount root")
	idleExit := flag.Duration("idle-exit", 30*time.Second, "Auto-exit cleanly after this idle period (0 disables)")
	noNFT := flag.Bool("no-nft", false, "Skip nftables management (for local desktop testing)")
	showVersion := flag.Bool("version", false, "Print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(DaemonVersion)
		return
	}

	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("mgu-localsend: ")

	settings, err := LoadSettingsStore(*dataDir)
	if err != nil {
		log.Fatalf("load settings: %v", err)
	}
	InitDaemonLogger(*dataDir, settings.Snapshot().DebugLog)
	identity, err := LoadOrCreateIdentity(filepath.Join(*dataDir, "identity"))
	if err != nil {
		log.Fatalf("load identity: %v", err)
	}
	storage, err := NewStorage(*dataDir, settings)
	if err != nil {
		log.Fatalf("init storage: %v", err)
	}

	var fw Firewall = NoopFirewall{}
	if !*noNFT {
		fw = NewNFTFirewall(*iface, *port, nil)
		// Clear any stale rules left behind by a prior abrupt power cut.
		_ = fw.Disable()
	}

	resolver := &PeerResolver{
		OAPRoot:       *oapRoot,
		MainAppUID:    DefaultMainAppUID,
		USBRoot:       *usbRoot,
		DaemonDataDir: *dataDir,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	d := NewDaemon(*iface, *port, *idleExit, identity, settings, storage, fw, resolver, func() {
		cancel()
	})

	ln, activated, err := openUnixListener(*sockPath)
	if err != nil {
		log.Fatalf("open unix socket: %v", err)
	}
	defer func() {
		_ = ln.Close()
		if !activated {
			_ = os.Remove(*sockPath)
		}
	}()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		log.Printf("received %s; shutting down", sig)
		cancel()
	}()

	dlog.Infof("started v%s (alias=%q, socket-activated=%v, idle-exit=%s, debugLog=%v)",
		DaemonVersion, settings.Snapshot().Alias, activated, *idleExit, settings.Snapshot().DebugLog)
	if err := d.ServeUnix(ctx, ln); err != nil {
		dlog.Errorf("serve error: %v", err)
	}
	d.Shutdown()
	dlog.Infof("stopped cleanly")
}

// openUnixListener adopts systemd's passed listening FD (LISTEN_FDS=1, fd 3) when socket-activated,
// or creates a new Unix domain socket at sockPath when launched directly.
func openUnixListener(sockPath string) (*net.UnixListener, bool, error) {
	if listenPID, err := strconv.Atoi(os.Getenv("LISTEN_PID")); err == nil && listenPID == os.Getpid() {
		if fds, err := strconv.Atoi(os.Getenv("LISTEN_FDS")); err == nil && fds >= 1 {
			_ = os.Unsetenv("LISTEN_PID")
			_ = os.Unsetenv("LISTEN_FDS")
			f := os.NewFile(3, "systemd-localsend-sock")
			if f != nil {
				ln, err := net.FileListener(f)
				_ = f.Close()
				if err != nil {
					return nil, false, fmt.Errorf("systemd FileListener: %w", err)
				}
				uln, ok := ln.(*net.UnixListener)
				if !ok {
					_ = ln.Close()
					return nil, false, fmt.Errorf("systemd fd 3 is not a unix socket")
				}
				// Preserve systemd's socket path when closing the adopted listener.
				uln.SetUnlinkOnClose(false)
				return uln, true, nil
			}
		}
	}

	if err := os.MkdirAll(filepath.Dir(sockPath), 0o755); err != nil {
		return nil, false, err
	}
	_ = os.Remove(sockPath)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"})
	if err != nil {
		return nil, false, err
	}
	_ = os.Chmod(sockPath, 0o660)
	return ln, false, nil
}
