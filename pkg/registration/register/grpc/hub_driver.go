package grpc

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	certificatesv1 "k8s.io/api/certificates/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	certificatesv1informers "k8s.io/client-go/informers/certificates/v1"
	"k8s.io/client-go/kubernetes"
	certificatesv1listers "k8s.io/client-go/listers/certificates/v1"

	clusterv1 "open-cluster-management.io/api/cluster/v1"
	ocmfeature "open-cluster-management.io/api/feature"
	operatorv1 "open-cluster-management.io/api/operator/v1"
	"open-cluster-management.io/sdk-go/pkg/basecontroller/factory"
	sdkhelpers "open-cluster-management.io/sdk-go/pkg/helpers"

	"open-cluster-management.io/ocm/pkg/features"
	"open-cluster-management.io/ocm/pkg/registration/register"
	"open-cluster-management.io/ocm/pkg/registration/register/csr"
)

type GRPCHubDriver struct {
	csrApprovingController factory.Controller
	csrSignController      factory.Controller
}

func (c *GRPCHubDriver) Run(ctx context.Context, workers int) {
	go c.csrApprovingController.Run(ctx, workers)
	c.csrSignController.Run(ctx, workers)
}

func (c *GRPCHubDriver) Cleanup(_ context.Context, _ *clusterv1.ManagedCluster) error {
	// noop
	return nil
}

func NewGRPCHubDriver(
	kubeClient kubernetes.Interface,
	kubeInformers informers.SharedInformerFactory,
	caKeyFile, caFile string,
	duration time.Duration,
	autoApprovedCSRUsers []string) (register.HubDriver, error) {
	csrReconciles := []csr.Reconciler{csr.NewCSRRenewalReconciler(kubeClient, operatorv1.GRPCAuthSigner)}
	if features.HubMutableFeatureGate.Enabled(ocmfeature.ManagedClusterAutoApproval) {
		csrReconciles = append(csrReconciles, csr.NewCSRBootstrapReconciler(
			kubeClient,
			operatorv1.GRPCAuthSigner,
			autoApprovedCSRUsers,
		))
	}

	// Fail fast when the signer secret is not readable or its cert/key do not match.
	// The controller reloads these files on every signing attempt so that a rotated
	// projected secret is picked up without restarting the registration-controller.
	if _, _, err := loadSignerPEM(caFile, caKeyFile); err != nil {
		return nil, err
	}
	return &GRPCHubDriver{
		csrApprovingController: csr.NewCSRApprovingController(
			kubeInformers.Certificates().V1().CertificateSigningRequests().Informer(),
			kubeInformers.Certificates().V1().CertificateSigningRequests().Lister(),
			eventFilter,
			csr.NewCSRV1Approver(kubeClient),
			getCSRInfo,
			csrReconciles,
		),
		csrSignController: newCSRSignController(
			kubeClient,
			kubeInformers.Certificates().V1().CertificateSigningRequests(),
			caKeyFile, caFile, duration,
		),
	}, nil
}

func (a *GRPCHubDriver) CreatePermissions(_ context.Context, _ *clusterv1.ManagedCluster) error {
	// noop
	return nil
}

func (c *GRPCHubDriver) Accept(_ *clusterv1.ManagedCluster) bool {
	return true
}

type csrSignController struct {
	kubeClient kubernetes.Interface
	csrLister  certificatesv1listers.CertificateSigningRequestLister
	caFile     string
	caKeyFile  string
	duration   time.Duration
}

// newCSRSignController creates a new csr signing controller
func newCSRSignController(
	kubeClient kubernetes.Interface,
	csrInformer certificatesv1informers.CertificateSigningRequestInformer,
	caKeyFile, caFile string,
	duration time.Duration,
) factory.Controller {
	c := &csrSignController{
		kubeClient: kubeClient,
		csrLister:  csrInformer.Lister(),
		caFile:     caFile,
		caKeyFile:  caKeyFile,
		duration:   duration,
	}
	return factory.New().
		WithFilteredEventsInformersQueueKeysFunc(
			func(obj runtime.Object) []string {
				accessor, _ := meta.Accessor(obj)
				return []string{accessor.GetName()}
			},
			func(obj interface{}) bool {
				accessor, _ := meta.Accessor(obj)
				if len(accessor.GetLabels()) == 0 {
					return false
				}
				labels := accessor.GetLabels()
				if _, ok := labels[clusterv1.ClusterNameLabelKey]; !ok {
					return false
				}
				return true
			},
			csrInformer.Informer()).
		WithSync(c.sync).
		ToController("CSRSignController")
}

