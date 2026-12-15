package main

import (
	"context"
	"fmt"
	"net"
	"syscall"
)

const (
	LocalSendMulticastIP = "224.0.0.167"
	LocalSendDefaultPort = 53317
)

// listenMulticastUDP binds a UDP4 socket on :port, joins groupIP on localIP,
// and explicitly sets IP_MULTICAST_IF = localIP so multicast packets egress
// over wlan_bridge instead of BMW MGU's default `224.0.0.0/4 dev vlan73` route.
func listenMulticastUDP(localIP net.IP, groupIP net.IP, port int) (*net.UDPConn, error) {
	ip4 := localIP.To4()
	grp4 := groupIP.To4()
	if ip4 == nil || grp4 == nil {
		return nil, fmt.Errorf("IPv4 address required for multicast")
	}

	var ctrlErr error
	lc := net.ListenConfig{
		Control: func(network, address string, c syscall.RawConn) error {
			return c.Control(func(fd uintptr) {
				_ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
				setReusePort(int(fd))

				var mreq syscall.IPMreq
				copy(mreq.Multiaddr[:], grp4)
				copy(mreq.Interface[:], ip4)
				if err := syscall.SetsockoptIPMreq(int(fd), syscall.IPPROTO_IP, syscall.IP_ADD_MEMBERSHIP, &mreq); err != nil {
					ctrlErr = fmt.Errorf("IP_ADD_MEMBERSHIP %s on %s: %w", grp4, ip4, err)
					return
				}

				var ifAddr [4]byte
				copy(ifAddr[:], ip4)
				if err := syscall.SetsockoptInet4Addr(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_IF, ifAddr); err != nil {
					ctrlErr = fmt.Errorf("IP_MULTICAST_IF %s: %w", ip4, err)
					return
				}
				_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_TTL, 2)
				_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_LOOP, 0)
			})
		},
	}

	pc, err := lc.ListenPacket(context.Background(), "udp4", fmt.Sprintf("0.0.0.0:%d", port))
	if err != nil {
		return nil, fmt.Errorf("listen udp4 :%d: %w", port, err)
	}
	if ctrlErr != nil {
		_ = pc.Close()
		return nil, ctrlErr
	}
	udpConn, ok := pc.(*net.UDPConn)
	if !ok {
		_ = pc.Close()
		return nil, fmt.Errorf("unexpected packet conn type")
	}
	return udpConn, nil
}
