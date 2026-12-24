package certrotation

import (
	"bytes"
	"context"
	"crypto/x509"
	"fmt"
	"time"

	"open-cluster-management.io/sdk-go/pkg/helpers"

	"github.com/openshift/library-go/pkg/crypto"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/util/cert"
)

const (
	// NextTLSCertKey is the secret data key for the staged next signing certificate.
	NextTLSCertKey = "next-tls.crt"
	// NextTLSKeyKey is the secret data key for the staged next signing private key.
	NextTLSKeyKey = "next-tls.key"
)

// SigningRotation rotates a self-signed signing CA stored in a secret. It creates a new one when 80%
// of the lifetime of the old CA has passed.
type SigningRotation struct {
	Namespace        string
	Name             string
	SignerNamePrefix string
	Validity         time.Duration
	// PrePublishDuration controls how long a next signing CA is published before it is promoted.
	// A non-positive value preserves single-step rotation.
	PrePublishDuration time.Duration
	Lister             corev1listers.SecretLister
	Client             corev1client.SecretsGetter
	// OwnerReference is an optional owner reference to set on the secret for garbage collection.
	// When set, the secret will be automatically deleted when the owner resource is deleted.
	OwnerReference *metav1.OwnerReference
}

func (c SigningRotation) EnsureSigningCertKeyPair() (*crypto.CA, error) {
	signingCertKeyPairSecret, err := c.getSigningCertKeyPairSecret()
	if err != nil {
		return nil, err
	}

	if reason := needNewSigningCertKeyPair(signingCertKeyPairSecret); len(reason) > 0 {
		if err := setSigningCertKeyPairSecret(signingCertKeyPairSecret, c.SignerNamePrefix, c.Validity); err != nil {
			return nil, err
		}

		signingCertKeyPairSecret, err = c.applySigningCertKeyPairSecret(signingCertKeyPairSecret)
		if err != nil {
			return nil, err
		}
	}
	return signingCAFromSecret(signingCertKeyPairSecret)
}

// EnsureSigningCertKeyPairWithPrePublish ensures the signing CA and returns the active CA and,
// during the pre-publication window, the staged next CA.
func (c SigningRotation) EnsureSigningCertKeyPairWithPrePublish() (*crypto.CA, *crypto.CA, error) {
	signingCertKeyPairSecret, err := c.getSigningCertKeyPairSecret()
	if err != nil {
		return nil, nil, err
	}

	activeCA, err := crypto.GetCAFromBytes(
		signingCertKeyPairSecret.Data["tls.crt"],
		signingCertKeyPairSecret.Data["tls.key"],
	)
	if err == nil {
		activeCert := activeCA.Config.Certs[0]
		now := time.Now()
		if !now.Before(activeCert.NotBefore) && now.Before(signingCAThreshold(activeCert)) {
			return activeCA, nil, nil
		}

		if c.PrePublishDuration > 0 {
			activeUnusable := now.Before(activeCert.NotBefore) || !now.Before(activeCert.NotAfter)
			if stagedCA, ok := validStagedSigningCA(signingCertKeyPairSecret, activeCert, now); ok {
				if !activeUnusable &&
					now.Sub(stagedCA.Config.Certs[0].NotBefore) < c.PrePublishDuration {
					return activeCA, stagedCA, nil
				}

				promoteStagedSigningCA(signingCertKeyPairSecret)
				if _, _, err := helpers.ApplySecret(context.TODO(), c.Client, signingCertKeyPairSecret); err != nil {
					return nil, nil, err
				}
				return stagedCA, nil, nil
			}

			if activeUnusable {
				return c.replaceSigningCA(signingCertKeyPairSecret)
			}

			stagedCA, err := setNextSigningCertKeyPairSecret(
				signingCertKeyPairSecret,
				c.SignerNamePrefix,
				c.Validity,
				activeCert.Subject.CommonName,
			)
			if err != nil {
				return nil, nil, err
			}

			if _, _, err := helpers.ApplySecret(context.TODO(), c.Client, signingCertKeyPairSecret); err != nil {
				return nil, nil, err
			}
			return activeCA, stagedCA, nil
		}
	}

	if c.PrePublishDuration > 0 {
		now := time.Now()
		if stagedCA, ok := validStagedSigningCA(signingCertKeyPairSecret, nil, now); ok {
			promoteStagedSigningCA(signingCertKeyPairSecret)
			if _, _, err := helpers.ApplySecret(context.TODO(), c.Client, signingCertKeyPairSecret); err != nil {
				return nil, nil, err
			}
			return stagedCA, nil, nil
		}

		return c.replaceSigningCA(signingCertKeyPairSecret)
	}

	activeCA, err = c.EnsureSigningCertKeyPair()
	if err != nil {
		return nil, nil, err
	}
	return activeCA, nil, nil
}

