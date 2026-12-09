package certrotationcontroller

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"slices"
	"time"

	librarycrypto "github.com/openshift/library-go/pkg/crypto"
	operatorhelpers "github.com/openshift/library-go/pkg/operator/v1helpers"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
	corev1informers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	certutil "k8s.io/client-go/util/cert"
	"k8s.io/klog/v2"

	operatorinformer "open-cluster-management.io/api/client/operator/informers/externalversions/operator/v1"
	operatorlister "open-cluster-management.io/api/client/operator/listers/operator/v1"
	operatorv1 "open-cluster-management.io/api/operator/v1"
	"open-cluster-management.io/sdk-go/pkg/basecontroller/factory"
	"open-cluster-management.io/sdk-go/pkg/certrotation"

	"open-cluster-management.io/ocm/pkg/common/queue"
	"open-cluster-management.io/ocm/pkg/operator/helpers"
)

const (
	signerNamePrefix = "cluster-manager-webhook"
)

// Follow the rules below to set the value of SigningCertValidity/TargetCertValidity/ResyncInterval:
//
// 1) SigningCertValidity * 1/5 * 1/5 > ResyncInterval * 2
// 2) TargetCertValidity * 1/5 > ResyncInterval * 2
var SigningCertValidity = time.Hour * 24 * 365
var TargetCertValidity = time.Hour * 24 * 30
var ResyncInterval = time.Minute * 10

// SigningCertPrePublishDuration stages a newly generated CA in signer-secret[next-tls.crt/key]
// and publishes it to ca-bundle-configmap before promoting it to the active signer.
// Default 30d matches the default 30d gRPC client certificate lifetime (GRPCSigningDuration=720h).
var SigningCertPrePublishDuration = time.Hour * 24 * 30

// GRPCServerCAPropagationGracePeriod defers routine rotation of grpc-server-serving-cert
// shortly after an unscheduled immediate CA activation (e.g. manual deletion of signer-secret).
var GRPCServerCAPropagationGracePeriod = time.Hour * 24 * 3

// effectiveSigningPrePublishDuration clamps the configured pre-publication window so the
// post-promotion overlap remains strictly longer than one target certificate lifetime plus
// two reconciliation intervals. Short test cycles automatically fall back to single-step rotation.
func effectiveSigningPrePublishDuration() time.Duration {
	if SigningCertPrePublishDuration <= 0 {
		return 0
	}
	maxSafe := SigningCertValidity/5 - TargetCertValidity - ResyncInterval*2
	if maxSafe <= 0 {
		return 0
	}
	if SigningCertPrePublishDuration < maxSafe {
		return SigningCertPrePublishDuration
	}
	return maxSafe
}

// signingPrePublishDurationForRotation bounds the pre-publication window for the current
// signing rotation by the active CA's remaining life. A late first staging (for example
// after controller downtime, a restore, or with a non-default lifetime) must not keep a
// staged CA unpublished past the point where the active CA is still safe for target
// certificates. When a staged CA already exists, its NotBefore is fixed, so the computed
// window is stable across reconciles.
func signingPrePublishDurationForRotation(
	signingRotation certrotation.SigningRotation,
	now time.Time,
) time.Duration {
	base := effectiveSigningPrePublishDuration()
	if base <= 0 {
		return base
	}

	activeCert, stagedCert, err := signingCertsForPrePublish(signingRotation, now)
	if err != nil || activeCert == nil {
		return base
	}

	safeMargin := TargetCertValidity + 2*ResyncInterval
	if stagedCert == nil {
		maxSafeNow := activeCert.NotAfter.Sub(now) - safeMargin
		if maxSafeNow <= 0 {
			// The active CA is already too close to expiry to stage safely. Replace it
			// in a single step instead.
			return 0
		}
		if maxSafeNow < base {
			return maxSafeNow
		}
		return base
	}

	maxWindow := activeCert.NotAfter.Sub(stagedCert.NotBefore) - safeMargin
	if maxWindow <= 0 {
		// Promote the already-published staged CA immediately. A tiny positive duration
		// keeps the SDK on the two-phase path instead of taking the zero-duration
		// single-step replacement path.
		return time.Nanosecond
	}
	if maxWindow < base {
		return maxWindow
	}
	return base
}

