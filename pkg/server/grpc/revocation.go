package grpc

import (
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	addonv1beta1 "open-cluster-management.io/api/addon/v1beta1"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
)

// connectionCloser is what revocation needs from the SPIFFE connection registry.
type connectionCloser interface {
	CloseCluster(cluster string) int
	CloseClusterOutsideTrustDomain(cluster, trustDomain string) int
	CloseAddOn(cluster, addon string) int
}

// clusterRevocationHandler closes a cluster's SPIFFE connections, Klusterlet and add-on agents
// alike, when the hub withdraws access: the cluster goes from accepted to denied, starts
// deleting, or is deleted. A cluster that was never accepted keeps its connections, as with the
// grpc driver: its agent may create the cluster and update its status before acceptance.
// Closing is the fast path; new requests are refused by the cluster gate and RBAC.
//
// A stream may be opened for a cluster that doesn't exist yet, when the gate has no pin to check.
// So when a cluster is created, the connections for its name from any other trust domain than
// its pin are closed, and all of them if it has no pin: only the agents the gate lets in now
// reconnect.
func clusterRevocationHandler(reg connectionCloser) cache.ResourceEventHandler {
	closeCluster := func(name, why string) {
		if n := reg.CloseCluster(name); n > 0 {
			klog.Infof("closed %d connection(s) of cluster %s: %s", n, name, why)
		}
	}
	return cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			c, ok := obj.(*clusterv1.ManagedCluster)
			if !ok {
				return
			}
			pin := c.Annotations[clusterv1.SPIFFETrustDomainAnnotationKey]
			if n := reg.CloseClusterOutsideTrustDomain(c.Name, pin); n > 0 {
				klog.Infof("closed %d connection(s) of cluster %s: it was created pinned to %q", n, c.Name, pin)
			}
		},
		UpdateFunc: func(oldObj, newObj any) {
			older, ok1 := oldObj.(*clusterv1.ManagedCluster)
			newer, ok2 := newObj.(*clusterv1.ManagedCluster)
			if !ok1 || !ok2 {
				return
			}
			switch {
			case older.UID != newer.UID:
				// The informer missed a delete and saw the cluster created again under the same
				// name: the old cluster's connections go, as on a delete.
				closeCluster(newer.Name, "cluster deleted and created again")
			case newer.DeletionTimestamp != nil && older.DeletionTimestamp == nil:
				closeCluster(newer.Name, "cluster is being deleted")
			case older.Spec.HubAcceptsClient && !newer.Spec.HubAcceptsClient:
				closeCluster(newer.Name, "hubAcceptsClient is false")
			case older.Annotations[clusterv1.SPIFFETrustDomainAnnotationKey] != newer.Annotations[clusterv1.SPIFFETrustDomainAnnotationKey]:
				// The gate checks the pin when a stream opens; close the open ones so the agents
				// reconnect and only those from the new trust domain get back in.
				closeCluster(newer.Name, "trust domain pin changed")
			}
		},
		DeleteFunc: func(obj any) {
			if c, ok := tombstone[*clusterv1.ManagedCluster](obj); ok {
				closeCluster(c.Name, "cluster deleted")
			}
		},
	}
}

// addOnRevocationHandler closes one add-on's SPIFFE connections on its cluster when the add-on
// is disabled (its ManagedClusterAddOn starts deleting or is deleted).
func addOnRevocationHandler(reg connectionCloser) cache.ResourceEventHandler {
	closeAddOn := func(a *addonv1beta1.ManagedClusterAddOn, why string) {
		if n := reg.CloseAddOn(a.Namespace, a.Name); n > 0 {
			klog.Infof("closed %d connection(s) of add-on %s on cluster %s: %s", n, a.Name, a.Namespace, why)
		}
	}
	return cache.ResourceEventHandlerFuncs{
		UpdateFunc: func(oldObj, newObj any) {
			older, ok1 := oldObj.(*addonv1beta1.ManagedClusterAddOn)
			newer, ok2 := newObj.(*addonv1beta1.ManagedClusterAddOn)
			if !ok1 || !ok2 {
				return
			}
			switch {
			case older.UID != newer.UID:
				closeAddOn(newer, "add-on deleted and created again")
			case newer.DeletionTimestamp != nil && older.DeletionTimestamp == nil:
				closeAddOn(newer, "add-on is being deleted")
			}
		},
		DeleteFunc: func(obj any) {
			if a, ok := tombstone[*addonv1beta1.ManagedClusterAddOn](obj); ok {
				closeAddOn(a, "add-on deleted")
			}
		},
	}
}

// tombstone returns the object of a delete event, unwrapping DeletedFinalStateUnknown.
func tombstone[T any](obj any) (T, bool) {
	if d, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = d.Obj
	}
	t, ok := obj.(T)
	return t, ok
}

// registerRevocationHandlers makes the cluster and add-on informers close the connections the
// hub no longer allows.
func registerRevocationHandlers(clusters, addOns cache.SharedIndexInformer, reg connectionCloser) error {
	if _, err := clusters.AddEventHandler(clusterRevocationHandler(reg)); err != nil {
		return err
	}
	_, err := addOns.AddEventHandler(addOnRevocationHandler(reg))
	return err
}
