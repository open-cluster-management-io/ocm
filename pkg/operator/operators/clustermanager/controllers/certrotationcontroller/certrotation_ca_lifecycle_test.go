package certrotationcontroller

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"testing"
	"time"

	"github.com/openshift/library-go/pkg/crypto"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	kubeinformers "k8s.io/client-go/informers"
	corev1informers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	fakekube "k8s.io/client-go/kubernetes/fake"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	certutil "k8s.io/client-go/util/cert"

	fakeoperatorclient "open-cluster-management.io/api/client/operator/clientset/versioned/fake"
	operatorinformers "open-cluster-management.io/api/client/operator/informers/externalversions"
	operatorapiv1 "open-cluster-management.io/api/operator/v1"
	"open-cluster-management.io/sdk-go/pkg/certrotation"

	testingcommon "open-cluster-management.io/ocm/pkg/common/testing"
	"open-cluster-management.io/ocm/pkg/operator/helpers"
)

type lifecycleCA struct {
	cert    *x509.Certificate
	certPEM []byte
	keyPEM  []byte
	key     *rsa.PrivateKey
}

func newLifecycleCA(t *testing.T, commonName string, notBefore, notAfter time.Time) lifecycleCA {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(notBefore.UnixNano()),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	keyDER := x509.MarshalPKCS1PrivateKey(key)
	return lifecycleCA{
		cert:    cert,
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		keyPEM:  pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: keyDER}),
		key:     key,
	}
}

func (ca lifecycleCA) newLeaf(t *testing.T, notBefore, notAfter time.Time, dnsNames []string, ips []net.IP) ([]byte, []byte, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(notBefore.UnixNano() + 1),
		Subject:               pkix.Name{CommonName: dnsNames[0]},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
		IPAddresses:           ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
		cert
}

func setCertRotationDurations(t *testing.T, signing, target, resync, prePublish, grace time.Duration) {
	t.Helper()
	oldSigning, oldTarget, oldResync := SigningCertValidity, TargetCertValidity, ResyncInterval
	oldPrePublish, oldGrace := SigningCertPrePublishDuration, GRPCServerCAPropagationGracePeriod
	SigningCertValidity, TargetCertValidity, ResyncInterval = signing, target, resync
	SigningCertPrePublishDuration, GRPCServerCAPropagationGracePeriod = prePublish, grace
	t.Cleanup(func() {
		SigningCertValidity, TargetCertValidity, ResyncInterval = oldSigning, oldTarget, oldResync
		SigningCertPrePublishDuration, GRPCServerCAPropagationGracePeriod = oldPrePublish, oldGrace
	})
}

func TestEffectiveSigningPrePublishDuration(t *testing.T) {
	cases := []struct {
		name                                    string
		signingValidity, targetValidity, resync time.Duration
		prePublish                              time.Duration
		expected                                time.Duration
	}{
		{
			name:            "production defaults use 30 days",
			signingValidity: 365 * 24 * time.Hour,
			targetValidity:  30 * 24 * time.Hour,
			resync:          10 * time.Minute,
			prePublish:      30 * 24 * time.Hour,
			expected:        30 * 24 * time.Hour,
		},
		{
			name:            "custom smaller window is preserved",
			signingValidity: 365 * 24 * time.Hour,
			targetValidity:  30 * 24 * time.Hour,
			resync:          10 * time.Minute,
			prePublish:      10 * 24 * time.Hour,
			expected:        10 * 24 * time.Hour,
		},
		{
			name:            "zero disables pre-publication",
			signingValidity: 365 * 24 * time.Hour,
			targetValidity:  30 * 24 * time.Hour,
			resync:          10 * time.Minute,
			prePublish:      0,
			expected:        0,
		},
		{
			name:            "negative disables pre-publication",
			signingValidity: 365 * 24 * time.Hour,
			targetValidity:  30 * 24 * time.Hour,
			resync:          10 * time.Minute,
			prePublish:      -time.Hour,
			expected:        0,
		},
		{
			name:            "short integration cycle clamps to zero",
			signingValidity: 30 * time.Second,
			targetValidity:  10 * time.Second,
			resync:          time.Second,
			prePublish:      30 * 24 * time.Hour,
			expected:        0,
		},
		{
			name:            "clamps to max safe overlap",
			signingValidity: 100 * 24 * time.Hour,
			targetValidity:  10 * 24 * time.Hour,
			resync:          time.Minute,
			prePublish:      30 * 24 * time.Hour,
			expected:        10*24*time.Hour - 2*time.Minute,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setCertRotationDurations(t, c.signingValidity, c.targetValidity, c.resync, c.prePublish, 3*24*time.Hour)
			if got := effectiveSigningPrePublishDuration(); got != c.expected {
				t.Fatalf("effectiveSigningPrePublishDuration() = %v, want %v", got, c.expected)
			}
		})
	}
}

