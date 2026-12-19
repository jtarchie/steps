package flydial

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/crypto/curve25519"
	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

var gatewayAddr = netip.MustParseAddr("fdaa:0:1::1")

// fakeGateway speaks the token exchange over a real websocket, then terminates the client's WireGuard in a real wireguard-go device of its own, so the test crosses the whole seam: handshake, provisioned peer, UDP, netstack, TCP.
type fakeGateway struct {
	t        *testing.T
	priv     [32]byte
	udpPort  int
	authSeen chan auth
	dev      *device.Device
	net      *netstack.Net
	refuse   bool
	// lifetime is how long a session is granted for; zero is an hour.
	lifetime time.Duration
	// refreshes counts the in-band refreshes answered, and refuseRefresh answers them with an error.
	refreshes     atomic.Int64
	refuseRefresh bool
	// hangUp closes the websocket under an established session.
	hangUp chan struct{}
}

func newFakeGateway(t *testing.T) *fakeGateway {
	t.Helper()

	g := &fakeGateway{t: t, authSeen: make(chan auth, 1), lifetime: time.Hour, hangUp: make(chan struct{})}
	copy(g.priv[:], []byte("fake-gateway-private-key-32bytes"))
	g.priv[0] &= 248
	g.priv[31] = (g.priv[31] & 127) | 64

	udp, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	g.udpPort = udp.LocalAddr().(*net.UDPAddr).Port
	_ = udp.Close()

	tun, tnet, err := netstack.CreateNetTUN([]netip.Addr{gatewayAddr}, nil, tunnelMTU)
	if err != nil {
		t.Fatal(err)
	}

	g.net = tnet
	g.dev = device.NewDevice(tun, conn.NewDefaultBind(), device.NewLogger(device.LogLevelSilent, ""))

	err = g.dev.IpcSet(fmt.Sprintf("private_key=%s\nlisten_port=%d\n", hex.EncodeToString(g.priv[:]), g.udpPort))
	if err != nil {
		t.Fatal(err)
	}

	err = g.dev.Up()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(g.dev.Close)

	return g
}

func (g *fakeGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = ws.Close() }()

	pub, _ := curve25519.X25519(g.priv[:], curve25519.Basepoint)
	_ = writeFrame(ws, hello{Version: protoVersion, Type: "hello", Pubkey: base64.StdEncoding.EncodeToString(pub), AuthHeader: true})

	var a auth
	if readFrame(ws, &a) != nil {
		return
	}

	a.Token = r.Header.Get("Authorization")
	g.authSeen <- a

	if g.refuse {
		_ = writeFrame(ws, result{Type: "error", Code: "unauthorized", Error: "bad token"})
		return
	}

	clientKey, _ := base64.StdEncoding.DecodeString(a.Pubkey)
	_ = g.dev.IpcSet(fmt.Sprintf("public_key=%s\nallowed_ip=fdaa:0:1::2/128\n", hex.EncodeToString(clientKey)))

	_ = writeFrame(ws, result{Type: "ok", PeerIP: "fdaa:0:1::2", DNS: "fdaa:0:1::3", ExpiresAt: time.Now().Add(g.lifetime).Unix(), Direct: "127.0.0.1"})

	served := make(chan struct{})
	defer close(served)

	go func() {
		select {
		case <-g.hangUp:
			_ = ws.Close()
		case <-served:
		}
	}()

	g.answerRefreshes(ws, r.Header.Get("Authorization"))
}

func (g *fakeGateway) answerRefreshes(ws *websocket.Conn, token string) {
	for {
		var again refresh
		if readFrame(ws, &again) != nil {
			return
		}

		if g.refuseRefresh || again.Type != "refresh" || again.Token != token {
			_ = writeFrame(ws, result{Type: "error", Code: "unauthorized", Error: "bad token"})

			continue
		}

		g.refreshes.Add(1)
		_ = writeFrame(ws, result{Type: "refreshed", ExpiresAt: time.Now().Add(time.Hour).Unix()})
	}
}

func openOn(t *testing.T, g *fakeGateway) *Tunnel {
	t.Helper()

	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)

	tunnel, err := Open(context.Background(), Options{Gateway: "ws" + strings.TrimPrefix(srv.URL, "http"), Authorization: "FlyV1 fm2_test", OrgSlug: "real-slug", udpPort: g.udpPort})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = tunnel.Close() })

	return tunnel
}

