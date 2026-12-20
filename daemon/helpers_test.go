package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	lgdisc "github.com/bethropolis/localgo/pkg/discovery"
	lglogging "github.com/bethropolis/localgo/pkg/logging"
)

type spyFirewall struct {
	mu           sync.Mutex
	enableCount  int
	disableCount int
	active       bool
}

func (f *spyFirewall) Enable() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enableCount++
	f.active = true
	return nil
}

func (f *spyFirewall) Ensure() error { return nil }

func (f *spyFirewall) Disable() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.disableCount++
	f.active = false
	return nil
}

func (f *spyFirewall) isActive() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.active
}

func newMemMTLSClient(t *testing.T, id *Identity, mn *memNet) *http.Client {
	t.Helper()
	certFn, err := id.SecurityContext().ClientCertificateFunc()
	if err != nil {
		t.Fatalf("ClientCertificateFunc: %v", err)
	}
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DialContext: mn.DialContext,
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify:   true,
				GetClientCertificate: certFn,
				MinVersion:           tls.VersionTLS12,
			},
		},
	}
}

func postPrepareUpload(t *testing.T, cl *http.Client, baseURL, alias, fp, fileName string, size int64, fileType string) (int, string, string) {
	t.Helper()
	body := map[string]interface{}{
		"info": map[string]interface{}{
			"alias":       alias,
			"version":     "2.1",
			"deviceModel": "iPhone",
			"deviceType":  "mobile",
			"fingerprint": strings.ToLower(fp),
			"port":        53317,
			"protocol":    "https",
		},
		"files": map[string]interface{}{
			"f1": map[string]interface{}{
				"id":       "f1",
				"fileName": fileName,
				"size":     size,
				"fileType": fileType,
			},
		},
	}
	raw, _ := json.Marshal(body)
	resp, err := cl.Post(baseURL+"/api/localsend/v2/prepare-upload", "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("postPrepareUpload: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode, "", ""
	}
	var parsed struct {
		SessionID string            `json:"sessionId"`
		Files     map[string]string `json:"files"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&parsed)
	return resp.StatusCode, parsed.SessionID, parsed.Files["f1"]
}

func drainEvents(ch chan IPCResponse) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func waitPendingTransferID(t *testing.T, cl *testRPCClient) string {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		sb := cl.call(t, IPCRequest{Op: "state"})
		if sb.State != nil && sb.State.PendingIncoming != nil {
			return sb.State.PendingIncoming.TransferID
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for PendingIncoming prompt")
	return ""
}

func waitTransferDoneEvent(t *testing.T, ch <-chan IPCResponse) IPCResponse {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ev.Type == "transfer_done" {
				return ev
			}
		case <-deadline:
			t.Fatalf("timed out waiting for transfer_done event")
			return IPCResponse{}
		}
	}
}

func waitRevokedEvent(t *testing.T, ch <-chan IPCResponse, wantReason string) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ev.Type == "receive_revoked" {
				if ev.Reason != wantReason {
					t.Fatalf("expected receive_revoked reason %q, got %q", wantReason, ev.Reason)
				}
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for receive_revoked(%s)", wantReason)
		}
	}
}

func assertNoTransferDone(t *testing.T, ch <-chan IPCResponse, who string) {
	t.Helper()
	for {
		select {
		case ev := <-ch:
			if ev.Type == "transfer_done" {
				t.Fatalf("%s unexpectedly received transfer_done: %+v", who, ev)
			}
		default:
			return
		}
	}
}

func waitCondition(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

type memListener struct {
	addr   net.Addr
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *memListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *memListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *memListener) Addr() net.Addr { return l.addr }

type memNet struct {
	mu        sync.Mutex
	listeners map[string]*memListener
}

func newMemNet() *memNet { return &memNet{listeners: map[string]*memListener{}} }

func (m *memNet) Listen(addr string) net.Listener {
	m.mu.Lock()
	defer m.mu.Unlock()
	tcpAddr, _ := net.ResolveTCPAddr("tcp4", addr)
	ln := &memListener{addr: tcpAddr, ch: make(chan net.Conn, 16), closed: make(chan struct{})}
	m.listeners[addr] = ln
	return ln
}

type memStream struct {
	mu           sync.Mutex
	buf          []byte
	closed       bool
	readDeadline time.Time
	notify       chan struct{}
}

func newMemStream() *memStream {
	return &memStream{notify: make(chan struct{}, 1)}
}

func (s *memStream) wake() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *memStream) write(p []byte) (int, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	s.buf = append(s.buf, p...)
	s.mu.Unlock()
	s.wake()
	return len(p), nil
}

func (s *memStream) read(p []byte) (int, error) {
	for {
		s.mu.Lock()
		if len(s.buf) > 0 {
			n := copy(p, s.buf)
			s.buf = s.buf[n:]
			if len(s.buf) == 0 {
				s.buf = nil
			}
			s.mu.Unlock()
			return n, nil
		}
		if s.closed {
			s.mu.Unlock()
			return 0, io.EOF
		}
		dl := s.readDeadline
		s.mu.Unlock()

		if !dl.IsZero() {
			rem := time.Until(dl)
			if rem <= 0 {
				return 0, os.ErrDeadlineExceeded
			}
			timer := time.NewTimer(rem)
			select {
			case <-s.notify:
				timer.Stop()
			case <-timer.C:
				return 0, os.ErrDeadlineExceeded
			}
		} else {
			<-s.notify
		}
	}
}

func (s *memStream) setReadDeadline(t time.Time) {
	s.mu.Lock()
	s.readDeadline = t
	s.mu.Unlock()
	s.wake()
}

func (s *memStream) close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.wake()
}

type bufferedMemConn struct {
	rx, tx *memStream
	laddr  net.Addr
	raddr  net.Addr
}

func newBufferedMemPipe(laddr, raddr net.Addr) (net.Conn, net.Conn) {
	a2b := newMemStream()
	b2a := newMemStream()
	c1 := &bufferedMemConn{rx: b2a, tx: a2b, laddr: laddr, raddr: raddr}
	c2 := &bufferedMemConn{rx: a2b, tx: b2a, laddr: raddr, raddr: laddr}
	return c1, c2
}

func (c *bufferedMemConn) Read(p []byte) (int, error) { return c.rx.read(p) }

func (c *bufferedMemConn) Write(p []byte) (int, error) { return c.tx.write(p) }

func (c *bufferedMemConn) Close() error { c.rx.close(); c.tx.close(); return nil }

func (c *bufferedMemConn) LocalAddr() net.Addr { return c.laddr }

func (c *bufferedMemConn) RemoteAddr() net.Addr { return c.raddr }

func (c *bufferedMemConn) SetReadDeadline(t time.Time) error { c.rx.setReadDeadline(t); return nil }

func (c *bufferedMemConn) SetWriteDeadline(_ time.Time) error { return nil }

func (c *bufferedMemConn) SetDeadline(t time.Time) error { c.rx.setReadDeadline(t); return nil }

func (m *memNet) DialContext(ctx context.Context, _, addr string) (net.Conn, error) {
	m.mu.Lock()
	ln, ok := m.listeners[addr]
	m.mu.Unlock()
	if !ok {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrNotExist}
	}
	c1, c2 := newBufferedMemPipe(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 40000}, ln.addr)
	select {
	case ln.ch <- c2:
		return c1, nil
	case <-ln.closed:
		_ = c1.Close()
		_ = c2.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = c1.Close()
		_ = c2.Close()
		return nil, ctx.Err()
	}
}

func startTestDaemon(t *testing.T, dataDir string, fw Firewall, mn *memNet, port int, idleExit time.Duration, onIdle func()) (*Daemon, func()) {
	t.Helper()
	settings, err := LoadSettingsStore(dataDir)
	if err != nil {
		t.Fatalf("LoadSettingsStore: %v", err)
	}
	settings.mu.Lock()
	settings.cur.MinFreeBytes = 0
	settings.mu.Unlock()

	id, err := LoadOrCreateIdentity(filepath.Join(dataDir, "identity"))
	if err != nil {
		t.Fatalf("LoadOrCreateIdentity: %v", err)
	}
	st, err := NewStorage(dataDir, settings)
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	resolver := &PeerResolver{OAPRoot: filepath.Join(dataDir, "oap"), MainAppUID: 12201, USBRoot: filepath.Join(dataDir, "usb")}

	d := NewDaemon("127.0.0.1", port, idleExit, id, settings, st, fw, resolver, func() {
		if onIdle != nil {
			onIdle()
		}
	})
	d.proto.SetDialContext(mn.DialContext)
	d.discovery.SetDialContext(mn.DialContext)
	d.listenTCPFn = func(bindIP net.IP, p int) (net.Listener, int, error) {
		addr := fmt.Sprintf("%s:%d", bindIP.String(), p)
		return mn.Listen(addr), p, nil
	}
	d.resetIdleTimer()

	return d, func() {
		d.Shutdown()
	}
}

type testRPCClient struct {
	conn    net.Conn
	rd      *bufio.Reader
	mu      sync.Mutex
	replies map[string]chan IPCResponse
	events  chan IPCResponse
	async   bool
}

func ensureTestAppDataDir(t *testing.T, d *Daemon, peer PeerIdentity) {
	t.Helper()
	if peer.UID > 0 && d != nil && d.resolver != nil {
		if err := os.MkdirAll(d.resolver.AppDataDir(peer.UID), 0o750); err != nil {
			t.Fatalf("mkdir test app data dir: %v", err)
		}
	}
}

func newTestRPCClientAs(t *testing.T, d *Daemon, peer PeerIdentity) *testRPCClient {
	t.Helper()
	ensureTestAppDataDir(t, d, peer)
	clientEnd, serverEnd := net.Pipe()
	go d.ServeConn(serverEnd, peer)
	return &testRPCClient{conn: clientEnd, rd: bufio.NewReaderSize(clientEnd, 64*1024)}
}

func newTestRPCClientWithEvents(t *testing.T, d *Daemon, peer PeerIdentity, events chan IPCResponse) *testRPCClient {
	t.Helper()
	ensureTestAppDataDir(t, d, peer)
	clientEnd, serverEnd := net.Pipe()
	go d.ServeConn(serverEnd, peer)
	c := &testRPCClient{
		conn:    clientEnd,
		rd:      bufio.NewReaderSize(clientEnd, 64*1024),
		replies: map[string]chan IPCResponse{},
		events:  events,
		async:   true,
	}
	go func() {
		for {
			line, err := c.rd.ReadString('\n')
			if err != nil {
				return
			}
			var resp IPCResponse
			if err := json.Unmarshal([]byte(line), &resp); err != nil {
				continue
			}
			if resp.Type == "reply" && resp.RID != "" {
				c.mu.Lock()
				ch := c.replies[resp.RID]
				delete(c.replies, resp.RID)
				c.mu.Unlock()
				if ch != nil {
					ch <- resp
				}
				continue
			}
			if c.events != nil {
				select {
				case c.events <- resp:
				default:
				}
			}
		}
	}()
	return c
}

func (c *testRPCClient) Close() { _ = c.conn.Close() }

func (c *testRPCClient) call(t *testing.T, req IPCRequest) IPCResponse {
	t.Helper()
	req.RID = randomID(4)
	raw, _ := json.Marshal(req)
	raw = append(raw, '\n')
	if c.async {
		ch := make(chan IPCResponse, 1)
		c.mu.Lock()
		c.replies[req.RID] = ch
		c.mu.Unlock()
		if _, err := c.conn.Write(raw); err != nil {
			t.Fatalf("rpc write: %v", err)
		}
		select {
		case resp := <-ch:
			return resp
		case <-time.After(5 * time.Second):
			t.Fatalf("rpc read timeout (%s)", req.Op)
			return IPCResponse{}
		}
	}
	if _, err := c.conn.Write(raw); err != nil {
		t.Fatalf("rpc write: %v", err)
	}
	_ = c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		line, err := c.rd.ReadString('\n')
		if err != nil {
			t.Fatalf("rpc read (%s): %v", req.Op, err)
		}
		var resp IPCResponse
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			continue
		}
		if resp.Type == "reply" && resp.RID == req.RID {
			return resp
		}
	}
}

// ProbePeer proactively queries one peer IP:port via HTTP /register for deterministic tests.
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

// SendFiles invokes sendFilesInternal directly for unit tests.
func (p *ProtocolEngine) SendFiles(ctx context.Context, peer PeerInfo, specs []SendSpec, ownerClientID ...string) (ActiveTransfer, error) {
	ownerID := ""
	if len(ownerClientID) > 0 {
		ownerID = ownerClientID[0]
	}
	return p.sendFilesInternal(ctx, peer, specs, ownerID, "", nil)
}

// peerCertFingerprint returns uppercase SHA-256 of the TLS peer certificate if presented.
func peerCertFingerprint(r *http.Request) string {
	if r == nil || r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return ""
	}
	sum := sha256.Sum256(r.TLS.PeerCertificates[0].Raw)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}
