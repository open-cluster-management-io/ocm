package spiffe

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
)

const (
	// LifetimeConfigMapName keeps the highest maxSVIDLifetime in force lately, so that the
	// deletion records still cover it while a lower value rolls out.
	LifetimeConfigMapName = "spiffe-max-svid-lifetime"

	lifetimeKey   = "lifetime"
	lowerAfterKey = "lowerAfter"
)

// EffectiveMaxSVIDLifetime returns the maxSVIDLifetime to size deletion records with: current,
// or a higher value in force before it while that can still be accepted somewhere.
//
// The operator rolls the registration controller and the gRPC server out separately, so when the
// setting is lowered a gRPC server pod may still accept SVIDs that live as long as the old value
// after this controller writes records with the new one. A record sized by the new value could
// then be deleted while such an SVID is still accepted. So a lower value takes effect for the
// records only after the old value has passed since it was first seen, by when the rollout is
// long done and every SVID accepted under the old value has expired. A higher value takes effect
// at once. The value is kept in a ConfigMap in namespace; it holds no secret.
func EffectiveMaxSVIDLifetime(ctx context.Context, client kubernetes.Interface, namespace string,
	current time.Duration, now time.Time) (time.Duration, error) {
	cms := client.CoreV1().ConfigMaps(namespace)
	cm, err := cms.Get(ctx, LifetimeConfigMapName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = cms.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: LifetimeConfigMapName, Namespace: namespace},
			Data:       map[string]string{lifetimeKey: current.String()},
		}, metav1.CreateOptions{})
		return current, err
	}
	if err != nil {
		return 0, err
	}
	stored, err := time.ParseDuration(cm.Data[lifetimeKey])
	if err != nil || stored <= 0 {
		// Unreadable: start again from the current value.
		stored = current
	}
	set := func(data map[string]string) error {
		updated := cm.DeepCopy()
		updated.Data = data
		_, err := cms.Update(ctx, updated, metav1.UpdateOptions{})
		return err
	}
	if current >= stored {
		if current != stored || cm.Data[lowerAfterKey] != "" || cm.Data[lifetimeKey] != current.String() {
			if err := set(map[string]string{lifetimeKey: current.String()}); err != nil {
				return 0, err
			}
		}
		return current, nil
	}
	// Lowered: keep the old value until it has passed since the lowering was first seen.
	lowerAfter, err := time.Parse(time.RFC3339, cm.Data[lowerAfterKey])
	if err != nil {
		lowerAfter = now.Add(stored)
		if err := set(map[string]string{lifetimeKey: stored.String(), lowerAfterKey: lowerAfter.UTC().Format(time.RFC3339Nano)}); err != nil {
			return 0, err
		}
	}
	if now.Before(lowerAfter) {
		klog.FromContext(ctx).Info("sizing SPIFFE deletion records with the previous maxSVIDLifetime while the lower one rolls out",
			"previous", stored, "current", current, "until", lowerAfter.UTC().Format(time.RFC3339))
		return stored, nil
	}
	if err := set(map[string]string{lifetimeKey: current.String()}); err != nil {
		return 0, err
	}
	return current, nil
}

// ValidateMaxSVIDLifetime refuses a limit of zero or less: the hub would accept SVIDs of any
// lifetime, and the deletion records could not cover them.
func ValidateMaxSVIDLifetime(d time.Duration) error {
	if d <= 0 {
		return fmt.Errorf("--spiffe-max-svid-lifetime must be more than 0, got %s", d)
	}
	return nil
}