func TestSigningPrePublishDurationForRotation(t *testing.T) {
	const namespace = "test"
	now := time.Now().Truncate(time.Second)
	safeMargin := TargetCertValidity + 2*ResyncInterval
	setCertRotationDurations(t, 365*24*time.Hour, 30*24*time.Hour, 10*time.Minute, 30*24*time.Hour, 3*24*time.Hour)

	newRotation := func(active lifecycleCA, staged *lifecycleCA) certrotation.SigningRotation {
		secret := tlsSecret(namespace, helpers.SignerSecret, active.certPEM, active.keyPEM)
		if staged != nil {
			secret.Data[certrotation.NextTLSCertKey] = staged.certPEM
			secret.Data[certrotation.NextTLSKeyKey] = staged.keyPEM
		}
		return certrotation.SigningRotation{
			Namespace: namespace,
			Name:      helpers.SignerSecret,
			Lister:    newSecretLister(t, secret),
		}
	}

	healthy := newLifecycleCA(t, "healthy", now.Add(-293*24*time.Hour), now.Add(72*24*time.Hour))
	late := newLifecycleCA(t, "late", now.Add(-330*24*time.Hour), now.Add(35*24*time.Hour))
	belowFloor := newLifecycleCA(t, "below-floor", now.Add(-360*24*time.Hour), now.Add(5*24*time.Hour))
	nearExpiry := newLifecycleCA(t, "near-expiry", now.Add(-4*time.Hour), now.Add(time.Hour))
	staged := newLifecycleCA(t, "staged", now.Add(-time.Hour), now.Add(364*24*time.Hour))
	oldStaged := newLifecycleCA(t, "old-staged", now.Add(-10*24*time.Hour), now.Add(355*24*time.Hour))
	constrained := newLifecycleCA(t, "constrained", now.Add(-330*24*time.Hour), now.Add(40*24*time.Hour))

	cases := []struct {
		name     string
		rotation certrotation.SigningRotation
		expected time.Duration
	}{
		{
			name:     "healthy default stages for the full pre-publication window",
			rotation: newRotation(healthy, nil),
			expected: 30 * 24 * time.Hour,
		},
		{
			name:     "late first staging is bounded by remaining active life",
			rotation: newRotation(late, nil),
			expected: 35*24*time.Hour - safeMargin,
		},
		{
			name:     "remaining active life below the overlap floor replaces immediately",
			rotation: newRotation(belowFloor, nil),
			expected: 0,
		},
		{
			name:     "staged CA with active near expiry promotes immediately",
			rotation: newRotation(nearExpiry, &staged),
			expected: time.Nanosecond,
		},
		{
			name:     "staged CA with a constrained window uses the remaining window",
			rotation: newRotation(constrained, &oldStaged),
			expected: 50*24*time.Hour - safeMargin,
		},
		{
			name: "missing signer secret keeps the base duration",
			rotation: certrotation.SigningRotation{
				Namespace: namespace,
				Name:      helpers.SignerSecret,
				Lister:    newSecretLister(t),
			},
			expected: 30 * 24 * time.Hour,
		},
		{
			name: "unreadable active certificate keeps the base duration",
			rotation: func() certrotation.SigningRotation {
				secret := tlsSecret(namespace, helpers.SignerSecret, []byte("not a cert"), healthy.keyPEM)
				return certrotation.SigningRotation{Namespace: namespace, Name: helpers.SignerSecret, Lister: newSecretLister(t, secret)}
			}(),
			expected: 30 * 24 * time.Hour,
		},
		{
			name: "unreadable staged certificate keeps the base duration",
			rotation: func() certrotation.SigningRotation {
				secret := tlsSecret(namespace, helpers.SignerSecret, healthy.certPEM, healthy.keyPEM)
				secret.Data[certrotation.NextTLSCertKey] = []byte("not a cert")
				secret.Data[certrotation.NextTLSKeyKey] = staged.keyPEM
				return certrotation.SigningRotation{Namespace: namespace, Name: helpers.SignerSecret, Lister: newSecretLister(t, secret)}
			}(),
			expected: 30 * 24 * time.Hour,
		},
		{
			name: "unreadable staged certificate with active below overlap floor replaces immediately",
			rotation: func() certrotation.SigningRotation {
				secret := tlsSecret(namespace, helpers.SignerSecret, belowFloor.certPEM, belowFloor.keyPEM)
				secret.Data[certrotation.NextTLSCertKey] = []byte("not a cert")
				secret.Data[certrotation.NextTLSKeyKey] = staged.keyPEM
				return certrotation.SigningRotation{Namespace: namespace, Name: helpers.SignerSecret, Lister: newSecretLister(t, secret)}
			}(),
			expected: 0,
		},
		{
			name: "mismatched staged key with active below overlap floor replaces immediately",
			rotation: func() certrotation.SigningRotation {
				secret := tlsSecret(namespace, helpers.SignerSecret, belowFloor.certPEM, belowFloor.keyPEM)
				secret.Data[certrotation.NextTLSCertKey] = staged.certPEM
				secret.Data[certrotation.NextTLSKeyKey] = healthy.keyPEM
				return certrotation.SigningRotation{Namespace: namespace, Name: helpers.SignerSecret, Lister: newSecretLister(t, secret)}
			}(),
			expected: 0,
		},
		{
			name: "expired staged certificate with active below overlap floor replaces immediately",
			rotation: func() certrotation.SigningRotation {
				expiredStaged := newLifecycleCA(t, "expired-staged", now.Add(-48*time.Hour), now.Add(-time.Hour))
				secret := tlsSecret(namespace, helpers.SignerSecret, belowFloor.certPEM, belowFloor.keyPEM)
				secret.Data[certrotation.NextTLSCertKey] = expiredStaged.certPEM
				secret.Data[certrotation.NextTLSKeyKey] = expiredStaged.keyPEM
				return certrotation.SigningRotation{Namespace: namespace, Name: helpers.SignerSecret, Lister: newSecretLister(t, secret)}
			}(),
			expected: 0,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := signingPrePublishDurationForRotation(c.rotation, now); got != c.expected {
				t.Fatalf("signingPrePublishDurationForRotation() = %v, want %v", got, c.expected)
			}
		})
	}
}