func signingCertsForPrePublish(
	signingRotation certrotation.SigningRotation,
	now time.Time,
) (*x509.Certificate, *x509.Certificate, error) {
	if signingRotation.Lister == nil {
		return nil, nil, fmt.Errorf("signer secret lister is not configured")
	}
	secret, err := signingRotation.Lister.Secrets(signingRotation.Namespace).Get(signingRotation.Name)
	if err != nil {
		return nil, nil, err
	}

	activeCert, err := parseSigningCertificate(secret.Data[corev1.TLSCertKey])
	if err != nil {
		return nil, nil, err
	}
	stagedCert := validStagedSigningCert(secret, activeCert, now)
	return activeCert, stagedCert, nil
}

func validStagedSigningCert(
	secret *corev1.Secret,
	activeCert *x509.Certificate,
	now time.Time,
) *x509.Certificate {
	stagedCertPEM := secret.Data[certrotation.NextTLSCertKey]
	stagedKeyPEM := secret.Data[certrotation.NextTLSKeyKey]
	if len(stagedCertPEM) == 0 || len(stagedKeyPEM) == 0 {
		return nil
	}
	stagedCA, err := librarycrypto.GetCAFromBytes(stagedCertPEM, stagedKeyPEM)
	if err != nil || len(stagedCA.Config.Certs) == 0 {
		return nil
	}
	stagedCert := stagedCA.Config.Certs[0]
	maxWait := stagedCert.NotAfter.Sub(stagedCert.NotBefore) / 5
	threshold := stagedCert.NotAfter.Add(-maxWait)
	if now.Before(stagedCert.NotBefore) ||
		!now.Before(stagedCert.NotAfter) ||
		!now.Before(threshold) ||
		(activeCert != nil && bytes.Equal(stagedCert.Raw, activeCert.Raw)) {
		return nil
	}
	return stagedCert
}

func parseSigningCertificate(certPEM []byte) (*x509.Certificate, error) {
	if len(certPEM) == 0 {
		return nil, fmt.Errorf("certificate data is empty")
	}
	certs, err := certutil.ParseCertsPEM(certPEM)
	if err != nil {
		return nil, err
	}
	if len(certs) == 0 {
		return nil, fmt.Errorf("certificate data contains no certificates")
	}
	return certs[0], nil
}

// certRotationController does:
//
//  1. continuously create a self-signed signing CA (via SigningRotation).
//     It creates the next one when a given percentage of the validity of the old CA has passed.
//  2. maintain a CA bundle with all not yet expired CA certs.
//  3. continuously create target cert/key pairs signed by the latest signing CA
//     It creates the next one when a given percentage of the validity of the previous cert has
//     passed, or when a new CA has been created.
type certRotationController struct {
	rotationMap          map[string]rotations // key is clusterManager's name, value is a rotations struct
	kubeClient           kubernetes.Interface
	secretInformers      map[string]corev1informers.SecretInformer
	configMapInformer    corev1informers.ConfigMapInformer
	clusterManagerLister operatorlister.ClusterManagerLister
}

type rotations struct {
	signingRotation  certrotation.SigningRotation
	caBundleRotation certrotation.CABundleRotation
	targetRotations  map[string]certrotation.TargetRotation
}

func NewCertRotationController(
	kubeClient kubernetes.Interface,
	secretInformers map[string]corev1informers.SecretInformer,
	configMapInformer corev1informers.ConfigMapInformer,
	clusterManagerInformer operatorinformer.ClusterManagerInformer,
) factory.Controller {
	c := &certRotationController{
		rotationMap:          make(map[string]rotations),
		kubeClient:           kubeClient,
		secretInformers:      secretInformers,
		configMapInformer:    configMapInformer,
		clusterManagerLister: clusterManagerInformer.Lister(),
	}
	return factory.New().
		ResyncEvery(ResyncInterval).
		WithSync(c.sync).
		WithInformersQueueKeysFunc(queue.QueueKeyByMetaName, clusterManagerInformer.Informer()).
		WithInformersQueueKeysFunc(helpers.ClusterManagerQueueKeyFunc(c.clusterManagerLister),
			configMapInformer.Informer(),
			secretInformers[helpers.SignerSecret].Informer(),
			secretInformers[helpers.RegistrationWebhookSecret].Informer(),
			secretInformers[helpers.WorkWebhookSecret].Informer(),
			secretInformers[helpers.AddonWebhookSecret].Informer(),
			secretInformers[helpers.GRPCServerSecret].Informer(),
			secretInformers[helpers.PlacementDebugServingCertSecret].Informer()).
		ToController("CertRotationController")
}

