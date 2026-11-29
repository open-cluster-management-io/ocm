package v1

import (
	"context"
	"fmt"
	"slices"
	"strings"

	operatorhelpers "github.com/openshift/library-go/pkg/operator/v1helpers"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimachineryvalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "open-cluster-management.io/api/cluster/v1"
	clusterv1beta2 "open-cluster-management.io/api/cluster/v1beta2"

	"open-cluster-management.io/ocm/pkg/registration/helpers"
	"open-cluster-management.io/ocm/pkg/registration/hub/spiffe"
)

var _ admission.Validator[*v1.ManagedCluster] = &ManagedClusterWebhook{}

// ValidateCreate implements webhook.Validator so a webhook will be registered for the type
func (r *ManagedClusterWebhook) ValidateCreate(ctx context.Context, managedCluster *v1.ManagedCluster) (admission.Warnings, error) {
	req, err := admission.RequestFromContext(ctx)
	if err != nil {
		return nil, apierrors.NewBadRequest(err.Error())
	}

	// Validate if Spec.ManagedClusterClientConfigs is Valid HTTPS URL
	err = r.validateManagedClusterObj(*managedCluster)
	if err != nil {
		return nil, err
	}

	// the HubAcceptsClient field is changed, we need to:
	// 1. check whether cluster namespace is terminating.
	// 2. check the request user whether has been allowed to change the HubAcceptsClient field with
	// SubjectAccessReview api.
	if managedCluster.Spec.HubAcceptsClient {
		if err := r.validateAcceptByClusterNamespace(managedCluster.Name); err != nil {
			return nil, err
		}
		if err := r.allowUpdateAcceptField(managedCluster.Name, req.UserInfo); err != nil {
			return nil, err
		}
	}

	if err := r.allowSPIFFEPin(nil, managedCluster, req.UserInfo); err != nil {
		return nil, err
	}

	// check whether the request user has been allowed to set clusterset label
	var clusterSetName string
	if len(managedCluster.Labels) > 0 {
		clusterSetName = managedCluster.Labels[clusterv1beta2.ClusterSetLabel]
	}

	return nil, r.allowSetClusterSetLabel(ctx, req.UserInfo, "", clusterSetName)
}

// ValidateUpdate implements webhook.Validator so a webhook will be registered for the type
func (r *ManagedClusterWebhook) ValidateUpdate(
	ctx context.Context, oldManagedCluster, newManagedCluster *v1.ManagedCluster) (admission.Warnings, error) {
	req, err := admission.RequestFromContext(ctx)
	if err != nil {
		return nil, apierrors.NewBadRequest(err.Error())
	}

	// Validate if Spec.ManagedClusterClientConfigs is Valid HTTPS URL
	err = r.validateManagedClusterObj(*newManagedCluster)
	if err != nil {
		return nil, err
	}

	// the HubAcceptsClient field is changed, we need to:
	// 1. check whether cluster namespace is terminating.
	// 2. check the request user whether has been allowed to change the HubAcceptsClient field with
	// SubjectAccessReview api.
	if newManagedCluster.Spec.HubAcceptsClient != oldManagedCluster.Spec.HubAcceptsClient {
		if newManagedCluster.Spec.HubAcceptsClient {
			if err := r.validateAcceptByClusterNamespace(newManagedCluster.Name); err != nil {
				return nil, err
			}
			if err := r.allowUpdateAcceptField(newManagedCluster.Name, req.UserInfo); err != nil {
				return nil, err
			}
		}
	}

	if err := r.allowSPIFFEPin(oldManagedCluster, newManagedCluster, req.UserInfo); err != nil {
		return nil, err
	}
	if err := r.allowRevocationFinalizerRemoval(oldManagedCluster, newManagedCluster, req.UserInfo); err != nil {
		return nil, err
	}

	// check whether the request user has been allowed to set clusterset label
	var originalClusterSetName, currentClusterSetName string
	if len(oldManagedCluster.Labels) > 0 {
		originalClusterSetName = oldManagedCluster.Labels[clusterv1beta2.ClusterSetLabel]
	}
	if len(newManagedCluster.Labels) > 0 {
		currentClusterSetName = newManagedCluster.Labels[clusterv1beta2.ClusterSetLabel]
	}

	return nil, r.allowSetClusterSetLabel(ctx, req.UserInfo, originalClusterSetName, currentClusterSetName)
}

