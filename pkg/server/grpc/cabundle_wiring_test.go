package grpc

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	grpcgo "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubeinformers "k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	certutil "k8s.io/client-go/util/cert"

	addonclientfake "open-cluster-management.io/api/client/addon/clientset/versioned/fake"
	addoninformers "open-cluster-management.io/api/client/addon/informers/externalversions"
	clusterclientfake "open-cluster-management.io/api/client/cluster/clientset/versioned/fake"
	clusterinformers "open-cluster-management.io/api/client/cluster/informers/externalversions"
	workclientfake "open-cluster-management.io/api/client/work/clientset/versioned/fake"
	workinformers "open-cluster-management.io/api/client/work/informers/externalversions"
	"open-cluster-management.io/sdk-go/pkg/cloudevents/clients/work/payload"
	cepbv1 "open-cluster-management.io/sdk-go/pkg/cloudevents/generic/options/grpc/protobuf/v1"
	"open-cluster-management.io/sdk-go/pkg/cloudevents/generic/types"
	sdkgrpc "open-cluster-management.io/sdk-go/pkg/server/grpc"
	cabundlepbv1 "open-cluster-management.io/sdk-go/pkg/server/grpc/protobuf/v1"
)

func TestRunWithClientsStartsEveryServiceInformer(t *testing.T) {
	kubeClient := kubefake.NewSimpleClientset()
	clusterClient := clusterclientfake.NewSimpleClientset()
	workClient := workclientfake.NewSimpleClientset()
	addonClient := addonclientfake.NewSimpleClientset()
	clients := &Clients{
		KubeClient:       kubeClient,
		ClusterClient:    clusterClient,
		WorkClient:       workClient,
		AddOnClient:      addonClient,
		KubeInformers:    kubeinformers.NewSharedInformerFactory(kubeClient, 30*time.Minute),
		ClusterInformers: clusterinformers.NewSharedInformerFactory(clusterClient, 30*time.Minute),
		WorkInformers:    workinformers.NewSharedInformerFactory(workClient, 30*time.Minute),
		AddOnInformers:   addoninformers.NewSharedInformerFactory(addonClient, 30*time.Minute),
	}

	serverOptions := newLocalTestGRPCServerOptions(t, newLocalTestCA(t, "client-ca").pem)
	port := reserveLocalTestPort(t)
	serverOptions.ServerBindPort = strconv.Itoa(port)
	addr := fmt.Sprintf("127.0.0.1:%d", port)

	ctx, cancel := context.WithCancel(t.Context())
	runErr := make(chan error, 1)
	go func() {
		runErr <- NewGRPCServerOptions().runWithClients(ctx, clients, serverOptions)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-runErr:
			if err != nil {
				t.Errorf("runWithClients() error = %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("runWithClients() did not stop after context cancellation")
		}
	})

	waitForLocalTestListener(t, addr, runErr)

	// Building the server registers every service informer on the shared informer
	// factories. clients.Run only starts informers that already exist, so each factory
	// must issue list requests once the server is listening.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if hasListAction(kubeClient.Actions()) &&
			hasListAction(clusterClient.Actions()) &&
			hasListAction(workClient.Actions()) &&
			hasListAction(addonClient.Actions()) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("service informers did not start: kube=%v cluster=%v work=%v addon=%v",
				hasListAction(kubeClient.Actions()),
				hasListAction(clusterClient.Actions()),
				hasListAction(workClient.Actions()),
				hasListAction(addonClient.Actions()))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func hasListAction(actions []clienttesting.Action) bool {
	for _, action := range actions {
		if action.GetVerb() == "list" {
			return true
		}
	}
	return false
}

func TestGRPCServerCABundleServiceSkipsSARForAuthenticatedRequests(t *testing.T) {
	clientCA := newLocalTestCA(t, "client-ca")
	clientCertificate := newLocalTestClientCertificate(t, clientCA, "spoke-cluster")

	kubeClient := kubefake.NewSimpleClientset()
	kubeClient.PrependReactor("create", "tokenreviews",
		func(action clienttesting.Action) (bool, runtime.Object, error) {
			return true, &authenticationv1.TokenReview{
				Status: authenticationv1.TokenReviewStatus{
					Authenticated: true,
					User: authenticationv1.UserInfo{
						Username: "spoke-user",
						Groups:   []string{"system:authenticated"},
					},
				},
			}, nil
		})
	var sarCalls atomic.Int32
	kubeClient.PrependReactor("create", "subjectaccessreviews",
		func(action clienttesting.Action) (bool, runtime.Object, error) {
			sarCalls.Add(1)
			return true, &authorizationv1.SubjectAccessReview{
				Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true},
			}, nil
		})

	serverOptions := newLocalTestGRPCServerOptions(t, clientCA.pem)
	serverOptions.TLSMaxVersion = "VersionTLS12"
	if err := serverOptions.ApplyTLSFlags(
		"VersionTLS12",
		"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
		"X25519",
	); err != nil {
		t.Fatalf("ApplyTLSFlags() error = %v", err)
	}

	addr := startLocalTestGRPCServer(t, newLocalTestClients(kubeClient), serverOptions)

	t.Run("mtls CABundle request succeeds without SAR", func(t *testing.T) {
		conn := dialLocalTestGRPCServer(t, addr, &clientCertificate, tls.VersionTLS12)
		client := cabundlepbv1.NewCABundleServiceClient(conn)

		response := getCABundleEventually(t, client, context.Background())
		if len(response.GetCaBundle()) == 0 || response.GetHash() == "" {
			t.Fatal("GetCABundle() returned no CA bundle or hash")
		}
		if got := sarCalls.Load(); got != 0 {
			t.Fatalf("GetCABundle() triggered %d SAR calls, want 0", got)
		}
	})

	t.Run("bearer CABundle request succeeds without SAR", func(t *testing.T) {
		conn := dialLocalTestGRPCServer(t, addr, nil, tls.VersionTLS12)
		client := cabundlepbv1.NewCABundleServiceClient(conn)
		ctx := metadata.AppendToOutgoingContext(
			context.Background(), "authorization", "Bearer test-token")

		response := getCABundleEventually(t, client, ctx)
		if len(response.GetCaBundle()) == 0 || response.GetHash() == "" {
			t.Fatal("GetCABundle() returned no CA bundle or hash")
		}
		if got := sarCalls.Load(); got != 0 {
			t.Fatalf("GetCABundle() triggered %d SAR calls, want 0", got)
		}
	})

	t.Run("unauthenticated CABundle request is rejected", func(t *testing.T) {
		conn := dialLocalTestGRPCServer(t, addr, nil, tls.VersionTLS12)
		client := cabundlepbv1.NewCABundleServiceClient(conn)

		waitForCABundleStatus(t, client, context.Background(), codes.Unauthenticated)
	})

	t.Run("publish request is still authorized by SAR", func(t *testing.T) {
		conn := dialLocalTestGRPCServer(t, addr, nil, tls.VersionTLS12)
		client := cepbv1.NewCloudEventServiceClient(conn)
		ctx := metadata.AppendToOutgoingContext(
			context.Background(), "authorization", "Bearer test-token")

		publishEventuallyReachesSAR(t, client, ctx, &sarCalls)
	})

	t.Run("TLS overrides are honored", func(t *testing.T) {
		assertLocalTestTLSOverrides(t, addr, clientCertificate)
	})
}