func (c certRotationController) sync(ctx context.Context, syncCtx factory.SyncContext, key string) error {
	logger := klog.FromContext(ctx).WithValues("key", key)
	switch key {
	case "":
		return nil
	case factory.DefaultQueueKey:
		// ensure every clustermanager's certificates
		clustermanagers, err := c.clusterManagerLister.List(labels.Everything())
		if err != nil {
			return err
		}

		// do nothing if there is no cluster manager
		if len(clustermanagers) == 0 {
			logger.V(4).Info("No ClusterManager found")
			return nil
		}

		var errs []error
		for i := range clustermanagers {
			err = c.syncOne(ctx, clustermanagers[i])
			if err != nil {
				errs = append(errs, err)
			}
		}
		return operatorhelpers.NewMultiLineAggregate(errs)
	default:
		clustermanagerName := key
		clustermanager, err := c.clusterManagerLister.Get(clustermanagerName)
		// ClusterManager not found, could have been deleted, do nothing.
		if errors.IsNotFound(err) {
			logger.V(4).Info("ClusterManager not found; it may have been deleted",
				"clustermanager", clustermanagerName)
			return nil
		}
		err = c.syncOne(ctx, clustermanager)
		if err != nil {
			return err
		}
		return nil
	}
}

func (c certRotationController) syncOne(ctx context.Context, clustermanager *operatorv1.ClusterManager) error {
	clustermanagerName := clustermanager.Name
	clustermanagerNamespace := helpers.ClusterManagerNamespace(clustermanager.Name, clustermanager.Spec.DeployOption.Mode)

	logger := klog.FromContext(ctx).WithValues("clustermanager", clustermanagerName)

	var err error

	logger.Info("Reconciling ClusterManager")
	// if the cluster manager is deleting, delete the rotation in map as well.
	if !clustermanager.DeletionTimestamp.IsZero() {
		// clean up all resources related with this clustermanager
		if _, ok := c.rotationMap[clustermanagerName]; ok {
			// delete signerSecret
			err = c.kubeClient.CoreV1().Secrets(clustermanagerNamespace).Delete(ctx, helpers.SignerSecret, metav1.DeleteOptions{})
			if err != nil {
				return fmt.Errorf("clean up deleted cluster-manager, deleting signer secret failed, err:%s", err.Error())
			}

			// delete caBundleConfig
			err = c.kubeClient.CoreV1().ConfigMaps(clustermanagerNamespace).Delete(ctx, helpers.CaBundleConfigmap, metav1.DeleteOptions{})
			if err != nil {
				return fmt.Errorf("clean up deleted cluster-manager, deleting caBundle config failed, err:%s", err.Error())
			}

			// delete registration webhook secret
			err = c.kubeClient.CoreV1().Secrets(clustermanagerNamespace).Delete(ctx, helpers.RegistrationWebhookSecret, metav1.DeleteOptions{})
			if err != nil {
				return fmt.Errorf("clean up deleted cluster-manager, deleting registration webhook secret failed, err:%s", err.Error())
			}

			// delete work webhook secret
			err = c.kubeClient.CoreV1().Secrets(clustermanagerNamespace).Delete(ctx, helpers.WorkWebhookSecret, metav1.DeleteOptions{})
			if err != nil {
				return fmt.Errorf("clean up deleted cluster-manager, deleting work webhook secret failed, err:%s", err.Error())
			}

			// delete addon webhook secret
			err = c.kubeClient.CoreV1().Secrets(clustermanagerNamespace).Delete(ctx, helpers.AddonWebhookSecret, metav1.DeleteOptions{})
			if err != nil && !errors.IsNotFound(err) {
				return fmt.Errorf("clean up deleted cluster-manager, deleting addon webhook secret failed, err:%s", err.Error())
			}

			// delete grpc server secret
			err = c.kubeClient.CoreV1().Secrets(clustermanagerNamespace).Delete(ctx, helpers.GRPCServerSecret, metav1.DeleteOptions{})
			if err != nil && !errors.IsNotFound(err) {
				return fmt.Errorf("clean up deleted cluster-manager, deleting grpc server secret failed, err:%s", err.Error())
			}

			// delete placement debug serving secret
			err = c.kubeClient.CoreV1().Secrets(clustermanagerNamespace).Delete(ctx, helpers.PlacementDebugServingCertSecret, metav1.DeleteOptions{})
			if err != nil && !errors.IsNotFound(err) {
				return fmt.Errorf("clean up deleted cluster-manager, deleting placement debug serving secret failed, err:%s", err.Error())
			}

			delete(c.rotationMap, clustermanagerName)
		}
		return nil
	}

	_, err = c.kubeClient.CoreV1().Namespaces().Get(ctx, clustermanagerNamespace, metav1.GetOptions{})
	if errors.IsNotFound(err) {
		return fmt.Errorf("namespace %q does not exist yet", clustermanagerNamespace)
	}
	if err != nil {
		return err
	}

	// delete the placement debug serving secret if the feature is disabled
	if !helpers.PlacementDebugServerEnabled(clustermanager) {
		if _, ok := c.rotationMap[clustermanager.Name]; ok {
			delete(c.rotationMap[clustermanager.Name].targetRotations, helpers.PlacementDebugServingCertSecret)
		}

		err = c.kubeClient.CoreV1().Secrets(clustermanagerNamespace).Delete(ctx, helpers.PlacementDebugServingCertSecret, metav1.DeleteOptions{})
		if err != nil && !errors.IsNotFound(err) {
			return fmt.Errorf("failed to delete secret %q for cluster-manager %q: PlacementDebugServer feature disabled, err: %v", helpers.PlacementDebugServingCertSecret, clustermanager.Name, err)
		}
	}

	// delete the grpc serving secret if the grpc auth is disabled
	if !helpers.GRPCAuthEnabled(clustermanager) {
		if _, ok := c.rotationMap[clustermanager.Name]; ok {
			delete(c.rotationMap[clustermanager.Name].targetRotations, helpers.GRPCServerSecret)
		}

		err = c.kubeClient.CoreV1().Secrets(clustermanagerNamespace).Delete(ctx, helpers.GRPCServerSecret, metav1.DeleteOptions{})
		if err != nil && !errors.IsNotFound(err) {
			return fmt.Errorf("failed to delete secret %q for cluster-manager %q: GRPCAuth feature disabled, err: %v", helpers.GRPCServerSecret, clustermanager.Name, err)
		}
	}

	// check if rotations exist, if not exist then create one
	if _, ok := c.rotationMap[clustermanager.Name]; !ok {
		signingRotation := certrotation.SigningRotation{
			Namespace:          clustermanagerNamespace,
			Name:               helpers.SignerSecret,
			SignerNamePrefix:   signerNamePrefix,
			Validity:           SigningCertValidity,
			PrePublishDuration: effectiveSigningPrePublishDuration(),
			Lister:             c.secretInformers[helpers.SignerSecret].Lister(),
			Client:             c.kubeClient.CoreV1(),
		}
		caBundleRotation := certrotation.CABundleRotation{
			Namespace: clustermanagerNamespace,
			Name:      helpers.CaBundleConfigmap,
			Lister:    c.configMapInformer.Lister(),
			Client:    c.kubeClient.CoreV1(),
		}
		targetRotations := map[string]certrotation.TargetRotation{
			helpers.RegistrationWebhookSecret: {
				Namespace: clustermanagerNamespace,
				Name:      helpers.RegistrationWebhookSecret,
				Validity:  TargetCertValidity,
				HostNames: []string{fmt.Sprintf("%s.%s.svc", helpers.RegistrationWebhookService, clustermanagerNamespace)},
				Lister:    c.secretInformers[helpers.RegistrationWebhookSecret].Lister(),
				Client:    c.kubeClient.CoreV1(),
			},
			helpers.WorkWebhookSecret: {
				Namespace: clustermanagerNamespace,
				Name:      helpers.WorkWebhookSecret,
				Validity:  TargetCertValidity,
				HostNames: []string{fmt.Sprintf("%s.%s.svc", helpers.WorkWebhookService, clustermanagerNamespace)},
				Lister:    c.secretInformers[helpers.WorkWebhookSecret].Lister(),
				Client:    c.kubeClient.CoreV1(),
			},
			helpers.AddonWebhookSecret: {
				Namespace: clustermanagerNamespace,
				Name:      helpers.AddonWebhookSecret,
				Validity:  TargetCertValidity,
				HostNames: []string{fmt.Sprintf("%s.%s.svc", helpers.AddonWebhookService, clustermanagerNamespace)},
				Lister:    c.secretInformers[helpers.AddonWebhookSecret].Lister(),
				Client:    c.kubeClient.CoreV1(),
			},
		}

		c.rotationMap[clustermanagerName] = rotations{
			signingRotation:  signingRotation,
			caBundleRotation: caBundleRotation,
			targetRotations:  targetRotations,
		}
	}

	var errs []error
	// Ensure certificates are exists
	cmRotations := c.rotationMap[clustermanagerName]

	if helpers.GRPCAuthEnabled(clustermanager) {
		// maintain the grpc serving certs
		// TODO may support user provided certs
		hostNames, grpcErr := helpers.GRPCServerHostNames(c.kubeClient, clustermanagerNamespace, clustermanager)
		if grpcErr != nil {
			errs = append(errs, grpcErr)
		} else if targetRotation, ok := cmRotations.targetRotations[helpers.GRPCServerSecret]; ok {
			if !slices.Equal(targetRotation.HostNames, hostNames) {
				targetRotation.HostNames = hostNames
				cmRotations.targetRotations[helpers.GRPCServerSecret] = targetRotation
				logger.Info("the hosts of grpc server are changed, will update the grpc serving cert")
			}

		} else {
			c.rotationMap[clustermanagerName].targetRotations[helpers.GRPCServerSecret] = certrotation.TargetRotation{
				Namespace: clustermanagerNamespace,
				Name:      helpers.GRPCServerSecret,
				Validity:  TargetCertValidity,
				HostNames: hostNames,
				Lister:    c.secretInformers[helpers.GRPCServerSecret].Lister(),
				Client:    c.kubeClient.CoreV1(),
			}
		}
	}

	if helpers.PlacementDebugServerEnabled(clustermanager) {
		placementServiceName := fmt.Sprintf("%s-placement", clustermanager.Name)
		hostNames := []string{
			fmt.Sprintf("%s.%s.svc", placementServiceName, clustermanagerNamespace),
			// TODO(cluster-domain): cluster.local is the default but can be customized
			// via kubelet --cluster-domain. Consider making this configurable on the
			// ClusterManager CR and updating all service cert SANs to use it.
			fmt.Sprintf("%s.%s.svc.cluster.local", placementServiceName, clustermanagerNamespace),
		}

		if _, ok := cmRotations.targetRotations[helpers.PlacementDebugServingCertSecret]; !ok {
			c.rotationMap[clustermanagerName].targetRotations[helpers.PlacementDebugServingCertSecret] = certrotation.TargetRotation{
				Namespace: clustermanagerNamespace,
				Name:      helpers.PlacementDebugServingCertSecret,
				Validity:  TargetCertValidity,
				HostNames: hostNames,
				Lister:    c.secretInformers[helpers.PlacementDebugServingCertSecret].Lister(),
				Client:    c.kubeClient.CoreV1(),
			}
		}
	}

	// Bound the pre-publication window by the active CA's remaining life immediately
	// before the SDK decides whether to stage, keep staging, or promote.
	cmRotations.signingRotation.PrePublishDuration =
		signingPrePublishDurationForRotation(cmRotations.signingRotation, time.Now())

	// reconcile cert/key pair for signer (two-phase pre-publication when enabled)
	activeCA, stagedCA, err := cmRotations.signingRotation.EnsureSigningCertKeyPairWithPrePublish()
	if err != nil {
		return err
	}

	// reconcile ca bundle in a single atomic ConfigMap write
	bundleCerts := []*x509.Certificate{activeCA.Config.Certs[0]}
	if stagedCA != nil {
		// Place staged CA first so [CA_new, CA_old] ordering stays identical before and after promotion.
		bundleCerts = []*x509.Certificate{stagedCA.Config.Certs[0], activeCA.Config.Certs[0]}
	}
	cabundleCerts, err := cmRotations.caBundleRotation.EnsureConfigMapCABundleCerts(bundleCerts...)
	if err != nil {
		return err
	}

	// reconcile target cert/key pairs
	for name, targetRotation := range cmRotations.targetRotations {
		if name == helpers.GRPCServerSecret && shouldDeferGRPCServerTargetRotation(targetRotation, activeCA, cabundleCerts) {
			logger.Info("Deferring gRPC server serving cert rotation to allow CA bundle propagation",
				"namespace", targetRotation.Namespace, "secret", targetRotation.Name)
			continue
		}
		if err := targetRotation.EnsureTargetCertKeyPair(activeCA, cabundleCerts); err != nil {
			errs = append(errs, err)
		}
	}

	return operatorhelpers.NewMultiLineAggregate(errs)
}