// ValidateDelete implements webhook.Validator so a webhook will be registered for the type
func (r *ManagedClusterWebhook) ValidateDelete(_ context.Context, _ *v1.ManagedCluster) (admission.Warnings, error) {
	return nil, nil
}

// validateManagedClusterObj validates the fileds of ManagedCluster object
func (r *ManagedClusterWebhook) validateManagedClusterObj(cluster v1.ManagedCluster) error {
	errs := []error{}
	// The cluster name must be the same format of namespace name.
	if errMsgs := apimachineryvalidation.ValidateNamespaceName(cluster.Name, false); len(errMsgs) > 0 {
		errs = append(errs, fmt.Errorf("metadata.name format is not correct: %s", strings.Join(errMsgs, ",")))
	}
	// there are no spoke client configs, finish the validation process
	if len(cluster.Spec.ManagedClusterClientConfigs) == 0 {
		return nil
	}

	// validate the url in spoke client configs
	for _, clientConfig := range cluster.Spec.ManagedClusterClientConfigs {
		if !helpers.IsValidHTTPSURL(clientConfig.URL) {
			errs = append(errs, fmt.Errorf("url %q is invalid in client configs", clientConfig.URL))
		}
	}
	if len(errs) != 0 {
		return apierrors.NewBadRequest(operatorhelpers.NewMultiLineAggregate(errs).Error())
	}
	return nil
}

// spiffePinAnnotations say which trust domain a cluster's SPIFFE agents must be in and which
// SPIFFE ID registered it. Only the hub gRPC server, which sets them from an agent's SVID, and
// users who may accept the cluster can set or change them: an agent of another driver, which
// updates its ManagedCluster on the kube-apiserver directly, can neither pin its cluster nor
// move it.
var spiffePinAnnotations = []string{v1.SPIFFETrustDomainAnnotationKey, v1.SPIFFERegisteredByAnnotationKey}

// allowSPIFFEPin refuses a change of the SPIFFE pin annotations by anyone but the gRPC server and
// users with managedclusters/accept. old is nil on create.
func (r *ManagedClusterWebhook) allowSPIFFEPin(old, cluster *v1.ManagedCluster, userInfo authenticationv1.UserInfo) error {
	changed := false
	for _, key := range spiffePinAnnotations {
		value, has := cluster.Annotations[key]
		var oldValue string
		oldHas := false
		if old != nil {
			oldValue, oldHas = old.Annotations[key]
		}
		if has != oldHas || value != oldValue {
			changed = true
		}
	}
	if !changed || (r.grpcServerUser != "" && userInfo.Username == r.grpcServerUser) {
		return nil
	}
	if err := r.allowUpdateAcceptField(cluster.Name, userInfo); err != nil {
		return apierrors.NewForbidden(v1.Resource("managedclusters/accept"), cluster.Name,
			fmt.Errorf("only users who may accept cluster %q can set or change its %s and %s annotations",
				cluster.Name, v1.SPIFFETrustDomainAnnotationKey, v1.SPIFFERegisteredByAnnotationKey))
	}
	return nil
}

// allowRevocationFinalizerRemoval refuses the removal of the spiffe-revocation finalizer by anyone
// but the registration controller, which removes it once the deleted cluster's record is written
// or when the feature gate is turned off, and users with managedclusters/accept, who may clear a
// stuck deletion by hand. A cluster agent of another driver, which may update its own
// ManagedCluster, can't remove it to delete its cluster without leaving a record.
func (r *ManagedClusterWebhook) allowRevocationFinalizerRemoval(old, cluster *v1.ManagedCluster,
	userInfo authenticationv1.UserInfo) error {
	if !slices.Contains(old.Finalizers, spiffe.RevocationFinalizer) ||
		slices.Contains(cluster.Finalizers, spiffe.RevocationFinalizer) {
		return nil
	}
	if r.registrationControllerUser != "" && userInfo.Username == r.registrationControllerUser {
		return nil
	}
	if err := r.allowUpdateAcceptField(cluster.Name, userInfo); err != nil {
		return apierrors.NewForbidden(v1.Resource("managedclusters/accept"), cluster.Name,
			fmt.Errorf("only the registration controller and users who may accept cluster %q can remove its %s finalizer",
				cluster.Name, spiffe.RevocationFinalizer))
	}
	return nil
}

