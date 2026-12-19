package spiffe

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"
)

func TestEffectiveMaxSVIDLifetime(t *testing.T) {
	ctx := context.TODO()
	kube := kubefake.NewSimpleClientset()
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	get := func(now time.Time, current time.Duration) time.Duration {
		t.Helper()
		d, err := EffectiveMaxSVIDLifetime(ctx, kube, hubNamespace, current, now)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if d := get(t0, 24*time.Hour); d != 24*time.Hour {
		t.Fatalf("first run: %s", d)
	}
	// Lowered to 1h: the records keep using 24h until 24h after the lowering was first seen.
	if d := get(t0.Add(time.Hour), time.Hour); d != 24*time.Hour {
		t.Errorf("just lowered: %s, want 24h", d)
	}
	if d := get(t0.Add(10*time.Hour), time.Hour); d != 24*time.Hour {
		t.Errorf("restarted while lowering: %s, want 24h", d)
	}
	if d := get(t0.Add(25*time.Hour), time.Hour); d != time.Hour {
		t.Errorf("after the old lifetime passed: %s, want 1h", d)
	}
	// Raised: at once.
	if d := get(t0.Add(26*time.Hour), 48*time.Hour); d != 48*time.Hour {
		t.Errorf("raised: %s, want 48h", d)
	}
	// Lowered and raised back before the old value passed: the higher value, no wait left over.
	if d := get(t0.Add(27*time.Hour), 2*time.Hour); d != 48*time.Hour {
		t.Errorf("lowered again: %s, want 48h", d)
	}
	if d := get(t0.Add(28*time.Hour), 48*time.Hour); d != 48*time.Hour {
		t.Errorf("raised back: %s", d)
	}
	cm, err := kube.CoreV1().ConfigMaps(hubNamespace).Get(ctx, LifetimeConfigMapName, metav1.GetOptions{})
	if err != nil || cm.Data[lowerAfterKey] != "" || cm.Data[lifetimeKey] != "48h0m0s" {
		t.Errorf("stored %v, %v", cm, err)
	}
}

func TestValidateMaxSVIDLifetime(t *testing.T) {
	if ValidateMaxSVIDLifetime(0) == nil || ValidateMaxSVIDLifetime(-time.Second) == nil {
		t.Error("accepted a limit of zero or less")
	}
	if ValidateMaxSVIDLifetime(time.Hour) != nil {
		t.Error("refused 1h")
	}
}
