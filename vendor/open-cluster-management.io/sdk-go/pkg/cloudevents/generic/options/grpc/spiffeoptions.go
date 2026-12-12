package grpc

import (
	"context"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/spiffetls/tlsconfig"
	"google.golang.org/grpc/credentials"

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
// that doesn't close it; gRPC then reconnects with a new handshake.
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
	opts := &GRPCOptions{
		Dialer: &GRPCDialer{
			URL: c.URL,
			KeepAliveOptions: KeepAliveOptions{
				Time:    30 * time.Second,
				Timeout: 10 * time.Second,
			},
			TLSConfig:            tlsCfg,
			TransportCredentials: &serverExpiryCreds{TransportCredentials: credentials.NewTLS(tlsCfg)},
		},
	}
	return opts, src, nil
}

// serverExpiryCreds closes each client connection at the NotAfter of the server's leaf
// certificate from its handshake.
type serverExpiryCreds struct {
	credentials.TransportCredentials
	// afterFunc schedules f after d; nil means time.AfterFunc. Tests replace it.
	afterFunc func(d time.Duration, f func()) stopper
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
	ec := &expiringConn{Conn: conn}
	ec.timer = after(time.Until(tlsInfo.State.PeerCertificates[0].NotAfter), func() { _ = ec.Conn.Close() })
	return ec, info, nil
}

func (c *serverExpiryCreds) Clone() credentials.TransportCredentials {
	return &serverExpiryCreds{TransportCredentials: c.TransportCredentials.Clone(), afterFunc: c.afterFunc}
}

// expiringConn is a connection closed by a timer; closing it first stops the timer.
type expiringConn struct {
	net.Conn
	once  sync.Once
	timer stopper
}

func (c *expiringConn) Close() error {
	c.once.Do(func() { c.timer.Stop() })
	return c.Conn.Close()
}
