package spiffe

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"slices"
	"time"

	"github.com/spiffe/go-spiffe/v2/bundle/x509bundle"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/spiffetls/tlsconfig"
	"github.com/spiffe/go-spiffe/v2/svid/x509svid"
	"google.golang.org/grpc/credentials"

	ocmauthn "open-cluster-management.io/sdk-go/pkg/server/grpc/authn"
)

// Source is what the server credentials need from the Workload API: the server's SVID and the
// trust bundles. *spiffe.X509Source implements it.
type Source interface {
	x509svid.Source
	x509bundle.Source
}

// Limits are the time checks the server applies to a client SVID in the handshake.
type Limits struct {
	// MaxSVIDLifetime is the longest lifetime (NotAfter minus NotBefore) accepted. Zero means no
	// limit. The hub's deletion records rely on it: an SVID issued before a deletion is refused
	// for as long as such an SVID can be valid.
	MaxSVIDLifetime time.Duration
	// MaxClockSkew is how far ahead of the server's clock an SVID's NotBefore may be. It never
	// extends NotAfter: an expired SVID is always refused.
	MaxClockSkew time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

func (l Limits) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

// verifyAt returns the time to verify leaf's chain at: now, or leaf's NotBefore when that is up
// to MaxClockSkew ahead. It refuses an expired SVID and one that lives longer than the limit.
func (l Limits) verifyAt(leaf *x509.Certificate) (time.Time, error) {
	now := l.now()
	if !now.Before(leaf.NotAfter) {
		return time.Time{}, fmt.Errorf("the SVID expired at %s", leaf.NotAfter.UTC().Format(time.RFC3339))
	}
	if lifetime := leaf.NotAfter.Sub(leaf.NotBefore); l.MaxSVIDLifetime > 0 && lifetime > l.MaxSVIDLifetime {
		return time.Time{}, fmt.Errorf("the SVID lives %s, longer than spiffe.maxSVIDLifetime %s on the ClusterManager; "+
			"lower SPIRE's X.509-SVID TTL or raise the setting", lifetime, l.MaxSVIDLifetime)
	}
	if leaf.NotBefore.After(now) {
		if ahead := leaf.NotBefore.Sub(now); ahead > l.MaxClockSkew {
			return time.Time{}, fmt.Errorf("the SVID is valid only from %s, %s ahead of the hub's clock, more than "+
				"spiffe.maxClockSkew %s", leaf.NotBefore.UTC().Format(time.RFC3339), ahead, l.MaxClockSkew)
		}
		return leaf.NotBefore, nil
	}
	return now, nil
}

// verify checks certs against bundles at the time verifyAt gives, and authorizes the ID.
func (l Limits) verify(certs []*x509.Certificate, bundles x509bundle.Source, authorize tlsconfig.Authorizer) error {
	if len(certs) == 0 {
		return errors.New("no client certificate")
	}
	at, err := l.verifyAt(certs[0])
	if err != nil {
		return err
	}
	id, chains, err := x509svid.Verify(certs, bundles, x509svid.WithTime(at))
	if err != nil {
		return err
	}
	if authorize != nil {
		return authorize(id, chains)
	}
	return nil
}

// NewServerCredentials returns gRPC transport credentials that do SPIFFE mTLS with the server's
// SVID from src, accept client SVIDs only from the scheme's agent trust domains and within
// limits, map each client with the scheme, and track the connection in reg so it is closed at
// SVID expiry. A client whose SVID or ID is refused is dropped during the handshake.
func NewServerCredentials(src Source, scheme *ocmauthn.IDScheme, reg *Registry, limits Limits) credentials.TransportCredentials {
	authorize := authorizeMemberOfAny(scheme.TrustDomains())
	tlsCfg := serverTLSConfig(src, authorize, limits)
	reg.setVerifier(func(certs []*x509.Certificate) error {
		return limits.verify(certs, src, authorize)
	})
	return &trackingCreds{TransportCredentials: credentials.NewTLS(tlsCfg), scheme: scheme, reg: reg}
}

// serverTLSConfig is go-spiffe's mTLS server config with the client check replaced by one that
// applies limits, and with session resumption off.
func serverTLSConfig(src Source, authorize tlsconfig.Authorizer, limits Limits) *tls.Config {
	tlsCfg := tlsconfig.MTLSServerConfig(src, src, authorize)
	// go-spiffe verifies at the current time. Replace its check with one that applies the
	// lifetime limit and the clock allowance on NotBefore.
	tlsCfg.VerifyPeerCertificate = func(raw [][]byte, _ [][]*x509.Certificate) error {
		certs, err := parseCertificates(raw)
		if err != nil {
			return err
		}
		return limits.verify(certs, src, authorize)
	}
	// Go skips VerifyPeerCertificate on a resumed session. Without tickets every connection is a
	// full handshake, so a client whose CA has left the trust bundle, or whose connection was
	// closed for it, can't come back by resuming an earlier session.
	tlsCfg.SessionTicketsDisabled = true
	return tlsCfg
}

func parseCertificates(raw [][]byte) ([]*x509.Certificate, error) {
	certs := make([]*x509.Certificate, 0, len(raw))
	for _, r := range raw {
		c, err := x509.ParseCertificate(r)
		if err != nil {
			return nil, fmt.Errorf("unable to parse a client certificate: %w", err)
		}
		certs = append(certs, c)
	}
	return certs, nil
}

// authorizeMemberOfAny accepts a peer whose SPIFFE ID is in any of tds. The hub's SPIRE may
// federate with more trust domains than the hub accepts agents from.
func authorizeMemberOfAny(tds []spiffeid.TrustDomain) tlsconfig.Authorizer {
	return func(id spiffeid.ID, _ [][]*x509.Certificate) error {
		if slices.Contains(tds, id.TrustDomain()) {
			return nil
		}
		return fmt.Errorf("trust domain %q is not an accepted agent trust domain", id.TrustDomain().Name())
	}
}

type trackingCreds struct {
	credentials.TransportCredentials
	scheme *ocmauthn.IDScheme
	reg    *Registry
}

// ServerHandshake runs the TLS handshake, maps the client's SVID and registers the connection.
// The returned AuthInfo is an authn.SPIFFEAuthInfo, which SPIFFEAuthenticator requires.
func (c *trackingCreds) ServerHandshake(raw net.Conn) (net.Conn, credentials.AuthInfo, error) {
	conn, info, err := c.TransportCredentials.ServerHandshake(raw)
	if err != nil {
		return nil, nil, err
	}
	tlsInfo, ok := info.(credentials.TLSInfo)
	if !ok || len(tlsInfo.State.PeerCertificates) == 0 {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("no client certificate")
	}
	leaf := tlsInfo.State.PeerCertificates[0]
	sid, err := x509svid.IDFromCert(leaf)
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	id, err := c.scheme.Parse(sid)
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	authInfo := ocmauthn.SPIFFEAuthInfo{TLSInfo: tlsInfo, SPIFFEID: sid, NotBefore: leaf.NotBefore, NotAfter: leaf.NotAfter}
	return c.reg.track(conn, id, sid, tlsInfo.State.PeerCertificates), authInfo, nil
}

func (c *trackingCreds) Clone() credentials.TransportCredentials {
	return &trackingCreds{TransportCredentials: c.TransportCredentials.Clone(), scheme: c.scheme, reg: c.reg}
}