func TestSigningPrePublishDurationForRotationPreservesShortCycleClamp(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	setCertRotationDurations(t, 30*time.Second, 10*time.Second, time.Second, 30*24*time.Hour, 3*24*time.Hour)
	active := newLifecycleCA(t, "short-cycle", now.Add(-25*time.Second), now.Add(5*time.Second))
	secret := tlsSecret("test", helpers.SignerSecret, active.certPEM, active.keyPEM)
	rotation := certrotation.SigningRotation{
		Namespace: "test",
		Name:      helpers.SignerSecret,
		Lister:    newSecretLister(t, secret),
	}
	if got := signingPrePublishDurationForRotation(rotation, now); got != 0 {
		t.Fatalf("short-cycle duration = %v, want 0", got)
	}
}

type failingSecretLister struct{ err error }

func (l failingSecretLister) Secrets(string) corev1listers.SecretNamespaceLister {
	return failingSecretNamespaceLister(l)
}

func (l failingSecretLister) List(labels.Selector) ([]*corev1.Secret, error) {
	return nil, l.err
}

type failingSecretNamespaceLister struct{ err error }

func (l failingSecretNamespaceLister) Get(string) (*corev1.Secret, error) { return nil, l.err }
func (l failingSecretNamespaceLister) List(labels.Selector) ([]*corev1.Secret, error) {
	return nil, l.err
}

func newSecretLister(t *testing.T, secrets ...*corev1.Secret) corev1listers.SecretLister {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for _, secret := range secrets {
		if err := indexer.Add(secret); err != nil {
			t.Fatal(err)
		}
	}
	return corev1listers.NewSecretLister(indexer)
}

func tlsSecret(namespace, name string, certPEM, keyPEM []byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Type:       corev1.SecretTypeTLS,
		Data: map[string][]byte{
			corev1.TLSCertKey:       certPEM,
			corev1.TLSPrivateKeyKey: keyPEM,
		},
	}
}

