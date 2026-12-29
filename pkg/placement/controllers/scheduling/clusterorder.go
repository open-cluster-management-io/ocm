package scheduling

import (
	"encoding/binary"
	"hash/fnv"

	clusterapiv1beta1 "open-cluster-management.io/api/cluster/v1beta1"
)

// PROTOTYPE ONLY: until spec.prioritizerPolicy.clusterOrder exists in
// open-cluster-management.io/api, the cluster order is read from these annotations.
const (
	clusterOrderTypeAnnotation = "cluster.open-cluster-management.io/experimental-cluster-order"
	clusterOrderSeedAnnotation = "cluster.open-cluster-management.io/experimental-cluster-order-seed"
)

type clusterOrderType string

const (
	clusterOrderAlphabetical clusterOrderType = "Alphabetical"
	clusterOrderHash         clusterOrderType = "Hash"
)

type clusterOrder struct {
	Type clusterOrderType
	Seed string
}

func clusterOrderFor(placement *clusterapiv1beta1.Placement) clusterOrder {
	order := clusterOrder{Type: clusterOrderAlphabetical}
	if clusterOrderType(placement.Annotations[clusterOrderTypeAnnotation]) == clusterOrderHash {
		order.Type = clusterOrderHash
		order.Seed = placement.Annotations[clusterOrderSeedAnnotation]
	}
	return order
}

// clusterOrderLess orders clusters with equal total score. It never overrides
// a score difference produced by prioritizers.
func clusterOrderLess(placement *clusterapiv1beta1.Placement) func(a, b string) bool {
	order := clusterOrderFor(placement)
	if order.Type != clusterOrderHash {
		return func(a, b string) bool { return a < b }
	}
	salt := hashSalt(order.Seed, placement.Namespace, placement.Name)
	return func(a, b string) bool {
		ha, hb := rendezvousHash(salt, a), rendezvousHash(salt, b)
		if ha != hb {
			return ha > hb
		}
		return a < b
	}
}

// hashSalt is keyed on namespace/name, not UID, so a Placement recreated by
// GitOps lands on the same clusters. The seed is length-prefixed because it is
// free-form and could otherwise collide with the namespace/name part; an empty
// seed adds nothing, so it gives the same order as no seed.
func hashSalt(seed, namespace, name string) []byte {
	var salt []byte
	if seed != "" {
		salt = binary.AppendUvarint(salt, uint64(len(seed)))
		salt = append(salt, seed...)
	}
	salt = append(salt, namespace...)
	salt = append(salt, '/')
	salt = append(salt, name...)
	return append(salt, '/')
}

// rendezvousHash uses FNV-1a because it is stable across processes and
// restarts, unlike hash/maphash or math/rand. FNV-1a alone mixes the final
// bytes poorly, and cluster names often differ only there (cluster1, cluster2),
// so the result is passed through the MurmurHash3 64-bit finalizer.
func rendezvousHash(salt []byte, cluster string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write(salt)
	_, _ = h.Write([]byte(cluster))
	return fmix64(h.Sum64())
}

func fmix64(k uint64) uint64 {
	k ^= k >> 33
	k *= 0xff51afd7ed558ccd
	k ^= k >> 33
	k *= 0xc4ceb9fe1a85ec53
	k ^= k >> 33
	return k
}
