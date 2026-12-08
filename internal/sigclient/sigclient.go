// Package sigclient connects to the palmdesk signaling server over a
// certificate-pinned TLS WebSocket and authenticates with a device key.
package sigclient

import (
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"palmdesk/internal/proto"
)

type Config struct {
	URL string // wss://host:port/ws
	Pin string // base64 SHA-256 of the server's SPKI
	// Insecure lets Dial go without a pin, or to a ws:// address: whoever
	// is on the way can then pose as the server. For the test tools only
	// (their -insecure), against a server of one's own.
	Insecure bool
	Role     string
	Name     string
	Key      *ecdsa.PrivateKey
	// Dial, when set, opens the TCP connection (e.g. to bind a specific interface).
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
}

// Check says why Dial refuses cfg, if it does: the server must be a wss://
// address and come with its pin, unless cfg is Insecure.
func (cfg Config) Check() error {
	if cfg.Insecure {
		return nil
	}
	if u, err := url.Parse(cfg.URL); err != nil || u.Scheme != "wss" || u.Host == "" {
		return fmt.Errorf("%q is not a wss:// address", cfg.URL)
	}
	if cfg.Pin == "" {
		return errors.New("no pin for the server's certificate")
	}
	return nil
}

type Client struct {
	// ID is this client's identity, as its key makes it (proto.IDOf).
	ID string
	// WelcomeID is the identity the server's welcome named: ID, unless the
	// server is wrong or is not the real one (callers log a difference).
	WelcomeID string
	ICE       []proto.ICEServer

	conn      *websocket.Conn
	in        chan proto.Msg
	ctx       context.Context
	cancel    context.CancelFunc
	writeMu   sync.Mutex
	closeOnce sync.Once
	err       error
}

// Dial connects, completes the challenge handshake and waits for welcome.
func Dial(ctx context.Context, cfg Config) (*Client, error) {
	if err := cfg.Check(); err != nil {
		return nil, err
	}
	tlsCfg := &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, // replaced by the SPKI pin check below
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if cfg.Pin == "" {
				if cfg.Insecure {
					return nil
				}
				return errors.New("no pin for the server's certificate")
			}
			if len(raw) == 0 {
				return errors.New("no server certificate")
			}
			leaf, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			if proto.SPKIPin(leaf) != cfg.Pin {
				return errors.New("server certificate pin mismatch")
			}
			return nil
		},
	}
	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	dial := cfg.Dial
	if dial == nil {
		dial = dialer.DialContext
	}
	httpClient := &http.Client{Transport: &http.Transport{
		TLSClientConfig:     tlsCfg,
		DialContext:         dial,
		TLSHandshakeTimeout: 15 * time.Second,
		ForceAttemptHTTP2:   false,
	}}
	dctx, dcancel := context.WithTimeout(ctx, 30*time.Second)
	defer dcancel()
	conn, _, err := websocket.Dial(dctx, cfg.URL, &websocket.DialOptions{HTTPClient: httpClient})
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(4 << 20)

	var m proto.Msg
	if err := wsjson.Read(dctx, conn, &m); err != nil {
		conn.CloseNow()
		return nil, err
	}
	var ch proto.Challenge
	if m.T != proto.TChallenge || m.Decode(&ch) != nil {
		conn.CloseNow()
		return nil, fmt.Errorf("unexpected %q", m.T)
	}
	pub := proto.PubB64(&cfg.Key.PublicKey)
	if err := wsjson.Write(dctx, conn, proto.New(proto.THello, proto.Hello{Role: cfg.Role, Pub: pub, Name: cfg.Name, Ver: proto.Version})); err != nil {
		conn.CloseNow()
		return nil, err
	}
	sig, err := proto.Sign(cfg.Key, proto.AuthPayload(cfg.Role, ch.Nonce))
	if err != nil {
		conn.CloseNow()
		return nil, err
	}
	if err := wsjson.Write(dctx, conn, proto.New(proto.TAuth, proto.Auth{Sig: sig})); err != nil {
		conn.CloseNow()
		return nil, err
	}
	if err := wsjson.Read(dctx, conn, &m); err != nil {
		conn.CloseNow()
		return nil, err
	}
	if m.T == proto.TError {
		conn.CloseNow()
		return nil, serverError(m.Err)
	}
	var w proto.Welcome
	if m.T != proto.TWelcome || m.Decode(&w) != nil {
		conn.CloseNow()
		return nil, fmt.Errorf("unexpected %q", m.T)
	}

	cctx, cancel := context.WithCancel(context.Background())
	c := &Client{ID: proto.IDOf(pub), WelcomeID: w.ID, ICE: w.ICE, conn: conn, in: make(chan proto.Msg, 64), ctx: cctx, cancel: cancel}
	go c.readLoop()
	go c.pingLoop()
	return c, nil
}

// serverError is Dial's error when the server answers with an error: its
// words quoted and cut short, for callers log them (the host retries, and
// logs each try), and a server may say anything, line breaks and a
// megabyte included.
func serverError(s string) error {
	n := 0
	for i := range s {
		if n == 100 {
			s = s[:i] + "…"
			break
		}
		n++
	}
	return fmt.Errorf("server: %q", s)
}

func (c *Client) readLoop() {
	defer close(c.in)
	for {
		var m proto.Msg
		if err := wsjson.Read(c.ctx, c.conn, &m); err != nil {
			c.fail(err)
			return
		}
		select {
		case c.in <- m:
		case <-c.ctx.Done():
			return
		}
	}
}

func (c *Client) pingLoop() {
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			pctx, cancel := context.WithTimeout(c.ctx, 15*time.Second)
			err := c.conn.Ping(pctx)
			cancel()
			if err != nil {
				c.fail(err)
				return
			}
		case <-c.ctx.Done():
			return
		}
	}
}

func (c *Client) fail(err error) {
	c.closeOnce.Do(func() {
		c.err = err
		c.cancel()
		c.conn.CloseNow()
	})
}

// Messages returns the channel of incoming messages; it is closed when the
// connection ends (see Err).
func (c *Client) Messages() <-chan proto.Msg { return c.in }

// Done is closed when the connection ends.
func (c *Client) Done() <-chan struct{} { return c.ctx.Done() }

func (c *Client) Err() error { return c.err }

func (c *Client) Send(m proto.Msg) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	if err := wsjson.Write(ctx, c.conn, m); err != nil {
		c.fail(err)
		return err
	}
	return nil
}

func (c *Client) Close() { c.fail(errors.New("closed")) }