func TestShouldDeferGRPCServerTargetRotation(t *testing.T) {
	namespace := "open-cluster-management"
	now := time.Now()
	oldCA := newLifecycleCA(t, "old-ca", now.Add(-100*24*time.Hour), now.Add(265*24*time.Hour))
	leafDNS := []string{"test-grpc-server.open-cluster-management.svc", "10.0.0.1"}
	leafIPs := []net.IP{net.ParseIP("10.0.0.1")}
	validLeafCert, validLeafKey, _ := oldCA.newLeaf(t, now.Add(-10*24*time.Hour), now.Add(20*24*time.Hour), leafDNS, leafIPs)
	expiredLeafCert, expiredLeafKey, _ := oldCA.newLeaf(t, now.Add(-40*24*time.Hour), now.Add(-time.Hour), leafDNS, leafIPs)
	shortLeafCert, shortLeafKey, _ := oldCA.newLeaf(t, now.Add(-29*24*time.Hour), now.Add(2*24*time.Hour), leafDNS, leafIPs)

	cases := []struct {
		name              string
		grace             time.Duration
		activeNotBefore   time.Time
		secret            *corev1.Secret
		lister            corev1listers.SecretLister
		omitOldCA         bool
		leafCA            lifecycleCA
		leafCert, leafKey []byte
		hostNames         []string
		signedByActive    bool
		targetValidity    time.Duration
		expected          bool
	}{
		{
			name:            "defers fresh active CA while old leaf is valid",
			grace:           3 * 24 * time.Hour,
			activeNotBefore: now.Add(-time.Hour),
			secret:          tlsSecret(namespace, helpers.GRPCServerSecret, validLeafCert, validLeafKey),
			leafCA:          oldCA,
			leafCert:        validLeafCert,
			leafKey:         validLeafKey,
			hostNames:       []string{leafDNS[0], "10.0.0.1"},
			expected:        true,
		},
		{
			name:            "grace disabled bypasses deferral",
			grace:           0,
			activeNotBefore: now.Add(-time.Hour),
			secret:          tlsSecret(namespace, helpers.GRPCServerSecret, validLeafCert, validLeafKey),
			leafCA:          oldCA,
			leafCert:        validLeafCert,
			leafKey:         validLeafKey,
			hostNames:       []string{leafDNS[0], "10.0.0.1"},
			expected:        false,
		},
		{
			name:            "missing secret bypasses deferral",
			grace:           3 * 24 * time.Hour,
			activeNotBefore: now.Add(-time.Hour),
			leafCA:          oldCA,
			leafCert:        validLeafCert,
			leafKey:         validLeafKey,
			hostNames:       []string{leafDNS[0], "10.0.0.1"},
			expected:        false,
		},
		{
			name:            "lister error bypasses deferral",
			grace:           3 * 24 * time.Hour,
			activeNotBefore: now.Add(-time.Hour),
			lister:          failingSecretLister{err: errors.New("cache unavailable")},
			leafCA:          oldCA,
			leafCert:        validLeafCert,
			leafKey:         validLeafKey,
			hostNames:       []string{leafDNS[0], "10.0.0.1"},
			expected:        false,
		},
		{
			name:            "empty tls.crt bypasses deferral",
			grace:           3 * 24 * time.Hour,
			activeNotBefore: now.Add(-time.Hour),
			secret:          tlsSecret(namespace, helpers.GRPCServerSecret, nil, validLeafKey),
			leafCA:          oldCA,
			leafCert:        validLeafCert,
			leafKey:         validLeafKey,
			hostNames:       []string{leafDNS[0], "10.0.0.1"},
			expected:        false,
		},
		{
			name:            "empty tls.key bypasses deferral",
			grace:           3 * 24 * time.Hour,
			activeNotBefore: now.Add(-time.Hour),
			secret:          tlsSecret(namespace, helpers.GRPCServerSecret, validLeafCert, nil),
			leafCA:          oldCA,
			leafCert:        validLeafCert,
			leafKey:         validLeafKey,
			hostNames:       []string{leafDNS[0], "10.0.0.1"},
			expected:        false,
		},
		{
			name:            "bad PEM bypasses deferral",
			grace:           3 * 24 * time.Hour,
			activeNotBefore: now.Add(-time.Hour),
			secret:          tlsSecret(namespace, helpers.GRPCServerSecret, []byte("not a certificate"), validLeafKey),
			leafCA:          oldCA,
			leafCert:        validLeafCert,
			leafKey:         validLeafKey,
			hostNames:       []string{leafDNS[0], "10.0.0.1"},
			expected:        false,
		},
		{
			name:            "expired leaf bypasses deferral",
			grace:           3 * 24 * time.Hour,
			activeNotBefore: now.Add(-time.Hour),
			secret:          tlsSecret(namespace, helpers.GRPCServerSecret, expiredLeafCert, expiredLeafKey),
			leafCA:          oldCA,
			leafCert:        expiredLeafCert,
			leafKey:         expiredLeafKey,
			hostNames:       []string{leafDNS[0], "10.0.0.1"},
			expected:        false,
		},
		{
			name:            "leaf at safety floor bypasses deferral",
			grace:           3 * 24 * time.Hour,
			activeNotBefore: now.Add(-time.Hour),
			secret:          tlsSecret(namespace, helpers.GRPCServerSecret, shortLeafCert, shortLeafKey),
			leafCA:          oldCA,
			leafCert:        shortLeafCert,
			leafKey:         shortLeafKey,
			hostNames:       []string{leafDNS[0], "10.0.0.1"},
			expected:        false,
		},
		{
			name:            "leaf already signed by active CA bypasses deferral",
			grace:           3 * 24 * time.Hour,
			activeNotBefore: now.Add(-time.Hour),
			secret:          tlsSecret(namespace, helpers.GRPCServerSecret, validLeafCert, validLeafKey),
			leafCA:          oldCA,
			leafCert:        validLeafCert,
			leafKey:         validLeafKey,
			hostNames:       []string{leafDNS[0], "10.0.0.1"},
			signedByActive:  true,
			expected:        false,
		},
		{
			name:            "issuer absent from bundle bypasses deferral",
			grace:           3 * 24 * time.Hour,
			activeNotBefore: now.Add(-time.Hour),
			secret:          tlsSecret(namespace, helpers.GRPCServerSecret, validLeafCert, validLeafKey),
			leafCA:          oldCA,
			leafCert:        validLeafCert,
			leafKey:         validLeafKey,
			omitOldCA:       true,
			hostNames:       []string{leafDNS[0], "10.0.0.1"},
			expected:        false,
		},
		{
			name:            "SAN mismatch bypasses deferral",
			grace:           3 * 24 * time.Hour,
			activeNotBefore: now.Add(-time.Hour),
			secret:          tlsSecret(namespace, helpers.GRPCServerSecret, validLeafCert, validLeafKey),
			leafCA:          oldCA,
			leafCert:        validLeafCert,
			leafKey:         validLeafKey,
			hostNames:       []string{"other-grpc-server.open-cluster-management.svc"},
			expected:        false,
		},
		{
			name:            "grace elapsed bypasses deferral",
			grace:           3 * 24 * time.Hour,
			activeNotBefore: now.Add(-4 * 24 * time.Hour),
			secret:          tlsSecret(namespace, helpers.GRPCServerSecret, validLeafCert, validLeafKey),
			leafCA:          oldCA,
			leafCert:        validLeafCert,
			leafKey:         validLeafKey,
			hostNames:       []string{leafDNS[0], "10.0.0.1"},
			expected:        false,
		},
		{
			name:            "scheduled promotion is already outside grace",
			grace:           3 * 24 * time.Hour,
			activeNotBefore: now.Add(-30 * 24 * time.Hour),
			secret:          tlsSecret(namespace, helpers.GRPCServerSecret, validLeafCert, validLeafKey),
			leafCA:          oldCA,
			leafCert:        validLeafCert,
			leafKey:         validLeafKey,
			hostNames:       []string{leafDNS[0], "10.0.0.1"},
			expected:        false,
		},
		{
			name:            "effective grace is capped by target validity",
			grace:           3 * 24 * time.Hour,
			activeNotBefore: now.Add(-2*24*time.Hour - time.Minute),
			secret:          tlsSecret(namespace, helpers.GRPCServerSecret, validLeafCert, validLeafKey),
			leafCA:          oldCA,
			leafCert:        validLeafCert,
			leafKey:         validLeafKey,
			hostNames:       []string{leafDNS[0], "10.0.0.1"},
			targetValidity:  20 * 24 * time.Hour,
			expected:        false,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			targetValidity := c.targetValidity
			if targetValidity == 0 {
				targetValidity = 30 * 24 * time.Hour
			}
			setCertRotationDurations(t, 365*24*time.Hour, targetValidity, 10*time.Minute, 30*24*time.Hour, c.grace)
			activeCA := newLifecycleCA(t, "active-ca", c.activeNotBefore, now.Add(365*24*time.Hour))
			leafSigner := c.leafCA
			secret := c.secret
			if c.signedByActive {
				leafCert, leafKey, _ := activeCA.newLeaf(t, now.Add(-10*24*time.Hour), now.Add(20*24*time.Hour), leafDNS, leafIPs)
				secret = tlsSecret(namespace, helpers.GRPCServerSecret, leafCert, leafKey)
			}

			lister := c.lister
			if lister == nil {
				if secret == nil {
					lister = newSecretLister(t)
				} else {
					lister = newSecretLister(t, secret)
				}
			}

			bundle := []*x509.Certificate{activeCA.cert}
			if !c.omitOldCA {
				bundle = append(bundle, leafSigner.cert)
			}

			activeCryptoCA, err := crypto.GetCAFromBytes(activeCA.certPEM, activeCA.keyPEM)
			if err != nil {
				t.Fatal(err)
			}
			targetRotation := certrotation.TargetRotation{
				Namespace: namespace,
				Name:      helpers.GRPCServerSecret,
				HostNames: c.hostNames,
				Lister:    lister,
			}
			if got := shouldDeferGRPCServerTargetRotation(targetRotation, activeCryptoCA, bundle); got != c.expected {
				t.Fatalf("shouldDeferGRPCServerTargetRotation() = %v, want %v", got, c.expected)
			}
		})
	}
}

