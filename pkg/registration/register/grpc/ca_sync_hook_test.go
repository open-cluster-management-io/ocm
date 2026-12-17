package grpc

import (
	"testing"
	"time"
)

func TestSetCABundleSyncIntervalsForTesting(t *testing.T) {
	originalSync := caBundleSyncInterval
	originalUnsupported := caBundleUnsupportedRetryInterval
	originalRPC := caBundleRPCTimeout
	t.Cleanup(func() {
		caBundleSyncInterval = originalSync
		caBundleUnsupportedRetryInterval = originalUnsupported
		caBundleRPCTimeout = originalRPC
	})

	restore := SetCABundleSyncIntervalsForTesting(2*time.Second, 3*time.Second, 4*time.Second)
	if caBundleSyncInterval != 2*time.Second {
		t.Fatalf("expected sync interval 2s, got %v", caBundleSyncInterval)
	}
	if caBundleUnsupportedRetryInterval != 3*time.Second {
		t.Fatalf("expected unsupported retry interval 3s, got %v", caBundleUnsupportedRetryInterval)
	}
	if caBundleRPCTimeout != 4*time.Second {
		t.Fatalf("expected RPC timeout 4s, got %v", caBundleRPCTimeout)
	}

	restore()
	if caBundleSyncInterval != originalSync {
		t.Fatalf("expected sync interval restored to %v, got %v", originalSync, caBundleSyncInterval)
	}
	if caBundleUnsupportedRetryInterval != originalUnsupported {
		t.Fatalf("expected unsupported retry interval restored to %v, got %v", originalUnsupported, caBundleUnsupportedRetryInterval)
	}
	if caBundleRPCTimeout != originalRPC {
		t.Fatalf("expected RPC timeout restored to %v, got %v", originalRPC, caBundleRPCTimeout)
	}
}