// shouldDeferGRPCServerTargetRotation returns true only while a freshly activated CA is
// propagating and the existing gRPC serving leaf can safely continue to be used. Any
// condition that could impair recovery or availability bypasses deferral immediately.
func shouldDeferGRPCServerTargetRotation(
	targetRotation certrotation.TargetRotation,
	activeCA *librarycrypto.CA,
	cabundleCerts []*x509.Certificate,
) bool {
	if GRPCServerCAPropagationGracePeriod <= 0 {
		return false
	}
	if activeCA == nil || len(activeCA.Config.Certs) == 0 {
		return false
	}

	secret, err := targetRotation.Lister.Secrets(targetRotation.Namespace).Get(targetRotation.Name)
	if err != nil {
		return false
	}
	certPEM := secret.Data[corev1.TLSCertKey]
	keyPEM := secret.Data[corev1.TLSPrivateKeyKey]
	if len(certPEM) == 0 || len(keyPEM) == 0 {
		return false
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil || len(pair.Certificate) == 0 {
		return false
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return false
	}

	now := time.Now()
	minSafeRemaining := TargetCertValidity / 10
	if !now.Before(leaf.NotAfter) || leaf.NotAfter.Sub(now) <= minSafeRemaining {
		return false
	}

	activeCert := activeCA.Config.Certs[0]
	if err := leaf.CheckSignatureFrom(activeCert); err == nil {
		return false
	}

	issuerFound := false
	for _, caCert := range cabundleCerts {
		if caCert == nil || !now.Before(caCert.NotAfter) {
			continue
		}
		if err := leaf.CheckSignatureFrom(caCert); err == nil {
			issuerFound = true
			break
		}
	}
	if !issuerFound {
		return false
	}

	expectedIPs, expectedHosts := librarycrypto.IPAddressesDNSNames(targetRotation.HostNames)
	if !sets.New(expectedHosts...).Equal(sets.New(leaf.DNSNames...)) {
		return false
	}
	currentIPs := sets.New[string]()
	for _, ip := range leaf.IPAddresses {
		currentIPs.Insert(ip.String())
	}
	expectedStrIPs := sets.New[string]()
	for _, ip := range expectedIPs {
		expectedStrIPs.Insert(ip.String())
	}
	if !currentIPs.Equal(expectedStrIPs) {
		return false
	}

	effectiveGrace := GRPCServerCAPropagationGracePeriod
	if minSafeRemaining < effectiveGrace {
		effectiveGrace = minSafeRemaining
	}
	if time.Since(activeCert.NotBefore) >= effectiveGrace {
		return false
	}
	return true
}
