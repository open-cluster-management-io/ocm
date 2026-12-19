package cluster

import (
	"context"
	"fmt"
	"slices"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	clusterclient "open-cluster-management.io/api/client/cluster/clientset/versioned"
	clusterinformerv1 "open-cluster-management.io/api/client/cluster/informers/externalversions/cluster/v1"
	clusterlisterv1 "open-cluster-management.io/api/client/cluster/listers/cluster/v1"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	clusterv1beta2 "open-cluster-management.io/api/cluster/v1beta2"
	clusterce "open-cluster-management.io/sdk-go/pkg/cloudevents/clients/cluster"
	"open-cluster-management.io/sdk-go/pkg/cloudevents/generic/types"
	"open-cluster-management.io/sdk-go/pkg/cloudevents/server"
	grpcauthn "open-cluster-management.io/sdk-go/pkg/server/grpc/authn"

	spiffeguard "open-cluster-management.io/ocm/pkg/registration/hub/spiffe"
	"open-cluster-management.io/ocm/pkg/server/services"
)

type ClusterService struct {
	clusterClient   clusterclient.Interface
	clusterLister   clusterlisterv1.ManagedClusterLister
	clusterInformer clusterinformerv1.ManagedClusterInformer
	codec           *clusterce.ManagedClusterCodec
	createdCheck    CreatedCheck
}

// CreatedCheck runs after the service has created a cluster for an agent. If it returns an
// error, the service deletes the cluster it created and returns that error.
type CreatedCheck func(ctx context.Context, cluster *clusterv1.ManagedCluster) error

// Option configures the cluster service.
type Option func(*ClusterService)

// WithCreatedCheck sets the check that runs after each create. The SPIFFE listener uses it to read
// the deletion records again once the cluster exists: a deletion recorded between the gate's check
// and the create still refuses an SVID issued before it.
func WithCreatedCheck(check CreatedCheck) Option {
	return func(c *ClusterService) { c.createdCheck = check }
}