// allowUpdateHubAcceptsClientField using SubjectAccessReview API to check whether a request user has been authorized to update
// HubAcceptsClient field
func (r *ManagedClusterWebhook) allowUpdateAcceptField(clusterName string, userInfo authenticationv1.UserInfo) error {
	extra := make(map[string]authorizationv1.ExtraValue)
	for k, v := range userInfo.Extra {
		extra[k] = authorizationv1.ExtraValue(v)
	}

	sar := &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   userInfo.Username,
			UID:    userInfo.UID,
			Groups: userInfo.Groups,
			Extra:  extra,
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Group:       "register.open-cluster-management.io",
				Resource:    "managedclusters",
				Verb:        "update",
				Subresource: "accept",
				Name:        clusterName,
			},
		},
	}
	sar, err := r.kubeClient.AuthorizationV1().SubjectAccessReviews().Create(context.TODO(), sar, metav1.CreateOptions{})
	if err != nil {
		return apierrors.NewForbidden(
			v1.Resource("managedclusters/accept"),
			clusterName,
			err,
		)
	}

	if !sar.Status.Allowed {
		return apierrors.NewForbidden(
			v1.Resource("managedclusters/accept"),
			clusterName,
			fmt.Errorf("user %q cannot update the HubAcceptsClient field", userInfo.Username),
		)
	}

	return nil
}

// validateClusterNamespace checks the cluster namespace, if the namespace is terminating, reject the accept request.
func (r *ManagedClusterWebhook) validateAcceptByClusterNamespace(clusterName string) error {
	clusterNamespace, err := r.kubeClient.CoreV1().Namespaces().Get(context.TODO(), clusterName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return apierrors.NewForbidden(
			v1.Resource("managedclusters/accept"),
			clusterName,
			err,
		)
	}
	if clusterNamespace.Status.Phase == corev1.NamespaceTerminating {
		return apierrors.NewForbidden(
			v1.Resource("managedclusters/accept"),
			clusterName,
			fmt.Errorf("cluster namespace %q is terminating", clusterName),
		)
	}
	return nil
}

// allowSetClusterSetLabel checks whether a request user has been authorized to set clusterset label
func (r *ManagedClusterWebhook) allowSetClusterSetLabel(ctx context.Context, userInfo authenticationv1.UserInfo, originalClusterSet, newClusterSet string) error {
	if originalClusterSet == newClusterSet {
		return nil
	}

	if len(originalClusterSet) > 0 {
		err := r.allowUpdateClusterSet(ctx, userInfo, originalClusterSet)
		if err != nil {
			return err
		}
	}

	if len(newClusterSet) > 0 {
		err := r.allowUpdateClusterSet(ctx, userInfo, newClusterSet)
		if err != nil {
			return err
		}
	}

	return nil
}

// allowUpdateClusterSet checks whether a request user has been authorized to add/remove a ManagedCluster
// to/from the ManagedClusterSet
func (r *ManagedClusterWebhook) allowUpdateClusterSet(ctx context.Context, userInfo authenticationv1.UserInfo, clusterSetName string) error {
	extra := make(map[string]authorizationv1.ExtraValue)
	for k, v := range userInfo.Extra {
		extra[k] = authorizationv1.ExtraValue(v)
	}

	sar := &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   userInfo.Username,
			UID:    userInfo.UID,
			Groups: userInfo.Groups,
			Extra:  extra,
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Group:       "cluster.open-cluster-management.io",
				Resource:    "managedclustersets",
				Subresource: "join",
				Name:        clusterSetName,
				Verb:        "create",
			},
		},
	}
	sar, err := r.kubeClient.AuthorizationV1().SubjectAccessReviews().Create(ctx, sar, metav1.CreateOptions{})
	if err != nil {
		return apierrors.NewForbidden(
			v1.Resource("managedclustersets/join"),
			clusterSetName,
			err,
		)
	}

	if !sar.Status.Allowed {
		return apierrors.NewForbidden(
			v1.Resource("managedclustersets/join"),
			clusterSetName,
			fmt.Errorf("user %q cannot add/remove a ManagedCluster to/from ManagedClusterSet %q specified in the %s label",
				userInfo.Username, clusterSetName, clusterv1beta2.ClusterSetLabel),
		)
	}

	return nil
}
