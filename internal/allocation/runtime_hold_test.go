package allocation

import (
	"context"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestRuntimeProofRetainsBothClaimKinds(t *testing.T) {
	allocation := &fleetv1.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{ops.RetainNetworkClaimsAnnotation: "true"}}}
	allocator := &Allocator{}
	for _, all := range []bool{false, true} {
		if gone, err := allocator.releaseBootAddresses(context.Background(), allocation, all); gone || err != nil {
			t.Fatalf("boot claim released: %v %v", gone, err)
		}
	}
	if gone, err := allocator.releaseNetwork(context.Background(), allocation); gone || err != nil {
		t.Fatalf("runtime claim released: %v %v", gone, err)
	}
}
