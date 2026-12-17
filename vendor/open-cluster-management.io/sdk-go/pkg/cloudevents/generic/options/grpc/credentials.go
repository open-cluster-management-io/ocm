package grpc

import (
	"context"
	"fmt"
	"net"

	"google.golang.org/grpc/credentials"

	"open-cluster-management.io/sdk-go/pkg/cloudevents/generic/options/cert"
)

type dynamicTLSCredentials struct {
	provider   *cert.DynamicTLSConfig
	serverName string
}

func newDynamicTLSCredentials(provider *cert.DynamicTLSConfig) *dynamicTLSCredentials {
	return &dynamicTLSCredentials{provider: provider}
}

func (c *dynamicTLSCredentials) ClientHandshake(
	ctx context.Context,
	authority string,
	rawConn net.Conn,
) (net.Conn, credentials.AuthInfo, error) {
	config := c.provider.Snapshot()
	if c.serverName != "" {
		config.ServerName = c.serverName
		authority = c.serverName
	}
	return credentials.NewTLS(config).ClientHandshake(ctx, authority, rawConn)
}

func (c *dynamicTLSCredentials) ServerHandshake(net.Conn) (net.Conn, credentials.AuthInfo, error) {
	return nil, nil, fmt.Errorf("dynamic TLS credentials do not support server handshakes")
}

func (c *dynamicTLSCredentials) Info() credentials.ProtocolInfo {
	return credentials.ProtocolInfo{
		SecurityProtocol: "tls",
		SecurityVersion:  "TLS 1.3",
		ServerName:       c.serverName,
	}
}

func (c *dynamicTLSCredentials) Clone() credentials.TransportCredentials {
	return &dynamicTLSCredentials{
		provider:   c.provider,
		serverName: c.serverName,
	}
}

func (c *dynamicTLSCredentials) OverrideServerName(serverName string) error {
	c.serverName = serverName
	return nil
}

var _ credentials.TransportCredentials = (*dynamicTLSCredentials)(nil)
