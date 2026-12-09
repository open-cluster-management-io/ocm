package grpc

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	certutil "k8s.io/client-go/util/cert"
	"k8s.io/client-go/util/keyutil"

	ocmfeature "open-cluster-management.io/api/feature"
	operatorv1 "open-cluster-management.io/api/operator/v1"

	testingcommon "open-cluster-management.io/ocm/pkg/common/testing"
	"open-cluster-management.io/ocm/pkg/features"
)

func TestSignCSR(t *testing.T) {
	cases := []struct {
		name            string
		csrs            []runtime.Object
		validateActions func(t *testing.T, actions []clienttesting.Action)
	}{
		{
			name: "no csr",
			csrs: []runtime.Object{},
			validateActions: func(t *testing.T, actions []clienttesting.Action) {
				testingcommon.AssertNoActions(t, actions)
			},
		},
		{
			name: "unapproved csr",
			csrs: []runtime.Object{
				&certificatesv1.CertificateSigningRequest{
					ObjectMeta: metav1.ObjectMeta{Name: "test_csr"},
				},
			},
			validateActions: func(t *testing.T, actions []clienttesting.Action) {
				testingcommon.AssertNoActions(t, actions)
			},
		},
		{
			name: "approved csr with cert",
			csrs: []runtime.Object{
				&certificatesv1.CertificateSigningRequest{
					ObjectMeta: metav1.ObjectMeta{Name: "test_csr"},
					Status: certificatesv1.CertificateSigningRequestStatus{
						Conditions: []certificatesv1.CertificateSigningRequestCondition{
							{
								Type: certificatesv1.CertificateApproved,
							},
						},
						Certificate: []byte("cert"),
					},
				},
			},
			validateActions: func(t *testing.T, actions []clienttesting.Action) {
				testingcommon.AssertNoActions(t, actions)
			},
		},
		{
			name: "wrong signer",
			csrs: []runtime.Object{
				&certificatesv1.CertificateSigningRequest{
					ObjectMeta: metav1.ObjectMeta{Name: "test_csr"},
					Spec: certificatesv1.CertificateSigningRequestSpec{
						SignerName: "wrong-signer",
					},
					Status: certificatesv1.CertificateSigningRequestStatus{
						Conditions: []certificatesv1.CertificateSigningRequestCondition{
							{
								Type: certificatesv1.CertificateApproved,
							},
						},
					},
				},
			},
			validateActions: func(t *testing.T, actions []clienttesting.Action) {
				testingcommon.AssertNoActions(t, actions)
			},
		},
		{
			name: "approved csr without cert",
			csrs: []runtime.Object{
				func() *certificatesv1.CertificateSigningRequest {
					clientKey, _ := keyutil.MakeEllipticPrivateKeyPEM()
					privateKey, _ := keyutil.ParsePrivateKeyPEM(clientKey)

					request, _ := certutil.MakeCSR(privateKey, &pkix.Name{CommonName: "test", Organization: []string{"test"}}, []string{"test.localhost"}, nil)

					return &certificatesv1.CertificateSigningRequest{
						ObjectMeta: metav1.ObjectMeta{
							Name: "test_csr",
						},
						Spec: certificatesv1.CertificateSigningRequestSpec{
							Usages: []certificatesv1.KeyUsage{
								certificatesv1.UsageClientAuth,
							},
							SignerName: operatorv1.GRPCAuthSigner,
							Username:   "system:open-cluster-management:test",
							Request:    request,
						},
						Status: certificatesv1.CertificateSigningRequestStatus{
							Conditions: []certificatesv1.CertificateSigningRequestCondition{
								{
									Type: certificatesv1.CertificateApproved,
								},
							},
						},
					}
				}(),
			},
			validateActions: func(t *testing.T, actions []clienttesting.Action) {
				testingcommon.AssertActions(t, actions, "update")
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ca, key, err := certutil.GenerateSelfSignedCertKey("test", []net.IP{}, []string{})
			if err != nil {
				t.Fatalf("Failed to generate self signed CA config: %v", err)
			}

			csrClient := kubefake.NewSimpleClientset(c.csrs...)
			csrInformers := informers.NewSharedInformerFactory(csrClient, 10*time.Minute)
			csrInformer := csrInformers.Certificates().V1().CertificateSigningRequests()
			for _, csr := range c.csrs {
				if err := csrInformer.Informer().GetStore().Add(csr); err != nil {
					t.Fatal(err)
				}
			}

			dir := t.TempDir()
			caFile := filepath.Join(dir, "tls.crt")
			caKeyFile := filepath.Join(dir, "tls.key")
			if err := os.WriteFile(caFile, ca, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(caKeyFile, key, 0600); err != nil {
				t.Fatal(err)
			}

			ctrl := &csrSignController{
				kubeClient: csrClient,
				csrLister:  csrInformer.Lister(),
				caFile:     caFile,
				caKeyFile:  caKeyFile,
				duration:   1 * time.Hour,
			}

			if err := ctrl.sync(t.Context(), testingcommon.NewFakeSyncContext(t, "test_csr"), "test_csr"); err != nil {
				t.Errorf("unexpected error: %v", err)
			}

			c.validateActions(t, csrClient.Actions())
		})
	}
}

func TestEventFilter(t *testing.T) {
	tests := []struct {
		name     string
		input    any
		expected bool
	}{
		{
			name:     "nil input",
			input:    nil,
			expected: false,
		},
		{
			name: "v1 CSR with matching signer",
			input: &certificatesv1.CertificateSigningRequest{
				Spec: certificatesv1.CertificateSigningRequestSpec{
					SignerName: operatorv1.GRPCAuthSigner,
				},
			},
			expected: true,
		},
		{
			name: "v1 CSR with non-matching signer",
			input: &certificatesv1.CertificateSigningRequest{
				Spec: certificatesv1.CertificateSigningRequestSpec{
					SignerName: "example.com/custom",
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := eventFilter(tt.input); got != tt.expected {
				t.Errorf("eventFilter() = %v, want %v", got, tt.expected)
			}
		})
	}
}

func TestGetCSRInfo(t *testing.T) {
	makeCSRRequest := func(t *testing.T, orgs []string) []byte {
		t.Helper()
		clientKey, err := keyutil.MakeEllipticPrivateKeyPEM()
		if err != nil {
			t.Fatalf("failed to make key: %v", err)
		}
		privateKey, err := keyutil.ParsePrivateKeyPEM(clientKey)
		if err != nil {
			t.Fatalf("failed to parse key: %v", err)
		}
		request, err := certutil.MakeCSR(privateKey, &pkix.Name{
			CommonName:   "system:open-cluster-management:cluster1:agent1",
			Organization: orgs,
		}, nil, nil)
		if err != nil {
			t.Fatalf("failed to make CSR: %v", err)
		}
		return request
	}

	cases := []struct {
		name             string
		csr              *certificatesv1.CertificateSigningRequest
		expectedUsername string
		expectedUID      string
		checkGroups      bool
		expectedGroups   []string
	}{
		{
			name: "username comes from annotation, not spec",
			csr: &certificatesv1.CertificateSigningRequest{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						operatorv1.CSRUsernameAnnotation: "system:open-cluster-management:cluster1:agent1",
					},
				},
				Spec: certificatesv1.CertificateSigningRequestSpec{
					Username: "system:serviceaccount:grpc-server:sa",
				},
			},
			expectedUsername: "system:open-cluster-management:cluster1:agent1",
		},
		{
			name: "uid is always empty regardless of spec",
			csr: &certificatesv1.CertificateSigningRequest{
				Spec: certificatesv1.CertificateSigningRequestSpec{
					UID: "grpc-server-sa-uid",
				},
			},
			expectedUID: "",
		},
		{
			name: "groups come from CSR request subject organization",
			csr: &certificatesv1.CertificateSigningRequest{
				Spec: certificatesv1.CertificateSigningRequestSpec{
					Groups:  []string{"system:serviceaccounts", "system:serviceaccounts:grpc-server"},
					Request: makeCSRRequest(t, []string{"system:open-cluster-management:cluster1"}),
				},
			},
			checkGroups:    true,
			expectedGroups: []string{"system:open-cluster-management:cluster1"},
		},
		{
			name: "groups are nil when no request body, ignoring spec groups from gRPC server SA",
			csr: &certificatesv1.CertificateSigningRequest{
				Spec: certificatesv1.CertificateSigningRequestSpec{
					Groups: []string{"system:serviceaccounts"},
				},
			},
			checkGroups:    true,
			expectedGroups: nil,
		},
		{
			name: "groups are nil when request body is malformed, ignoring spec groups from gRPC server SA",
			csr: &certificatesv1.CertificateSigningRequest{
				Spec: certificatesv1.CertificateSigningRequestSpec{
					Groups:  []string{"system:serviceaccounts"},
					Request: []byte("not-a-valid-pem-block"),
				},
			},
			checkGroups:    true,
			expectedGroups: nil,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			info := getCSRInfo(c.csr)
			if c.expectedUsername != "" && info.Username != c.expectedUsername {
				t.Errorf("expected username %q, got %q", c.expectedUsername, info.Username)
			}
			if info.UID != c.expectedUID {
				t.Errorf("expected uid %q, got %q", c.expectedUID, info.UID)
			}
			if c.checkGroups {
				if len(info.Groups) != len(c.expectedGroups) {
					t.Errorf("expected groups %v, got %v", c.expectedGroups, info.Groups)
				} else {
					for i, g := range c.expectedGroups {
						if info.Groups[i] != g {
							t.Errorf("expected group[%d] %q, got %q", i, g, info.Groups[i])
						}
					}
				}
			}
		})
	}
}

