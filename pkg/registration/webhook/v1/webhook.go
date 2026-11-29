package v1

import (
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"

	v1 "open-cluster-management.io/api/cluster/v1"

	"open-cluster-management.io/ocm/pkg/registration/hub/spiffe"
)

type ManagedClusterWebhook struct {
	kubeClient kubernetes.Interface
	// grpcServerUser is the hub gRPC server's ServiceAccount user. The server writes the SPIFFE
	// pin of the clusters its agents create; it decides that itself, so the webhook lets it set
	// the pin.
	grpcServerUser string
}

// GRPCServerServiceAccount is the hub gRPC server's ServiceAccount, in the webhook's namespace.
const GRPCServerServiceAccount = "grpc-server-sa"

func (r *ManagedClusterWebhook) Init(mgr ctrl.Manager) error {
	err := r.SetupWebhookWithManager(mgr)
	if err != nil {
		return err
	}
	r.grpcServerUser = "system:serviceaccount:" + spiffe.RecordNamespace() + ":" + GRPCServerServiceAccount
	r.kubeClient, err = kubernetes.NewForConfig(mgr.GetConfig())
	return err
}

// SetExternalKubeClientSet is function to enable the webhook injecting to kube admssion
func (r *ManagedClusterWebhook) SetExternalKubeClientSet(client kubernetes.Interface) {
	r.kubeClient = client
}

func (r *ManagedClusterWebhook) SetupWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &v1.ManagedCluster{}).
		WithValidator(r).
		WithDefaulter(r).
		Complete()
}