func newLocalTestCA(t *testing.T, commonName string) localTestCA {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return localTestCA{
		cert: certificate,
		key:  key,
		pem:  pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	}
}

type localTestCA struct {
	cert *x509.Certificate
	key  *rsa.PrivateKey
	pem  []byte
}

func newLocalTestClientCertificate(t *testing.T, ca localTestCA, commonName string) tls.Certificate {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	certificate, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return certificate
}

func newLocalTestGRPCServerOptions(t *testing.T, clientCAPEM []byte) *sdkgrpc.GRPCServerOptions {
	t.Helper()

	dir := t.TempDir()
	servingCertPEM, servingKeyPEM, err := certutil.GenerateSelfSignedCertKey(
		"localhost", []net.IP{net.ParseIP("127.0.0.1")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	certPath := filepath.Join(dir, "tls.crt")
	keyPath := filepath.Join(dir, "tls.key")
	caPath := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(certPath, servingCertPEM, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, servingKeyPEM, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(caPath, clientCAPEM, 0600); err != nil {
		t.Fatal(err)
	}

	options := sdkgrpc.NewGRPCServerOptions()
	options.TLSCertFile = certPath
	options.TLSKeyFile = keyPath
	options.ClientCAFile = caPath
	options.CertWatchInterval = 31 * time.Second
	return options
}

func newLocalTestClients(kubeClient kubernetes.Interface) *Clients {
	return &Clients{
		KubeClient:       kubeClient,
		ClusterClient:    clusterclientfake.NewSimpleClientset(),
		WorkClient:       workclientfake.NewSimpleClientset(),
		AddOnClient:      addonclientfake.NewSimpleClientset(),
		KubeInformers:    kubeinformers.NewSharedInformerFactory(kubeClient, 30*time.Minute),
		ClusterInformers: clusterinformers.NewSharedInformerFactory(clusterclientfake.NewSimpleClientset(), 30*time.Minute),
		WorkInformers:    workinformers.NewSharedInformerFactory(workclientfake.NewSimpleClientset(), 30*time.Minute),
		AddOnInformers:   addoninformers.NewSharedInformerFactory(addonclientfake.NewSimpleClientset(), 30*time.Minute),
	}
}

func startLocalTestGRPCServer(
	t *testing.T,
	clients *Clients,
	serverOptions *sdkgrpc.GRPCServerOptions,
) string {
	t.Helper()

	port := reserveLocalTestPort(t)
	serverOptions.ServerBindPort = strconv.Itoa(port)
	addr := fmt.Sprintf("127.0.0.1:%d", port)

	ctx, cancel := context.WithCancel(t.Context())
	server := NewGRPCServerOptions().newGRPCServer(ctx, clients, serverOptions)
	runErr := make(chan error, 1)
	go func() {
		runErr <- server.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-runErr:
			if err != nil {
				t.Errorf("GRPCServer.Run() error = %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("GRPCServer.Run() did not stop after context cancellation")
		}
	})

	waitForLocalTestListener(t, addr, runErr)
	return addr
}

func reserveLocalTestPort(t *testing.T) int {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

func waitForLocalTestListener(t *testing.T, addr string, runErr <-chan error) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case err := <-runErr:
			t.Fatalf("GRPCServer.Run() exited before listening: %v", err)
		default:
		}

		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			_ = conn.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("gRPC server did not listen on %s: %v", addr, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func dialLocalTestGRPCServer(
	t *testing.T,
	addr string,
	clientCertificate *tls.Certificate,
	maxVersion uint16,
) *grpcgo.ClientConn {
	t.Helper()

	tlsConfig := &tls.Config{
		InsecureSkipVerify: true, // The test server uses a self-signed serving certificate.
		MinVersion:         tls.VersionTLS12,
	}
	if maxVersion != 0 {
		tlsConfig.MaxVersion = maxVersion
	}
	if clientCertificate != nil {
		tlsConfig.Certificates = []tls.Certificate{*clientCertificate}
	}

	conn, err := grpcgo.NewClient(addr, grpcgo.WithTransportCredentials(credentials.NewTLS(tlsConfig)))
	if err != nil {
		t.Fatalf("gRPC NewClient() error = %v", err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
	})
	return conn
}

func getCABundleEventually(
	t *testing.T,
	client cabundlepbv1.CABundleServiceClient,
	ctx context.Context,
) *cabundlepbv1.GetCABundleResponse {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	var lastErr error
	for {
		response, err := client.GetCABundle(ctx, &cabundlepbv1.GetCABundleRequest{})
		if err == nil {
			return response
		}
		lastErr = err
		if status.Code(err) != codes.Unavailable {
			t.Fatalf("GetCABundle() error = %v, want success", err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("GetCABundle() did not succeed: %v", lastErr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func waitForCABundleStatus(
	t *testing.T,
	client cabundlepbv1.CABundleServiceClient,
	ctx context.Context,
	want codes.Code,
) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	var lastErr error
	for {
		_, err := client.GetCABundle(ctx, &cabundlepbv1.GetCABundleRequest{})
		if status.Code(err) == want {
			return
		}
		lastErr = err
		if status.Code(err) != codes.Unavailable {
			t.Fatalf("GetCABundle() status = %v (%v), want %v", status.Code(err), err, want)
		}
		if time.Now().After(deadline) {
			t.Fatalf("GetCABundle() did not return %v: %v", want, lastErr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func publishEventuallyReachesSAR(
	t *testing.T,
	client cepbv1.CloudEventServiceClient,
	ctx context.Context,
	sarCalls *atomic.Int32,
) {
	t.Helper()

	eventType := types.CloudEventsType{
		CloudEventsDataType: payload.ManifestBundleEventDataType,
		SubResource:         types.SubResourceStatus,
		Action:              types.UpdateRequestAction,
	}
	request := &cepbv1.PublishRequest{
		Event: &cepbv1.CloudEvent{
			SpecVersion: "1.0",
			Id:          "test-event",
			Source:      "test-source",
			Type:        eventType.String(),
			Attributes: map[string]*cepbv1.CloudEventAttributeValue{
				"ce-clustername": {
					Attr: &cepbv1.CloudEventAttributeValue_CeString{CeString: "test-cluster"},
				},
			},
		},
	}

	deadline := time.Now().Add(10 * time.Second)
	var lastErr error
	for {
		_, err := client.Publish(ctx, request)
		if sarCalls.Load() > 0 {
			return
		}
		lastErr = err
		if err != nil && status.Code(err) != codes.Unavailable && status.Code(err) != codes.Unknown {
			t.Fatalf("Publish() did not reach SAR: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("Publish() did not reach SAR: %v", lastErr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func assertLocalTestTLSOverrides(t *testing.T, addr string, clientCertificate tls.Certificate) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	var lastErr error
	for {
		conn, err := tls.DialWithDialer(
			&net.Dialer{Timeout: time.Second},
			"tcp",
			addr,
			&tls.Config{
				InsecureSkipVerify: true,
				Certificates:       []tls.Certificate{clientCertificate},
				MinVersion:         tls.VersionTLS12,
				MaxVersion:         tls.VersionTLS12,
				NextProtos:         []string{"h2"},
			},
		)
		if err == nil {
			state := conn.ConnectionState()
			_ = conn.Close()
			if state.Version != tls.VersionTLS12 {
				t.Fatalf("negotiated TLS version = %d, want TLS 1.2", state.Version)
			}
			if state.CipherSuite != tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256 {
				t.Fatalf("negotiated cipher suite = %d, want TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256", state.CipherSuite)
			}
			if state.CurveID != tls.X25519 {
				t.Fatalf("negotiated curve = %d, want X25519", state.CurveID)
			}
			return
		}
		lastErr = err
		if time.Now().After(deadline) {
			t.Fatalf("TLS override handshake failed: %v", lastErr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
