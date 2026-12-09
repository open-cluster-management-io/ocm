package certrotation

import (
	"bytes"
	"context"
	"crypto/x509"
	"fmt"

	"open-cluster-management.io/sdk-go/pkg/helpers"

	"github.com/openshift/library-go/pkg/crypto"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/util/cert"
)

// CABundleRotation maintains a CA bundle config map, but adding new CA certs and removing expired old ones.
type CABundleRotation struct {
	Namespace string
	Name      string
	Lister    corev1listers.ConfigMapLister
	Client    corev1client.ConfigMapsGetter
}

// EnsureConfigMapCABundleCerts reconciles all active signing CA certificates into the CA bundle
// ConfigMap in a single write when the bundle changes.
func (c CABundleRotation) EnsureConfigMapCABundleCerts(signingCerts ...*x509.Certificate) ([]*x509.Certificate, error) {
	originalCABundleConfigMap, err := c.Lister.ConfigMaps(c.Namespace).Get(c.Name)
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}
	caBundleConfigMap := originalCABundleConfigMap.DeepCopy()
	if apierrors.IsNotFound(err) {
		caBundleConfigMap = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: c.Namespace, Name: c.Name}}
	}

	if _, err = manageCABundleConfigMapCerts(caBundleConfigMap, signingCerts...); err != nil {
		return nil, err
	}
	if len(caBundleConfigMap.Data["ca-bundle.crt"]) == 0 {
		return nil, fmt.Errorf("configmap/%s -n%s missing ca-bundle.crt",
			caBundleConfigMap.Name, caBundleConfigMap.Namespace)
	}
	if originalCABundleConfigMap == nil ||
		originalCABundleConfigMap.Data == nil ||
		!equality.Semantic.DeepEqual(originalCABundleConfigMap.Data, caBundleConfigMap.Data) {
		actualCABundleConfigMap, _, err := helpers.ApplyConfigMap(context.TODO(), c.Client, caBundleConfigMap)
		if err != nil {
			return nil, err
		}
		caBundleConfigMap = actualCABundleConfigMap
	}

	caBundle := caBundleConfigMap.Data["ca-bundle.crt"]
	if len(caBundle) == 0 {
		return nil, fmt.Errorf("configmap/%s -n%s missing ca-bundle.crt",
			caBundleConfigMap.Name, caBundleConfigMap.Namespace)
	}
	certificates, err := cert.ParseCertsPEM([]byte(caBundle))
	if err != nil {
		return nil, err
	}

	return certificates, nil
}

func (c CABundleRotation) EnsureConfigMapCABundle(signingCertKeyPair *crypto.CA) ([]*x509.Certificate, error) {
	return c.EnsureConfigMapCABundleCerts(signingCertKeyPair.Config.Certs[0])
}

func manageCABundleConfigMapCerts(
	caBundleConfigMap *corev1.ConfigMap,
	signingCerts ...*x509.Certificate,
) ([]*x509.Certificate, error) {
	if caBundleConfigMap.Data == nil {
		caBundleConfigMap.Data = map[string]string{}
	}

	certificates := []*x509.Certificate{}
	caBundle := caBundleConfigMap.Data["ca-bundle.crt"]
	if len(caBundle) > 0 {
		var err error
		certificates, err = cert.ParseCertsPEM([]byte(caBundle))
		if err != nil {
			return nil, err
		}
	}
	providedCertificates := make([]*x509.Certificate, 0, len(signingCerts))
	for _, signingCert := range signingCerts {
		if signingCert != nil {
			providedCertificates = append(providedCertificates, signingCert)
		}
	}
	certificates = append(providedCertificates, certificates...)
	certificates = crypto.FilterExpiredCerts(certificates...)

	finalCertificates := make([]*x509.Certificate, 0, len(certificates))
	// now check for duplicates. n^2, but super simple
	for i := range certificates {
		found := false
		for j := range finalCertificates {
			if bytes.Equal(certificates[i].Raw, finalCertificates[j].Raw) {
				found = true
				break
			}
		}
		if !found {
			finalCertificates = append(finalCertificates, certificates[i])
		}
	}

	caBytes, err := crypto.EncodeCertificates(finalCertificates...)
	if err != nil {
		return nil, err
	}

	caBundleConfigMap.Data["ca-bundle.crt"] = string(caBytes)

	return finalCertificates, nil
}
