// Package flydial is a port of flyctl's token-gateway WireGuard client (wg/token.go, Apache-2.0, the only client of an unspecified protocol), so a Fly API token alone reaches a Machine's private address.
package flydial

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/crypto/curve25519"
	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

// DefaultGateway is Fly's token gateway, as flyctl names it.
const DefaultGateway = "wss://gateway.machines.dev/"

const (
	protoVersion    = 1
	maxControlFrame = 64 * 1024
	gatewayUDPPort  = 51820
	tunnelMTU       = 1420
)

// ErrNoDirect is a provision with no direct UDP address, which would need WireGuard relayed over the websocket; this package does not speak the relay.
var ErrNoDirect = errors.New("flydial: gateway gave no direct address")

// ErrRefused is the gateway turning the token or org down.
var ErrRefused = errors.New("flydial: gateway refused")

var errMalformed = errors.New("flydial: malformed gateway frame")

// Options names who is asking and for which network.
type Options struct {
	// Gateway is the websocket URL; empty means DefaultGateway.
	Gateway string
	// Authorization is the macaroon header the gateway verifies (fly-go's tokens.FlapsHeader form).
	Authorization string
	// OrgSlug is the organization's real slug; the gateway does not resolve the "personal" alias.
	OrgSlug string
	// NetworkName is the private network to join; empty is the organization's default one.
	NetworkName string

	udpPort int
}

// Tunnel is a live WireGuard device into the organization's private network.
type Tunnel struct {
	ws     *websocket.Conn
	dev    *device.Device
	net    *netstack.Net
	PeerIP netip.Addr

	token   string
	expires atomic.Int64
	stop    chan struct{}
	dead    chan struct{}
	once    sync.Once
}

type hello struct {
	Version    int    `json:"version"`
	Type       string `json:"type"`
	Pubkey     string `json:"pubkey"`
	AuthHeader bool   `json:"auth_header"`
}

type auth struct {
	Version int    `json:"version"`
	Type    string `json:"type"`
	Token   string `json:"token,omitempty"`
	Pubkey  string `json:"pubkey"`
	OrgSlug string `json:"org_slug"`
	Network string `json:"network_name,omitempty"`
	PSK     bool   `json:"psk,omitempty"`
}

type refresh struct {
	Version int    `json:"version"`
	Type    string `json:"type"`
	Token   string `json:"token"`
}