func newApprovedGRPCCSR(t *testing.T, name string) *certificatesv1.CertificateSigningRequest {
	t.Helper()
	clientKey, err := keyutil.MakeEllipticPrivateKeyPEM()
	if err != nil {
		t.Fatalf("failed to make key: %v", err)
	}
	privateKey, err := keyutil.ParsePrivateKeyPEM(clientKey)
	if err != nil {
		t.Fatalf("failed to parse key: %v", err)
	}
	request, err := certutil.MakeCSR(privateKey, &pkix.Name{CommonName: name, Organization: []string{"test"}}, []string{"test.localhost"}, nil)
	if err != nil {
		t.Fatalf("failed to make CSR: %v", err)
	}
	return &certificatesv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: certificatesv1.CertificateSigningRequestSpec{
			Usages:     []certificatesv1.KeyUsage{certificatesv1.UsageClientAuth},
			SignerName: operatorv1.GRPCAuthSigner,
			Username:   "system:open-cluster-management:test",
			Request:    request,
		},
		Status: certificatesv1.CertificateSigningRequestStatus{
			Conditions: []certificatesv1.CertificateSigningRequestCondition{{Type: certificatesv1.CertificateApproved}},
		},
	}
}

func writeSignerFiles(t *testing.T, dir, name string, certPEM, keyPEM []byte) (string, string) {
	t.Helper()
	certFile := filepath.Join(dir, name+".crt")
	keyFile := filepath.Join(dir, name+".key")
	if err := os.WriteFile(certFile, certPEM, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, keyPEM, 0600); err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile
}