func shortPings(t *testing.T) {
	t.Helper()

	previous := pingEvery
	pingEvery = 20 * time.Millisecond

	t.Cleanup(func() { pingEvery = previous })
}

// TestTunnelRefreshesItsSessionBeforeItExpires: the gateway drops a peer at its expiry, minutes after it was granted, and a job outlives that.
func TestTunnelRefreshesItsSessionBeforeItExpires(t *testing.T) {
	g := newFakeGateway(t)
	g.lifetime = 4 * time.Second

	tunnel := openOn(t, g)
	granted := tunnel.ExpiresAt()

	deadline := time.Now().Add(10 * time.Second)
	for g.refreshes.Load() == 0 || !tunnel.ExpiresAt().After(granted) {
		if time.Now().After(deadline) {
			t.Fatalf("after 10s: %d refreshes, expiry %s (granted %s)", g.refreshes.Load(), tunnel.ExpiresAt(), granted)
		}

		time.Sleep(20 * time.Millisecond)
	}

	select {
	case <-tunnel.Dead():
		t.Fatal("a refreshed tunnel reports dead")
	default:
	}
}

// TestTunnelIsDeadOnceARefreshIsRefused: a session nobody will extend ends at its expiry, and a caller has to learn that before dialling through it.
func TestTunnelIsDeadOnceARefreshIsRefused(t *testing.T) {
	g := newFakeGateway(t)
	g.lifetime = 4 * time.Second
	g.refuseRefresh = true

	tunnel := openOn(t, g)

	select {
	case <-tunnel.Dead():
	case <-time.After(10 * time.Second):
		t.Fatal("the tunnel still reports alive 10s after its refresh was refused")
	}
}

// TestTunnelIsDeadOnceTheWebsocketGoes: the gateway forgets the peer when the websocket closes, long before any refresh would notice.
func TestTunnelIsDeadOnceTheWebsocketGoes(t *testing.T) {
	shortPings(t)

	g := newFakeGateway(t)
	tunnel := openOn(t, g)

	close(g.hangUp)

	select {
	case <-tunnel.Dead():
	case <-time.After(10 * time.Second):
		t.Fatal("the tunnel still reports alive 10s after its websocket closed")
	}
}

func TestOpenReachesAServiceBehindTheGateway(t *testing.T) {
	g := newFakeGateway(t)

	ln, err := g.net.ListenTCP(netAddrPort(gatewayAddr, 22))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		_, _ = io.Copy(c, c)
	}()

	srv := httptest.NewServer(g)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	tunnel, err := Open(ctx, Options{Gateway: "ws" + strings.TrimPrefix(srv.URL, "http"), Authorization: "FlyV1 fm2_test", OrgSlug: "real-slug", NetworkName: "steps-net", udpPort: g.udpPort})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tunnel.Close() }()

	assertProvisioned(t, g, tunnel)

	c, err := tunnel.DialContext(ctx, "tcp", net.JoinHostPort(gatewayAddr.String(), "22"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()

	_, err = c.Write([]byte("\xff\x00ping"))
	if err != nil {
		t.Fatal(err)
	}

	buf := make([]byte, 6)
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))

	_, err = io.ReadFull(c, buf)
	if err != nil || string(buf) != "\xff\x00ping" {
		t.Fatalf("echo %q %v", buf, err)
	}
}

func TestOpenReportsARefusal(t *testing.T) {
	g := newFakeGateway(t)
	g.refuse = true

	srv := httptest.NewServer(g)
	defer srv.Close()

	_, err := Open(context.Background(), Options{Gateway: "ws" + strings.TrimPrefix(srv.URL, "http"), Authorization: "x", OrgSlug: "o", udpPort: g.udpPort})
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "bad token") {
		t.Fatalf("err %v", err)
	}
}

func assertProvisioned(t *testing.T, g *fakeGateway, tunnel *Tunnel) {
	t.Helper()

	a := <-g.authSeen
	if a.OrgSlug != "real-slug" || a.Token != "FlyV1 fm2_test" || a.Network != "steps-net" || !a.PSK {
		t.Fatalf("gateway saw org %q token %q network %q psk %t", a.OrgSlug, a.Token, a.Network, a.PSK)
	}

	if tunnel.PeerIP != netip.MustParseAddr("fdaa:0:1::2") {
		t.Fatalf("peer ip %s", tunnel.PeerIP)
	}
}

func netAddrPort(a netip.Addr, port uint16) *net.TCPAddr {
	return net.TCPAddrFromAddrPort(netip.AddrPortFrom(a, port))
}