func newCALifecycleHarness(t *testing.T, cm *operatorapiv1.ClusterManager, objects ...runtime.Object) *caLifecycleHarness {
	t.Helper()
	namespace := helpers.ClusterManagerNamespace(cm.Name, cm.Spec.DeployOption.Mode)
	baseObjects := []runtime.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}},
	}
	baseObjects = append(baseObjects, objects...)
	client := fakekube.NewSimpleClientset(baseObjects...)

	kubeFactory := kubeinformers.NewSharedInformerFactory(client, 0)
	secretInformer := kubeFactory.Core().V1().Secrets()
	configMapInformer := kubeFactory.Core().V1().ConfigMaps()
	seedSecretStore(t, client, secretInformer)
	seedConfigMapStore(t, client, configMapInformer)

	operatorClient := fakeoperatorclient.NewSimpleClientset(cm.DeepCopy())
	operatorFactory := operatorinformers.NewSharedInformerFactory(operatorClient, 0)
	clusterManagerInformer := operatorFactory.Operator().V1().ClusterManagers()
	if err := clusterManagerInformer.Informer().GetStore().Add(cm.DeepCopy()); err != nil {
		t.Fatal(err)
	}

	secretInformers := map[string]corev1informers.SecretInformer{
		helpers.SignerSecret:                    secretInformer,
		helpers.RegistrationWebhookSecret:       secretInformer,
		helpers.WorkWebhookSecret:               secretInformer,
		helpers.AddonWebhookSecret:              secretInformer,
		helpers.GRPCServerSecret:                secretInformer,
		helpers.PlacementDebugServingCertSecret: secretInformer,
	}
	controller := &certRotationController{
		rotationMap:          make(map[string]rotations),
		kubeClient:           client,
		secretInformers:      secretInformers,
		configMapInformer:    configMapInformer,
		clusterManagerLister: clusterManagerInformer.Lister(),
	}
	return &caLifecycleHarness{
		t:                 t,
		client:            client,
		secretInformer:    secretInformer,
		configMapInformer: configMapInformer,
		controller:        controller,
		syncContext:       testingcommon.NewFakeSyncContext(t, cm.Name),
		namespace:         namespace,
		cmName:            cm.Name,
	}
}

type caLifecycleHarness struct {
	t                 *testing.T
	client            *fakekube.Clientset
	secretInformer    corev1informers.SecretInformer
	configMapInformer corev1informers.ConfigMapInformer
	controller        *certRotationController
	syncContext       *testingcommon.FakeSyncContext
	namespace         string
	cmName            string
}

func seedSecretStore(t *testing.T, client kubernetes.Interface, informer corev1informers.SecretInformer) {
	t.Helper()
	list, err := client.CoreV1().Secrets("").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range list.Items {
		if err := informer.Informer().GetStore().Add(list.Items[i].DeepCopy()); err != nil {
			t.Fatal(err)
		}
	}
}