type result struct {
	Type      string `json:"type"`
	PeerIP    string `json:"peer_ip,omitempty"`
	DNS       string `json:"dns,omitempty"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
	Direct    string `json:"direct,omitempty"`
	PSK       string `json:"psk,omitempty"`
	Code      string `json:"code,omitempty"`
	Error     string `json:"error,omitempty"`
}

// Open keeps the websocket for the tunnel's life because the gateway drops the peer the moment it closes.
func Open(ctx context.Context, opts Options) (*Tunnel, error) {
	gateway := opts.Gateway
	if gateway == "" {
		gateway = DefaultGateway
	}

	var priv [32]byte

	_, err := rand.Read(priv[:])
	if err != nil {
		return nil, fmt.Errorf("flydial: key: %w", err)
	}

	priv[0] &= 248
	priv[31] = (priv[31] & 127) | 64

	pub, err := curve25519.X25519(priv[:], curve25519.Basepoint)
	if err != nil {
		return nil, fmt.Errorf("flydial: key: %w", err)
	}

	header := http.Header{"Origin": {gateway}, "Authorization": {opts.Authorization}}

	ws, resp, err := websocket.DefaultDialer.DialContext(ctx, gateway, header)
	if resp != nil {
		_ = resp.Body.Close()
	}

	if err != nil {
		return nil, fmt.Errorf("flydial: dial gateway: %w", err)
	}

	tunnel, err := provision(ctx, ws, opts, priv, pub)
	if err != nil {
		_ = ws.Close()

		return nil, err
	}

	return tunnel, nil
}

func provision(ctx context.Context, ws *websocket.Conn, opts Options, priv [32]byte, pub []byte) (*Tunnel, error) {
	h, res, err := handshake(ctx, ws, opts, pub)
	if err != nil {
		return nil, err
	}

	peerIP, err := netip.ParseAddr(res.PeerIP)
	if err != nil {
		return nil, fmt.Errorf("flydial: peer ip: %w", err)
	}

	dns, err := netip.ParseAddr(res.DNS)
	if err != nil {
		return nil, fmt.Errorf("flydial: dns: %w", err)
	}

	gatewayKey, err := base64.StdEncoding.DecodeString(h.Pubkey)
	if err != nil || len(gatewayKey) != 32 {
		return nil, fmt.Errorf("%w: gateway key %q", errMalformed, h.Pubkey)
	}

	port := opts.udpPort
	if port == 0 {
		port = gatewayUDPPort
	}

	config, err := deviceConfig(priv, gatewayKey, res, port)
	if err != nil {
		return nil, err
	}

	dev, tnet, err := bringUp(peerIP, dns, config)
	if err != nil {
		return nil, err
	}

	tunnel := &Tunnel{ws: ws, dev: dev, net: tnet, PeerIP: peerIP, token: opts.Authorization, stop: make(chan struct{}), dead: make(chan struct{})}
	tunnel.expires.Store(res.ExpiresAt)

	go tunnel.keep()

	return tunnel, nil
}

func deviceConfig(priv [32]byte, gatewayKey []byte, res result, port int) (string, error) {
	config := fmt.Sprintf("private_key=%s\npublic_key=%s\n", hex.EncodeToString(priv[:]), hex.EncodeToString(gatewayKey))

	if res.PSK != "" {
		psk, err := base64.StdEncoding.DecodeString(res.PSK)
		if err != nil || len(psk) != 32 {
			return "", fmt.Errorf("%w: preshared key", errMalformed)
		}

		config += "preshared_key=" + hex.EncodeToString(psk) + "\n"
	}

	return config + fmt.Sprintf("endpoint=%s\nallowed_ip=fdaa::/16\npersistent_keepalive_interval=15\n", net.JoinHostPort(res.Direct, strconv.Itoa(port))), nil
}

func handshake(ctx context.Context, ws *websocket.Conn, opts Options, pub []byte) (hello, result, error) {
	var (
		h   hello
		res result
	)

	deadline := handshakeDeadline(ctx)
	_ = ws.SetReadDeadline(deadline)
	_ = ws.SetWriteDeadline(deadline)

	defer func() {
		_ = ws.SetReadDeadline(time.Time{})
		_ = ws.SetWriteDeadline(time.Time{})
	}()

	err := readFrame(ws, &h)
	if err != nil {
		return h, res, fmt.Errorf("flydial: hello: %w", err)
	}

	if h.Type != "hello" || h.Version != protoVersion {
		return h, res, fmt.Errorf("%w: hello %q v%d", errMalformed, h.Type, h.Version)
	}

	a := auth{Version: protoVersion, Type: "auth", Pubkey: base64.StdEncoding.EncodeToString(pub), OrgSlug: opts.OrgSlug, Network: opts.NetworkName, PSK: true}
	if !h.AuthHeader {
		a.Token = opts.Authorization
	}

	err = writeFrame(ws, a)
	if err != nil {
		return h, res, fmt.Errorf("flydial: auth: %w", err)
	}

	err = readFrame(ws, &res)
	if err != nil {
		return h, res, fmt.Errorf("flydial: result: %w", err)
	}

	if res.Type != "ok" {
		return h, res, fmt.Errorf("%w: %s (%s)", ErrRefused, res.Error, res.Code)
	}

	if res.Direct == "" {
		return h, res, ErrNoDirect
	}

	return h, res, nil
}

func handshakeDeadline(ctx context.Context) time.Time {
	deadline := time.Now().Add(30 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		return d
	}

	return deadline
}

func bringUp(peerIP, dns netip.Addr, config string) (*device.Device, *netstack.Net, error) {
	tun, tnet, err := netstack.CreateNetTUN([]netip.Addr{peerIP}, []netip.Addr{dns}, tunnelMTU)
	if err != nil {
		return nil, nil, fmt.Errorf("flydial: netstack: %w", err)
	}

	dev := device.NewDevice(tun, conn.NewDefaultBind(), device.NewLogger(device.LogLevelSilent, ""))

	err = dev.IpcSet(config)
	if err == nil {
		err = dev.Up()
	}

	if err != nil {
		dev.Close()

		return nil, nil, fmt.Errorf("flydial: device: %w", err)
	}

	return dev, tnet, nil
}

// DialContext dials an address inside the private network through the tunnel.
func (t *Tunnel) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	c, err := t.net.DialContext(ctx, network, addr)
	if err != nil {
		return nil, fmt.Errorf("flydial: dial %s: %w", addr, err)
	}

	return c, nil
}

// Close has no goodbye frame to send: the gateway forgets the peer only once the websocket closes.
func (t *Tunnel) Close() error {
	var err error

	t.once.Do(func() {
		close(t.stop)
		t.dev.Close()

		err = t.ws.Close()
		<-t.dead
	})

	if err != nil {
		return fmt.Errorf("flydial: close: %w", err)
	}

	return nil
}

// ExpiresAt is when the gateway drops the peer unless the session is refreshed first.
func (t *Tunnel) ExpiresAt() time.Time { return time.Unix(t.expires.Load(), 0) }

// Dead is closed once the session can no longer be extended, so a caller opens another tunnel rather than dial through this one.
func (t *Tunnel) Dead() <-chan struct{} { return t.dead }

// refreshMargin is flyctl's: how long before the expiry the token is presented again.
const refreshMargin = 45 * time.Second

//nolint:gochecknoglobals // a test seam for a wait measured in tens of seconds
var (
	pingEvery = 20 * time.Second
	pingWait  = 5 * time.Second
)

// idle waits out the session until it is time to refresh, and is false once the tunnel is closed or its websocket has gone.
func (t *Tunnel) idle() bool {
	margin := refreshMargin
	if remaining := time.Until(t.ExpiresAt()); remaining < 2*margin {
		margin = remaining / 2
	}

	refreshAt := t.ExpiresAt().Add(-margin)

	for time.Now().Before(refreshAt) {
		select {
		case <-t.stop:
			return false
		case <-time.After(min(max(time.Until(refreshAt), time.Second), pingEvery)):
		}

		// A websocket that died takes the peer with it, and nothing else would say so before the next refresh.
		if t.ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(pingWait)) != nil {
			return false
		}
	}

	return true
}

// keep extends the session in band, because a reconnect may land on another gateway, which allocates a new peer address and breaks every connection through the tunnel.
func (t *Tunnel) keep() {
	defer close(t.dead)

	for t.idle() {
		_ = t.ws.SetWriteDeadline(time.Now().Add(30 * time.Second))
		_ = t.ws.SetReadDeadline(time.Now().Add(30 * time.Second))

		var res result

		err := writeFrame(t.ws, refresh{Version: protoVersion, Type: "refresh", Token: t.token})
		if err == nil {
			err = readFrame(t.ws, &res)
		}

		if err != nil || res.Type != "refreshed" || res.ExpiresAt <= t.expires.Load() {
			return
		}

		t.expires.Store(res.ExpiresAt)
	}
}

func writeFrame(ws *websocket.Conn, v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encode: %w", err)
	}

	if len(payload) > maxControlFrame {
		return fmt.Errorf("%w: frame of %d bytes", errMalformed, len(payload))
	}

	buf := binary.BigEndian.AppendUint32(nil, uint32(len(payload))) //nolint:gosec // bounded by maxControlFrame just above
	buf = append(buf, payload...)

	err = ws.WriteMessage(websocket.TextMessage, buf)
	if err != nil {
		return fmt.Errorf("write: %w", err)
	}

	return nil
}

func readFrame(ws *websocket.Conn, v any) error {
	_, r, err := ws.NextReader()
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}

	var size [4]byte

	_, err = io.ReadFull(r, size[:])
	if err != nil {
		return fmt.Errorf("read size: %w", err)
	}

	n := binary.BigEndian.Uint32(size[:])
	if n == 0 || n > maxControlFrame {
		return fmt.Errorf("%w: size %d", errMalformed, n)
	}

	payload := make([]byte, n)

	_, err = io.ReadFull(r, payload)
	if err != nil {
		return fmt.Errorf("read payload: %w", err)
	}

	err = json.Unmarshal(payload, v)
	if err != nil {
		return fmt.Errorf("decode: %w", err)
	}

	return nil
}
