package custody

import (
	"crypto/sha256"
	"fmt"
	"regexp"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NewApproval constructs a legacy record. It does not qualify or revoke a plan.
func NewApproval(plan *ops.DeviceCommissioningPlan, approver ops.Creator) (*ops.DeviceCommissioningPlanApproval, error) {
	reference, err := PlanReferenceOf(plan)
	if err != nil {
		return nil, err
	}
	return &ops.DeviceCommissioningPlanApproval{
		ObjectMeta: metav1.ObjectMeta{Name: ApprovalName(plan), Namespace: plan.Namespace},
		Spec:       ops.DeviceCommissioningPlanApprovalSpec{Creator: approver, PlanRef: reference},
	}, nil
}

// NewCommissioning returns a commissioning of the Device under the plan as
// read, with an exact copy of its content, for the operator to create.
func NewCommissioning(device *inventory.Device, plan *ops.DeviceCommissioningPlan, operator ops.Creator, reason string) (*ops.DeviceCommissioning, error) {
	reference, err := PlanReferenceOf(plan)
	if err != nil {
		return nil, err
	}
	return &ops.DeviceCommissioning{
		// The label records the Device incarnation, which admission compares
		// with the Device.
		ObjectMeta: metav1.ObjectMeta{GenerateName: device.Name + "-commission-", Namespace: device.Namespace,
			Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}},
		Spec: ops.DeviceCommissioningSpec{
			OperationEnvelope: ops.OperationEnvelope{Creator: operator, DeviceRef: ops.DeviceReference{Name: device.Name},
				Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: reason}}},
			Plan: ops.CommissioningPlanInput{ApprovedPlanReference: ExecutionReference(reference, plan), Content: plan.Spec.Content},
		},
	}, nil
}

// A diagnostic's reason ends by naming the person's manual preflight record
// by the SHA-256 of its exact bytes, so the admitted operation shows which
// passing record it ran under.
const preflightPrefix = "; preflight sha256:"

var preflightNamed = regexp.MustCompile(`^.+; preflight sha256:[0-9a-f]{64}$`)

// WithPreflight returns the reason followed by the preflight record's digest.
func WithPreflight(reason string, record []byte) string {
	return fmt.Sprintf("%s%s%x", reason, preflightPrefix, sha256.Sum256(record))
}

// PreflightNamed reports whether a reason names a preflight record.
func PreflightNamed(reason string) bool { return preflightNamed.MatchString(reason) }