func generateTestCA(t *testing.T, commonName string) ([]byte, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

func parseSigningCACert(t *testing.T, certPEM []byte) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(certPEM)
	if block == nil {
		t.Fatal("failed to decode CA certificate PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func signedCSRCertificate(t *testing.T, client *kubefake.Clientset, name string) *x509.Certificate {
	t.Helper()
	csr, err := client.CertificatesV1().CertificateSigningRequests().Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(csr.Status.Certificate)
	if block == nil {
		t.Fatalf("CSR %q has no signed certificate", name)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func TestNewGRPCHubDriverFailsFastOnSignerCertKeyProblems(t *testing.T) {
	if err := features.HubMutableFeatureGate.Add(ocmfeature.DefaultHubRegistrationFeatureGates); err != nil {
		t.Fatal(err)
	}
	ca1, key1 := generateTestCA(t, "ca1")
	ca2, key2 := generateTestCA(t, "ca2")
	_ = ca2
	_ = key1

	kubeClient := kubefake.NewSimpleClientset()
	kubeInformers := informers.NewSharedInformerFactory(kubeClient, 10*time.Minute)

	t.Run("missing signer files", func(t *testing.T) {
		dir := t.TempDir()
		_, err := NewGRPCHubDriver(kubeClient, kubeInformers, filepath.Join(dir, "missing.key"), filepath.Join(dir, "missing.crt"), time.Hour, nil)
		if err == nil || !strings.Contains(err.Error(), "failed to read CA cert file") {
			t.Fatalf("expected fail-fast cert read error, got %v", err)
		}
	})

	t.Run("mismatched signer pair", func(t *testing.T) {
		certFile, keyFile := writeSignerFiles(t, t.TempDir(), "signer", ca1, key2)
		_, err := NewGRPCHubDriver(kubeClient, kubeInformers, keyFile, certFile, time.Hour, nil)
		if err == nil || !strings.Contains(err.Error(), "signer cert/key pair mismatch") {
			t.Fatalf("expected fail-fast pair validation error, got %v", err)
		}
	})
}

func TestCSRSignControllerReloadsSignerFilesWithoutRecreation(t *testing.T) {
	ca1, key1 := generateTestCA(t, "ca1")
	ca2, key2 := generateTestCA(t, "ca2")
	ca1Cert := parseSigningCACert(t, ca1)
	ca2Cert := parseSigningCACert(t, ca2)

	csr1 := newApprovedGRPCCSR(t, "csr-1")
	client := kubefake.NewSimpleClientset(csr1.DeepCopy())
	csrFactory := informers.NewSharedInformerFactory(client, 10*time.Minute)
	csrInformer := csrFactory.Certificates().V1().CertificateSigningRequests()
	if err := csrInformer.Informer().GetStore().Add(csr1.DeepCopy()); err != nil {
		t.Fatal(err)
	}

	certFile, keyFile := writeSignerFiles(t, t.TempDir(), "signer", ca1, key1)
	ctrl := &csrSignController{
		kubeClient: client,
		csrLister:  csrInformer.Lister(),
		caFile:     certFile,
		caKeyFile:  keyFile,
		duration:   time.Hour,
	}

	if err := ctrl.sync(t.Context(), testingcommon.NewFakeSyncContext(t, csr1.Name), csr1.Name); err != nil {
		t.Fatal(err)
	}
	signedByCA1 := signedCSRCertificate(t, client, csr1.Name)
	if err := signedByCA1.CheckSignatureFrom(ca1Cert); err != nil {
		t.Fatalf("expected first CSR to be signed by CA1: %v", err)
	}

	// Hot swap the mounted signer secret without recreating the controller.
	if err := os.WriteFile(certFile, ca2, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, key2, 0600); err != nil {
		t.Fatal(err)
	}

	csr2 := newApprovedGRPCCSR(t, "csr-2")
	if _, err := client.CertificatesV1().CertificateSigningRequests().Create(t.Context(), csr2.DeepCopy(), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := csrInformer.Informer().GetStore().Add(csr2.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.sync(t.Context(), testingcommon.NewFakeSyncContext(t, csr2.Name), csr2.Name); err != nil {
		t.Fatal(err)
	}
	signedByCA2 := signedCSRCertificate(t, client, csr2.Name)
	if err := signedByCA2.CheckSignatureFrom(ca2Cert); err != nil {
		t.Fatalf("expected second CSR to be signed by CA2 after hot swap: %v", err)
	}
}

func TestLoadSignerPEMWithRetryRecoversFromTornPair(t *testing.T) {
	ca1, key1 := generateTestCA(t, "ca1")
	_, key2 := generateTestCA(t, "ca2")

	dir := t.TempDir()
	certFile, keyFile := writeSignerFiles(t, dir, "signer", ca1, key2)

	// Simulate kubelet switching the projected volume between the two reads:
	// the first pair is cert(CA1)+key(CA2), then the pair becomes consistent.
	go func() {
		time.Sleep(60 * time.Millisecond)
		_ = os.WriteFile(keyFile, key1, 0600)
	}()

	// Use a retry delay much longer than the concurrent swap so the write
	// reliably lands between attempts even when the test binary is under load.
	gotCert, gotKey, err := loadSignerPEMWithRetryDelay(t.Context(), certFile, keyFile, time.Second)
	if err != nil {
		t.Fatalf("expected transient torn pair to recover, got %v", err)
	}
	if _, err := tls.X509KeyPair(gotCert, gotKey); err != nil {
		t.Fatalf("expected a matched pair after retry, got %v", err)
	}
}

func TestLoadSignerPEMWithRetryPersistentMismatch(t *testing.T) {
	ca1, _ := generateTestCA(t, "ca1")
	_, key2 := generateTestCA(t, "ca2")

	certFile, keyFile := writeSignerFiles(t, t.TempDir(), "signer", ca1, key2)
	_, _, err := loadSignerPEMWithRetry(t.Context(), certFile, keyFile)
	if err == nil {
		t.Fatal("expected persistent mismatch error")
	}
	for _, expected := range []string{"failed to load matching signer cert/key", filepath.Base(certFile), filepath.Base(keyFile), "mismatch"} {
		if !strings.Contains(err.Error(), expected) {
			t.Errorf("expected error %q to contain %q", err, expected)
		}
	}
}