func (c *csrSignController) sync(ctx context.Context, syncCtx factory.SyncContext, csrName string) error {
	csr, err := c.csrLister.Get(csrName)
	if errors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}

	csr = csr.DeepCopy()

	approved := false
	for _, condition := range csr.Status.Conditions {
		if condition.Type == certificatesv1.CertificateApproved {
			approved = true
			break
		}
	}

	if !approved {
		return nil
	}

	if len(csr.Status.Certificate) > 0 {
		return nil
	}

	// Do not sign apiserver cert
	if csr.Spec.SignerName != operatorv1.GRPCAuthSigner {
		return nil
	}

	// Load the signer only after every precondition passed. A projected secret can
	// be atomically swapped between reading the cert and the key, so retry a few
	// times to avoid signing with a torn cert/key pair.
	caData, caKey, err := loadSignerPEMWithRetry(ctx, c.caFile, c.caKeyFile)
	if err != nil {
		return err
	}

	signerFunc := sdkhelpers.CSRSignerWithExpiry(caKey, caData, c.duration)
	csr.Status.Certificate = signerFunc(csr)
	if len(csr.Status.Certificate) == 0 {
		return fmt.Errorf("invalid client certificate generated for csr %q", csr.Name)
	}
	_, err = c.kubeClient.CertificatesV1().CertificateSigningRequests().UpdateStatus(ctx, csr, metav1.UpdateOptions{})
	return err
}

// getCSRInfo extracts the spoke agent's identity from a CSR created in gRPC mode.
// In gRPC mode the spoke agent sends its CSR to the gRPC server, which then creates
// the Kubernetes CSR object using its own ServiceAccount. As a result, c.Spec.Username,
// c.Spec.UID, and c.Spec.Groups all reflect the gRPC server's ServiceAccount, not the
// spoke agent. The correct agent identity is recovered as follows:
//   - Username: from the annotation set by the gRPC server when it created the CSR.
//   - UID: set to empty, because c.Spec.UID belongs to the gRPC server's ServiceAccount
//     and would authorize the wrong principal in a SubjectAccessReview.
//   - Groups: extracted from the CSR's Subject.Organization, which the agent embedded
//     in the x509 certificate request itself.
//   - Extra: set to empty, because c.Spec.Extra belongs to the gRPC server's ServiceAccount.
//     Avoid forwarding it when authorizing spoke-agent renewal.
func getCSRInfo(c *certificatesv1.CertificateSigningRequest) csr.CSRInfo {
	return csr.CSRInfo{
		Name:       c.Name,
		Labels:     c.Labels,
		SignerName: c.Spec.SignerName,
		Username:   c.Annotations[operatorv1.CSRUsernameAnnotation],
		UID:        "",
		Groups:     extractOrganizationsFromCSR(c.Spec.Request),
		Extra:      make(map[string]authorizationv1.ExtraValue),
		Request:    c.Spec.Request,
	}
}

// extractOrganizationsFromCSR extracts the Organization field from the CSR request,
// which represents the groups that will be in the certificate.
func extractOrganizationsFromCSR(csrRequest []byte) []string {
	if len(csrRequest) == 0 {
		return nil
	}

	block, _ := pem.Decode(csrRequest)
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		return nil
	}

	x509cr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil
	}

	return x509cr.Subject.Organization
}

const (
	signerLoadMaxRetries = 3
	signerLoadRetryDelay = 100 * time.Millisecond
)

func loadSignerPEMWithRetry(ctx context.Context, caFile, caKeyFile string) ([]byte, []byte, error) {
	return loadSignerPEMWithRetryDelay(ctx, caFile, caKeyFile, signerLoadRetryDelay)
}

func loadSignerPEMWithRetryDelay(ctx context.Context, caFile, caKeyFile string, retryDelay time.Duration) ([]byte, []byte, error) {
	var lastErr error
	for i := 0; i < signerLoadMaxRetries; i++ {
		caData, caKey, err := loadSignerPEM(caFile, caKeyFile)
		if err == nil {
			return caData, caKey, nil
		}
		lastErr = err
		if i == signerLoadMaxRetries-1 {
			break
		}
		timer := time.NewTimer(retryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, nil, ctx.Err()
		case <-timer.C:
		}
	}
	return nil, nil, fmt.Errorf("failed to load matching signer cert/key from %q and %q: %w", caFile, caKeyFile, lastErr)
}

func loadSignerPEM(caFile, caKeyFile string) ([]byte, []byte, error) {
	caData, err := os.ReadFile(caFile)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read CA cert file %q: %w", caFile, err)
	}
	caKey, err := os.ReadFile(caKeyFile)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read CA key file %q: %w", caKeyFile, err)
	}
	if _, err := tls.X509KeyPair(caData, caKey); err != nil {
		return nil, nil, fmt.Errorf("signer cert/key pair mismatch or invalid: %w", err)
	}
	return caData, caKey, nil
}

func eventFilter(csr any) bool {
	switch v := csr.(type) {
	case *certificatesv1.CertificateSigningRequest:
		return v.Spec.SignerName == operatorv1.GRPCAuthSigner
	default:
		return false
	}
}