func seedConfigMapStore(t *testing.T, client kubernetes.Interface, informer corev1informers.ConfigMapInformer) {
	t.Helper()
	list, err := client.CoreV1().ConfigMaps("").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range list.Items {
		if err := informer.Informer().GetStore().Add(list.Items[i].DeepCopy()); err != nil {
			t.Fatal(err)
		}
	}
}

func (h *caLifecycleHarness) refreshStores(t *testing.T) {
	t.Helper()
	secretList, err := h.client.CoreV1().Secrets("").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range secretList.Items {
		secret := secretList.Items[i].DeepCopy()
		store := h.secretInformer.Informer().GetStore()
		if err := store.Update(secret); err != nil {
			if err := store.Add(secret); err != nil {
				t.Fatal(err)
			}
		}
	}
	configMapList, err := h.client.CoreV1().ConfigMaps("").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range configMapList.Items {
		configMap := configMapList.Items[i].DeepCopy()
		store := h.configMapInformer.Informer().GetStore()
		if err := store.Update(configMap); err != nil {
			if err := store.Add(configMap); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func (h *caLifecycleHarness) sync(t *testing.T) error {
	t.Helper()
	err := h.controller.sync(t.Context(), h.syncContext, h.cmName)
	h.refreshStores(t)
	return err
}

func (h *caLifecycleHarness) secret(t *testing.T, name string) *corev1.Secret {
	t.Helper()
	secret, err := h.client.CoreV1().Secrets(h.namespace).Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return secret
}

func (h *caLifecycleHarness) configMapWrites() int {
	count := 0
	for _, action := range h.client.Actions() {
		if action.GetResource().Resource != "configmaps" {
			continue
		}
		if action.GetVerb() == "create" || action.GetVerb() == "update" {
			count++
		}
	}
	return count
}

func bundleCerts(t *testing.T, client kubernetes.Interface, namespace string) []*x509.Certificate {
	t.Helper()
	cm, err := client.CoreV1().ConfigMaps(namespace).Get(t.Context(), helpers.CaBundleConfigmap, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	certs, err := certutil.ParseCertsPEM([]byte(cm.Data["ca-bundle.crt"]))
	if err != nil {
		t.Fatal(err)
	}
	return certs
}

func parsePEMCertificate(t *testing.T, data []byte) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(data)
	if block == nil {
		t.Fatal("missing certificate PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func TestCertRotationPrePublishStagePromoteAndCleanup(t *testing.T) {
	setCertRotationDurations(t, 365*24*time.Hour, 30*24*time.Hour, 10*time.Minute, 30*24*time.Hour, 3*24*time.Hour)
	now := time.Now()
	cm := newClusterManager(testClusterManagerNameDefault, operatorapiv1.InstallModeDefault)
	namespace := helpers.ClusterManagerNamespace(cm.Name, cm.Spec.DeployOption.Mode)
	grpcHostNames := []string{fmt.Sprintf("%s-grpc-server.%s.svc", cm.Name, namespace)}

	oldCA := newLifecycleCA(t, "old-ca", now.Add(-293*24*time.Hour), now.Add(72*24*time.Hour))
	grpcLeafCert, grpcLeafKey, grpcLeaf := oldCA.newLeaf(t, now.Add(-24*time.Hour), now.Add(29*24*time.Hour), grpcHostNames, nil)

	harness := newCALifecycleHarness(t, cm,
		tlsSecret(namespace, helpers.SignerSecret, oldCA.certPEM, oldCA.keyPEM),
		tlsSecret(namespace, helpers.GRPCServerSecret, grpcLeafCert, grpcLeafKey),
	)
	if err := harness.sync(t); err != nil {
		t.Fatal(err)
	}

	signer := harness.secret(t, helpers.SignerSecret)
	if len(signer.Data[certrotation.NextTLSCertKey]) == 0 || len(signer.Data[certrotation.NextTLSKeyKey]) == 0 {
		t.Fatal("expected a staged signing CA in signer secret")
	}
	staged := parsePEMCertificate(t, signer.Data[certrotation.NextTLSCertKey])
	bundle := bundleCerts(t, harness.client, namespace)
	if len(bundle) != 2 || !bytes.Equal(bundle[0].Raw, staged.Raw) || !bytes.Equal(bundle[1].Raw, oldCA.cert.Raw) {
		t.Fatalf("expected bundle [staged, old], got %d certs", len(bundle))
	}
	if !bytes.Equal(harness.secret(t, helpers.GRPCServerSecret).Data[corev1.TLSCertKey], grpcLeafCert) {
		t.Fatal("expected grpc serving leaf signed by old CA to be retained during pre-publication")
	}
	if err := grpcLeaf.CheckSignatureFrom(oldCA.cert); err != nil {
		t.Fatalf("expected retained grpc leaf to be signed by old CA: %v", err)
	}

	// An unchanged second reconciliation must not rewrite the CA bundle.
	writesBefore := harness.configMapWrites()
	if err := harness.sync(t); err != nil {
		t.Fatal(err)
	}
	if writesAfter := harness.configMapWrites(); writesAfter != writesBefore {
		t.Fatalf("expected zero extra ConfigMap writes, got %d extra", writesAfter-writesBefore)
	}

	// Simulate the active CA approaching expiry while the staged CA is still present.
	// The bounded pre-publication window must promote the existing staged CA immediately
	// rather than staging for another 30d or minting a different CA.
	nearExpiryActive := newLifecycleCA(t, "old-ca-near-expiry", now.Add(-4*time.Hour), now.Add(time.Hour))
	signer.Data[corev1.TLSCertKey] = nearExpiryActive.certPEM
	signer.Data[corev1.TLSPrivateKeyKey] = nearExpiryActive.keyPEM
	if _, err := harness.client.CoreV1().Secrets(namespace).Update(t.Context(), signer, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	harness.refreshStores(t)
	if err := harness.sync(t); err != nil {
		t.Fatal(err)
	}

	signer = harness.secret(t, helpers.SignerSecret)
	if promoted := parsePEMCertificate(t, signer.Data[corev1.TLSCertKey]); !bytes.Equal(promoted.Raw, staged.Raw) {
		t.Fatal("expected staged CA to be promoted to active signer")
	}
	if len(signer.Data[certrotation.NextTLSCertKey]) != 0 {
		t.Fatal("expected staged CA keys to be cleaned up after promotion")
	}
	bundle = bundleCerts(t, harness.client, namespace)
	if len(bundle) != 2 || !bytes.Equal(bundle[0].Raw, staged.Raw) || !bytes.Equal(bundle[1].Raw, oldCA.cert.Raw) {
		t.Fatalf("expected bundle [new-active, old] after promotion, got %d certs", len(bundle))
	}
	if !bytes.Equal(harness.secret(t, helpers.GRPCServerSecret).Data[corev1.TLSCertKey], grpcLeafCert) {
		t.Fatal("expected grpc serving leaf to remain signed by old CA while old CA is still in bundle")
	}

	// Simulate the old CA expiring. The bundle must drop it and the serving leaf must
	// rotate to the new active CA once its issuer is gone.
	expiredOld := newLifecycleCA(t, "old-ca-expired", now.Add(-100*24*time.Hour), now.Add(-time.Hour))
	cmObj, err := harness.client.CoreV1().ConfigMaps(namespace).Get(t.Context(), helpers.CaBundleConfigmap, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cmObj.Data["ca-bundle.crt"] = string(signer.Data[corev1.TLSCertKey]) + string(expiredOld.certPEM)
	if _, err := harness.client.CoreV1().ConfigMaps(namespace).Update(t.Context(), cmObj, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	harness.refreshStores(t)
	if err := harness.sync(t); err != nil {
		t.Fatal(err)
	}
	bundle = bundleCerts(t, harness.client, namespace)
	if len(bundle) != 1 || !bytes.Equal(bundle[0].Raw, staged.Raw) {
		t.Fatalf("expected expired old CA to be cleaned up, got %d certs", len(bundle))
	}
	rotatedLeaf := parsePEMCertificate(t, harness.secret(t, helpers.GRPCServerSecret).Data[corev1.TLSCertKey])
	if err := rotatedLeaf.CheckSignatureFrom(staged); err != nil {
		t.Fatalf("expected grpc serving leaf to rotate to new active CA after cleanup: %v", err)
	}
}

func TestCertRotationLateFirstStagingIsBounded(t *testing.T) {
	setCertRotationDurations(t, 365*24*time.Hour, 30*24*time.Hour, 10*time.Minute, 30*24*time.Hour, 3*24*time.Hour)
	now := time.Now()
	cm := newClusterManager(testClusterManagerNameDefault, operatorapiv1.InstallModeDefault)
	namespace := helpers.ClusterManagerNamespace(cm.Name, cm.Spec.DeployOption.Mode)

	// The active CA is already past its rotation threshold but still has several weeks
	// left. A late first staging must not stage for the full 30d.
	active := newLifecycleCA(t, "late-active", now.Add(-330*24*time.Hour), now.Add(35*24*time.Hour))
	harness := newCALifecycleHarness(t, cm,
		tlsSecret(namespace, helpers.SignerSecret, active.certPEM, active.keyPEM),
	)
	if err := harness.sync(t); err != nil {
		t.Fatal(err)
	}

	signer := harness.secret(t, helpers.SignerSecret)
	if !bytes.Equal(signer.Data[corev1.TLSCertKey], active.certPEM) {
		t.Fatal("expected the active CA to be retained while the next CA is staged")
	}
	if len(signer.Data[certrotation.NextTLSCertKey]) == 0 || len(signer.Data[certrotation.NextTLSKeyKey]) == 0 {
		t.Fatal("expected a staged signing CA")
	}
}

func TestCertRotationBelowOverlapFloorReplacesImmediately(t *testing.T) {
	setCertRotationDurations(t, 365*24*time.Hour, 30*24*time.Hour, 10*time.Minute, 30*24*time.Hour, 3*24*time.Hour)
	now := time.Now()
	cm := newClusterManager(testClusterManagerNameDefault, operatorapiv1.InstallModeDefault)
	namespace := helpers.ClusterManagerNamespace(cm.Name, cm.Spec.DeployOption.Mode)

	active := newLifecycleCA(t, "short-active", now.Add(-360*24*time.Hour), now.Add(5*24*time.Hour))
	harness := newCALifecycleHarness(t, cm,
		tlsSecret(namespace, helpers.SignerSecret, active.certPEM, active.keyPEM),
	)
	if err := harness.sync(t); err != nil {
		t.Fatal(err)
	}

	signer := harness.secret(t, helpers.SignerSecret)
	if bytes.Equal(signer.Data[corev1.TLSCertKey], active.certPEM) {
		t.Fatal("expected an immediate single-step CA replacement below the overlap floor")
	}
	if len(signer.Data[certrotation.NextTLSCertKey]) != 0 || len(signer.Data[certrotation.NextTLSKeyKey]) != 0 {
		t.Fatal("expected no staged CA after an immediate replacement")
	}
}

func TestCertRotationStagedCANearExpiryPromotesImmediately(t *testing.T) {
	setCertRotationDurations(t, 365*24*time.Hour, 30*24*time.Hour, 10*time.Minute, 30*24*time.Hour, 3*24*time.Hour)
	now := time.Now()
	cm := newClusterManager(testClusterManagerNameDefault, operatorapiv1.InstallModeDefault)
	namespace := helpers.ClusterManagerNamespace(cm.Name, cm.Spec.DeployOption.Mode)

	// Keep the active CA inside the gRPC propagation grace period so the serving leaf
	// assertion in the cleanup test stays valid, while putting it past its rotation
	// threshold and too close to expiry to continue staging.
	active := newLifecycleCA(t, "active-near-expiry", now.Add(-4*time.Hour), now.Add(time.Hour))
	staged := newLifecycleCA(t, "staged-ca", now.Add(-time.Hour), now.Add(364*24*time.Hour))
	signerSecret := tlsSecret(namespace, helpers.SignerSecret, active.certPEM, active.keyPEM)
	signerSecret.Data[certrotation.NextTLSCertKey] = staged.certPEM
	signerSecret.Data[certrotation.NextTLSKeyKey] = staged.keyPEM

	harness := newCALifecycleHarness(t, cm, signerSecret)
	if err := harness.sync(t); err != nil {
		t.Fatal(err)
	}

	signer := harness.secret(t, helpers.SignerSecret)
	if !bytes.Equal(signer.Data[corev1.TLSCertKey], staged.certPEM) {
		t.Fatal("expected the existing staged CA to be promoted without minting a different CA")
	}
	if len(signer.Data[certrotation.NextTLSCertKey]) != 0 || len(signer.Data[certrotation.NextTLSKeyKey]) != 0 {
		t.Fatal("expected the staged CA keys to be cleared after promotion")
	}
}

func TestGRPCServerRotationDeferralDoesNotAffectWebhook(t *testing.T) {
	setCertRotationDurations(t, 365*24*time.Hour, 30*24*time.Hour, 10*time.Minute, 30*24*time.Hour, 3*24*time.Hour)
	now := time.Now()
	cm := newClusterManager(testClusterManagerNameDefault, operatorapiv1.InstallModeDefault)
	namespace := helpers.ClusterManagerNamespace(cm.Name, cm.Spec.DeployOption.Mode)
	grpcHostNames := []string{fmt.Sprintf("%s-grpc-server.%s.svc", cm.Name, namespace)}
	webhookHostNames := []string{fmt.Sprintf("%s.%s.svc", helpers.RegistrationWebhookService, namespace)}

	oldCA := newLifecycleCA(t, "old-ca", now.Add(-100*24*time.Hour), now.Add(265*24*time.Hour))
	grpcLeafCert, grpcLeafKey, _ := oldCA.newLeaf(t, now.Add(-24*time.Hour), now.Add(29*24*time.Hour), grpcHostNames, nil)
	webhookLeafCert, webhookLeafKey, webhookLeaf := oldCA.newLeaf(t, now.Add(-29*24*time.Hour), now.Add(24*time.Hour), webhookHostNames, nil)

	cmBundle := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: helpers.CaBundleConfigmap},
		Data:       map[string]string{"ca-bundle.crt": string(oldCA.certPEM)},
	}
	harness := newCALifecycleHarness(t, cm,
		cmBundle,
		tlsSecret(namespace, helpers.GRPCServerSecret, grpcLeafCert, grpcLeafKey),
		tlsSecret(namespace, helpers.RegistrationWebhookSecret, webhookLeafCert, webhookLeafKey),
	)
	if err := harness.sync(t); err != nil {
		t.Fatal(err)
	}

	bundle := bundleCerts(t, harness.client, namespace)
	if len(bundle) != 2 {
		t.Fatalf("expected [new-active, old] bundle, got %d certs", len(bundle))
	}
	newActive := bundle[0]
	if err := newActive.CheckSignatureFrom(oldCA.cert); err == nil {
		t.Fatal("expected first bundle cert to be the newly generated active CA")
	}
	if !bytes.Equal(harness.secret(t, helpers.GRPCServerSecret).Data[corev1.TLSCertKey], grpcLeafCert) {
		t.Fatal("expected grpc serving leaf rotation to be deferred during CA propagation grace period")
	}

	rotatedWebhook := parsePEMCertificate(t, harness.secret(t, helpers.RegistrationWebhookSecret).Data[corev1.TLSCertKey])
	if bytes.Equal(rotatedWebhook.Raw, webhookLeaf.Raw) {
		t.Fatal("expected webhook serving leaf to rotate despite grpc deferral")
	}
	if err := rotatedWebhook.CheckSignatureFrom(newActive); err != nil {
		t.Fatalf("expected webhook leaf to be signed by new active CA: %v", err)
	}
}
