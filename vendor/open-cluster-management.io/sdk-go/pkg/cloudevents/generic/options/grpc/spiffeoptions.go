package grpc

import (
	"context"
	"crypto/x509"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/spiffetls/tlsconfig"
	"github.com/spiffe/go-spiffe/v2/svid/x509svid"
	"google.golang.org/grpc/credentials"
	"k8s.io/klog/v2"

	ocmspiffe "open-cluster-management.io/sdk-go/pkg/spiffe"
)

// SPIFFEConfig is what an agent needs to dial the hub with its SPIRE-issued SVID. Nothing in it
// is secret: the SVID and its key come from the local Workload API and stay in memory.
type SPIFFEConfig struct {
	// URL is host:port of the hub's grpc-spiffe listener.
	URL string
	// HubSPIFFEID is the only SPIFFE ID accepted from the hub.
	HubSPIFFEID string
	// AgentSPIFFEID is the agent's own SPIFFE ID; the SVID with this ID is presented.
	AgentSPIFFEID string
	// WorkloadAPISocket is the local SPIRE agent's Workload API address.
	WorkloadAPISocket string
}

// NewSPIFFEGRPCOptions builds client options whose TLS config comes from the Workload API. It
// blocks until the agent's SVID arrives, and fails with *spiffe.ErrSVIDNotFound if the Workload
// API has no SVID with AgentSPIFFEID. The returned source is the agent's SVID: close it when the
// agent stops, and use its Ready method to report whether the SVID is still there.
//
// The TLS config reads the SVID and the trust bundles on every handshake, so a reconnect after
// rotation presents the new SVID without further code. Each connection is closed at the NotAfter
// of the hub SVID presented in its handshake, so it never outlives that SVID, even with a server
// that doesn't close it; gRPC then reconnects with a new handshake. When the Workload API delivers
// new trust bundles, each open connection's hub SVID is verified again, and the connection is
// closed if it no longer verifies, for example after the platform removed a compromised CA.
// The check runs until the returned source is closed, not until ctx ends: ctx may be short, only
// for opening the Workload API.
func NewSPIFFEGRPCOptions(ctx context.Context, c SPIFFEConfig) (*GRPCOptions, *ocmspiffe.X509Source, error) {
	if c.URL == "" {
		return nil, nil, fmt.Errorf("the hub URL is required")
	}
	hubID, err := spiffeid.FromString(c.HubSPIFFEID)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid hub SPIFFE ID %q: %w", c.HubSPIFFEID, err)
	}
	agentID, err := spiffeid.FromString(c.AgentSPIFFEID)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid agent SPIFFE ID %q: %w", c.AgentSPIFFEID, err)
	}
	src, err := ocmspiffe.NewX509Source(ctx, c.WorkloadAPISocket, agentID)
	if err != nil {
		return nil, nil, err
	}
	tlsCfg := tlsconfig.MTLSClientConfig(src, src, tlsconfig.AuthorizeID(hubID))
	conns := newHubConns(func(certs []*x509.Certificate) error {
		id, _, err := x509svid.Verify(certs, src)
		if err != nil {
			return err
		}
		if id != hubID {
			return fmt.Errorf("unexpected hub ID %q", id)
		}
		return nil
	})
	go conns.reverifyOnUpdate(src.Done(), src.Updated())
	opts := &GRPCOptions{
		Dialer: &GRPCDialer{
			URL: c.URL,
			KeepAliveOptions: KeepAliveOptions{
				Time:    30 * time.Second,
				Timeout: 10 * time.Second,
			},
			TLSConfig:            tlsCfg,
			TransportCredentials: &serverExpiryCreds{TransportCredentials: credentials.NewTLS(tlsCfg), conns: conns},
		},
	}
	return opts, src, nil
}

// serverExpiryCreds closes each client connection at the NotAfter of the server's leaf
// certificate from its handshake, and tracks it in conns, which closes it if that certificate
// stops verifying against the trust bundles.
type serverExpiryCreds struct {
	credentials.TransportCredentials
	// afterFunc schedules f after d; nil means time.AfterFunc. Tests replace it.
	afterFunc func(d time.Duration, f func()) stopper
	// conns is shared by the clones; nil tracks nothing.
	conns *hubConns
}

type stopper interface{ Stop() bool }

func (c *serverExpiryCreds) ClientHandshake(ctx context.Context, authority string, raw net.Conn) (net.Conn, credentials.AuthInfo, error) {
	conn, info, err := c.TransportCredentials.ClientHandshake(ctx, authority, raw)
	if err != nil {
		return nil, nil, err
	}
	tlsInfo, ok := info.(credentials.TLSInfo)
	if !ok || len(tlsInfo.State.PeerCertificates) == 0 {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("no server certificate")
	}
	after := c.afterFunc
	if after == nil {
		after = func(d time.Duration, f func()) stopper { return time.AfterFunc(d, f) }
	}
	ec := &expiringConn{Conn: conn, conns: c.conns}
	ec.timer = after(time.Until(tlsInfo.State.PeerCertificates[0].NotAfter), func() { _ = ec.Close() })
	c.conns.add(ec, tlsInfo.State.PeerCertificates)
	return ec, info, nil
}

func (c *serverExpiryCreds) Clone() credentials.TransportCredentials {
	return &serverExpiryCreds{TransportCredentials: c.TransportCredentials.Clone(), afterFunc: c.afterFunc, conns: c.conns}
}

// expiringConn is a connection closed by a timer; closing it first stops the timer and stops
// tracking it.
type expiringConn struct {
	net.Conn
	once  sync.Once
	timer stopper
	conns *hubConns
}

func (c *expiringConn) Close() error {
	c.once.Do(func() {
		c.timer.Stop()
		c.conns.remove(c)
	})
	return c.Conn.Close()
}

// hubConns holds the open connections with the hub's certificate chain from their handshake.
type hubConns struct {
	verify func([]*x509.Certificate) error
	mu     sync.Mutex
	conns  map[*expiringConn][]*x509.Certificate
}

func newHubConns(verify func([]*x509.Certificate) error) *hubConns {
	return &hubConns{verify: verify, conns: map[*expiringConn][]*x509.Certificate{}}
}

func (h *hubConns) add(c *expiringConn, certs []*x509.Certificate) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.conns[c] = certs
}

func (h *hubConns) remove(c *expiringConn) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.conns, c)
}

// reverify closes the connections whose hub chain no longer verifies, and returns how many.
func (h *hubConns) reverify() int {
	h.mu.Lock()
	var failed []*expiringConn
	for c, certs := range h.conns {
		if err := h.verify(certs); err != nil {
			klog.Infof("closing the connection to the hub: its SVID no longer verifies: %v", err)
			failed = append(failed, c)
		}
	}
	h.mu.Unlock()
	for _, c := range failed {
		_ = c.Close()
	}
	return len(failed)
}

// reverifyOnUpdate calls reverify each time updated delivers, until done is closed.
func (h *hubConns) reverifyOnUpdate(done, updated <-chan struct{}) {
	for {
		select {
		case <-done:
			return
		case <-updated:
			h.reverify()
		}
	}
}