func (c SigningRotation) getSigningCertKeyPairSecret() (*corev1.Secret, error) {
	originalSigningCertKeyPairSecret, err := c.Lister.Secrets(c.Namespace).Get(c.Name)
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}
	signingCertKeyPairSecret := originalSigningCertKeyPairSecret.DeepCopy()
	if apierrors.IsNotFound(err) {
		signingCertKeyPairSecret = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: c.Namespace, Name: c.Name}}
	}
	signingCertKeyPairSecret.Type = corev1.SecretTypeTLS
	if c.OwnerReference != nil {
		signingCertKeyPairSecret.OwnerReferences = []metav1.OwnerReference{*c.OwnerReference}
	}
	return signingCertKeyPairSecret, nil
}

func (c SigningRotation) replaceSigningCA(signingCertKeyPairSecret *corev1.Secret) (*crypto.CA, *crypto.CA, error) {
	if err := setSigningCertKeyPairSecret(signingCertKeyPairSecret, c.SignerNamePrefix, c.Validity); err != nil {
		return nil, nil, err
	}
	actualSecret, err := c.applySigningCertKeyPairSecret(signingCertKeyPairSecret)
	if err != nil {
		return nil, nil, err
	}
	activeCA, err := signingCAFromSecret(actualSecret)
	if err != nil {
		return nil, nil, err
	}
	return activeCA, nil, nil
}

func (c SigningRotation) applySigningCertKeyPairSecret(signingCertKeyPairSecret *corev1.Secret) (*corev1.Secret, error) {
	actualSigningCertKeyPairSecret, _, err := helpers.ApplySecret(
		context.TODO(),
		c.Client,
		signingCertKeyPairSecret,
	)
	return actualSigningCertKeyPairSecret, err
}

func signingCAFromSecret(signingCertKeyPairSecret *corev1.Secret) (*crypto.CA, error) {
	return crypto.GetCAFromBytes(signingCertKeyPairSecret.Data["tls.crt"], signingCertKeyPairSecret.Data["tls.key"])
}

func signingCAThreshold(certificate *x509.Certificate) time.Time {
	maxWait := certificate.NotAfter.Sub(certificate.NotBefore) / 5
	return certificate.NotAfter.Add(-maxWait)
}

func setNextSigningCertKeyPairSecret(
	signingCertKeyPairSecret *corev1.Secret,
	signerNamePrefix string,
	validity time.Duration,
	activeCommonName string,
) (*crypto.CA, error) {
	if signingCertKeyPairSecret.Data == nil {
		signingCertKeyPairSecret.Data = map[string][]byte{}
	}

	signerUnix := time.Now().Unix()
	signerName := fmt.Sprintf("%s@%d", signerNamePrefix, signerUnix)
	if signerName == activeCommonName {
		signerUnix++
		signerName = fmt.Sprintf("%s@%d", signerNamePrefix, signerUnix)
	}
	caConfig, err := crypto.MakeSelfSignedCAConfigForDuration(signerName, validity)
	if err != nil {
		return nil, err
	}

	certBytes := &bytes.Buffer{}
	keyBytes := &bytes.Buffer{}
	if err := caConfig.WriteCertConfig(certBytes, keyBytes); err != nil {
		return nil, err
	}
	signingCertKeyPairSecret.Data[NextTLSCertKey] = certBytes.Bytes()
	signingCertKeyPairSecret.Data[NextTLSKeyKey] = keyBytes.Bytes()

	return crypto.GetCAFromBytes(certBytes.Bytes(), keyBytes.Bytes())
}