func NewClusterService(clusterClient clusterclient.Interface, clusterInformer clusterinformerv1.ManagedClusterInformer,
	opts ...Option) server.Service {
	c := &ClusterService{
		clusterClient:   clusterClient,
		clusterLister:   clusterInformer.Lister(),
		clusterInformer: clusterInformer,
		codec:           clusterce.NewManagedClusterCodec(),
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

func (c *ClusterService) List(ctx context.Context, listOpts types.ListOptions) ([]*cloudevents.Event, error) {
	var evts []*cloudevents.Event
	cluster, err := c.clusterLister.Get(listOpts.ClusterName)
	if errors.IsNotFound(err) {
		return evts, nil
	}
	if err != nil {
		return nil, err
	}

	evt, err := c.codec.Encode(services.CloudEventsSourceKube, types.CloudEventsType{CloudEventsDataType: clusterce.ManagedClusterEventDataType}, cluster)
	if err != nil {
		return nil, err
	}

	return append(evts, evt), nil
}

func (c *ClusterService) HandleStatusUpdate(ctx context.Context, evt *cloudevents.Event) error {
	logger := klog.FromContext(ctx)

	eventType, err := types.ParseCloudEventsType(evt.Type())
	if err != nil {
		return fmt.Errorf("failed to parse cloud event type %s, %v", evt.Type(), err)
	}
	cluster, err := c.codec.Decode(evt)
	if err != nil {
		return err
	}
	if err := services.ValidateClusterName(evt, cluster.Name); err != nil {
		return err
	}

	logger.V(4).Info("handle cluster event",
		"clusterName", cluster.Name, "subResource", eventType.SubResource, "action", eventType.Action)

	switch eventType.Action {
	case types.CreateRequestAction:
		if eventType.SubResource != types.SubResourceSpec {
			return fmt.Errorf("unsupported subresource %s for cluster %s", eventType.SubResource, cluster.Name)
		}
		delete(cluster.Labels, clusterv1beta2.ClusterSetLabel)
		pinTrustDomain(ctx, cluster)
		created, err := c.clusterClient.ClusterV1().ManagedClusters().Create(ctx, cluster, metav1.CreateOptions{})
		if err != nil || c.createdCheck == nil {
			return err
		}
		return c.rollBackIfRefused(ctx, created)
	case types.UpdateRequestAction:
		if eventType.SubResource == types.SubResourceStatus {
			_, err := c.clusterClient.ClusterV1().ManagedClusters().UpdateStatus(ctx, cluster, metav1.UpdateOptions{})
			return err
		}

		current, err := c.clusterClient.ClusterV1().ManagedClusters().Get(ctx, cluster.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		clusterSet, hasClusterSet := current.Labels[clusterv1beta2.ClusterSetLabel]
		if hasClusterSet {
			if cluster.Labels == nil {
				cluster.Labels = map[string]string{}
			}
			cluster.Labels[clusterv1beta2.ClusterSetLabel] = clusterSet
		} else {
			delete(cluster.Labels, clusterv1beta2.ClusterSetLabel)
		}
		// Agents may not change the trust domain the cluster is pinned to, who registered it, or
		// the revocation finalizer; only hub users who may accept the cluster can. The webhook
		// sees only this server's ServiceAccount, so the copy from the stored object is the check.
		cluster.Finalizers = slices.DeleteFunc(cluster.Finalizers, func(f string) bool {
			return f == spiffeguard.RevocationFinalizer
		})
		if slices.Contains(current.Finalizers, spiffeguard.RevocationFinalizer) {
			cluster.Finalizers = append(cluster.Finalizers, spiffeguard.RevocationFinalizer)
		}
		for _, key := range hubSetAnnotations {
			if value, ok := current.Annotations[key]; ok {
				if cluster.Annotations == nil {
					cluster.Annotations = map[string]string{}
				}
				cluster.Annotations[key] = value
			} else {
				delete(cluster.Annotations, key)
			}
		}

		_, err = c.clusterClient.ClusterV1().ManagedClusters().Update(ctx, cluster, metav1.UpdateOptions{})
		return err
	default:
		return fmt.Errorf("unsupported action %s for cluster %s", eventType.Action, cluster.Name)
	}
}

func (c *ClusterService) RegisterHandler(ctx context.Context, handler server.EventHandler) {
	logger := klog.FromContext(ctx)
	if _, err := c.clusterInformer.Informer().AddEventHandler(c.EventHandlerFuncs(ctx, handler)); err != nil {
		logger.Error(err, "failed to register cluster informer event handler")
	}
}

// TODO handle type check error and event handler error
func (c *ClusterService) EventHandlerFuncs(ctx context.Context, handler server.EventHandler) *cache.ResourceEventHandlerFuncs {
	return &cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			cluster, ok := obj.(*clusterv1.ManagedCluster)
			if !ok {
				utilruntime.HandleErrorWithContext(ctx, fmt.Errorf("unknown type: %T", obj), "cluster add")
				return
			}

			eventTypes := types.CloudEventsType{
				CloudEventsDataType: clusterce.ManagedClusterEventDataType,
				SubResource:         types.SubResourceSpec,
				Action:              types.CreateRequestAction,
			}
			evt, err := c.codec.Encode(services.CloudEventsSourceKube, eventTypes, cluster)
			if err != nil {
				utilruntime.HandleErrorWithContext(ctx, err, "failed to encode cluster", "clusterName", cluster.Name)
				return
			}

			if err := handler.HandleEvent(ctx, evt); err != nil {
				utilruntime.HandleErrorWithContext(ctx, err, "failed to create cluster", "clusterName", cluster.Name)
			}
		},
		UpdateFunc: func(oldObj, newObj interface{}) {
			cluster, ok := newObj.(*clusterv1.ManagedCluster)
			if !ok {
				utilruntime.HandleErrorWithContext(ctx, fmt.Errorf("unknown type: %T", newObj), "cluster update")
				return
			}

			eventTypes := types.CloudEventsType{
				CloudEventsDataType: clusterce.ManagedClusterEventDataType,
				SubResource:         types.SubResourceSpec,
				Action:              types.UpdateRequestAction,
			}
			evt, err := c.codec.Encode(services.CloudEventsSourceKube, eventTypes, cluster)
			if err != nil {
				utilruntime.HandleErrorWithContext(ctx, err, "failed to encode cluster", "clusterName", cluster.Name)
				return
			}

			if err := handler.HandleEvent(ctx, evt); err != nil {
				utilruntime.HandleErrorWithContext(ctx, err, "failed to update cluster", "clusterName", cluster.Name)
			}
		},
	}
}

// hubSetAnnotations are set by the hub from the creating agent's SVID; agents can't set or
// change them.
var hubSetAnnotations = []string{clusterv1.SPIFFETrustDomainAnnotationKey, clusterv1.SPIFFERegisteredByAnnotationKey,
	spiffeguard.RegisteredAtAnnotation}

// pinTrustDomain sets the annotations of a cluster an agent creates from the agent's SVID,
// whatever the request says: the trust domain the cluster is pinned to, and the SPIFFE ID that
// registered it, which auto-approval matches. Any other agent may not set them.
// rollBackIfRefused deletes a cluster the service has just created if the created check refuses
// it. The UID precondition makes sure only that object is deleted, not one created after it.
func (c *ClusterService) rollBackIfRefused(ctx context.Context, created *clusterv1.ManagedCluster) error {
	refused := c.createdCheck(ctx, created)
	if refused == nil {
		return nil
	}
	uid := created.UID
	err := c.clusterClient.ClusterV1().ManagedClusters().Delete(ctx, created.Name,
		metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
	if err != nil && !errors.IsNotFound(err) && !errors.IsConflict(err) {
		return fmt.Errorf("%w; deleting the cluster created anyway failed: %v", refused, err)
	}
	klog.FromContext(ctx).Info("deleted a cluster created by a refused agent", "cluster", created.Name, "reason", refused)
	return refused
}

func pinTrustDomain(ctx context.Context, cluster *clusterv1.ManagedCluster) {
	for _, key := range hubSetAnnotations {
		delete(cluster.Annotations, key)
	}
	cluster.Finalizers = slices.DeleteFunc(cluster.Finalizers, func(f string) bool {
		return f == spiffeguard.RevocationFinalizer
	})
	id, ok := grpcauthn.OCMIdentityFromContext(ctx)
	if !ok {
		// The grpc listener: no SVID, so no pin and no finalizer, whatever the request says.
		return
	}
	if cluster.Annotations == nil {
		cluster.Annotations = map[string]string{}
	}
	cluster.Annotations[clusterv1.SPIFFETrustDomainAnnotationKey] = id.TrustDomain
	if sid, ok := ctx.Value(grpcauthn.ContextSPIFFEIDKey).(spiffeid.ID); ok {
		cluster.Annotations[clusterv1.SPIFFERegisteredByAnnotationKey] = sid.String()
	}
	// When the creating SVID was issued: if the created check refuses it and the rollback
	// fails, the registration controller deletes the cluster from this.
	if issued, ok := grpcauthn.SVIDIssuedFromContext(ctx); ok {
		cluster.Annotations[spiffeguard.RegisteredAtAnnotation] = issued.UTC().Format(time.RFC3339Nano)
	}
	// The revocation finalizer is set by the write that pins the cluster: a cluster deleted a
	// moment later, or while the registration controller is down, still leaves a deletion record.
	if !slices.Contains(cluster.Finalizers, spiffeguard.RevocationFinalizer) {
		cluster.Finalizers = append(cluster.Finalizers, spiffeguard.RevocationFinalizer)
	}
}