func validStagedSigningCA(
	signingCertKeyPairSecret *corev1.Secret,
	activeCert *x509.Certificate,
	now time.Time,
) (*crypto.CA, bool) {
	stagedCA, err := crypto.GetCAFromBytes(
		signingCertKeyPairSecret.Data[NextTLSCertKey],
		signingCertKeyPairSecret.Data[NextTLSKeyKey],
	)
	if err != nil {
		return nil, false
	}

	stagedCert := stagedCA.Config.Certs[0]
	if now.Before(stagedCert.NotBefore) ||
		!now.Before(stagedCert.NotAfter) ||
		!now.Before(signingCAThreshold(stagedCert)) ||
		(activeCert != nil && bytes.Equal(stagedCert.Raw, activeCert.Raw)) {
		return nil, false
	}
	return stagedCA, true
}

func promoteStagedSigningCA(signingCertKeyPairSecret *corev1.Secret) {
	signingCertKeyPairSecret.Data["tls.crt"] = signingCertKeyPairSecret.Data[NextTLSCertKey]
	signingCertKeyPairSecret.Data["tls.key"] = signingCertKeyPairSecret.Data[NextTLSKeyKey]
	delete(signingCertKeyPairSecret.Data, NextTLSCertKey)
	delete(signingCertKeyPairSecret.Data, NextTLSKeyKey)
}

func needNewSigningCertKeyPair(secret *corev1.Secret) string {
	certData := secret.Data["tls.crt"]
	if len(certData) == 0 {
		return "missing tls.crt"
	}

	certificates, err := cert.ParseCertsPEM(certData)
	if err != nil {
		return "bad certificate"
	}
	if len(certificates) == 0 {
		return "missing certificate"
	}

	cert := certificates[0]
	if time.Now().After(cert.NotAfter) {
		return "already expired"
	}

	maxWait := cert.NotAfter.Sub(cert.NotBefore) / 5
	latestTime := cert.NotAfter.Add(-maxWait)
	now := time.Now()
	if now.After(latestTime) {
		return fmt.Sprintf("expired in %6.3f seconds", cert.NotAfter.Sub(now).Seconds())
	}

	return ""
}

// setSigningCertKeyPairSecret creates a new signing cert/key pair and sets them in the secret
func setSigningCertKeyPairSecret(signingCertKeyPairSecret *corev1.Secret, signerNamePrefix string, validity time.Duration) error {
	signerName := fmt.Sprintf("%s@%d", signerNamePrefix, time.Now().Unix())
	ca, err := crypto.MakeSelfSignedCAConfigForDuration(signerName, validity)
	if err != nil {
		return err
	}

	certBytes := &bytes.Buffer{}
	keyBytes := &bytes.Buffer{}
	if err := ca.WriteCertConfig(certBytes, keyBytes); err != nil {
		return err
	}

	if signingCertKeyPairSecret.Data == nil {
		signingCertKeyPairSecret.Data = map[string][]byte{}
	}
	signingCertKeyPairSecret.Data["tls.crt"] = certBytes.Bytes()
	signingCertKeyPairSecret.Data["tls.key"] = keyBytes.Bytes()
	delete(signingCertKeyPairSecret.Data, NextTLSCertKey)
	delete(signingCertKeyPairSecret.Data, NextTLSKeyKey)

	return nil
}
