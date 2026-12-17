package custody

import (
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// TestAnInstallationRunsOnlyOverThePredecessorItRecorded covers the check
// admission makes for an allocation's installation.
func TestAnInstallationRunsOnlyOverThePredecessorItRecorded(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := ops.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	installation := func(allocation, request string, phase ops.Phase, fence int64, finished time.Time) *ops.DeviceInstallation {
		out := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: InstallationName(allocation, request), Namespace: "default", CreationTimestamp: metav1.NewTime(created)}}
		out.Spec.Authority = ops.Authority{AllocationRef: &ops.LocalReference{Name: allocation}}
		at := metav1.NewTime(finished)
		out.Status = ops.OperationStatus{Phase: phase, Fence: fence, FinishedAt: &at}
		return out
	}
	later, earlier := created.Add(time.Minute), created.Add(-time.Minute)
	ran := InstallationName("alloc-a", "ran")
	for name, test := range map[string]struct {
		others   []*ops.DeviceInstallation
		recorded string
		refused  bool
	}{
		"nothing installed":                                 {recorded: NoPredecessor},
		"the recorded one still runs":                       {recorded: ran, others: []*ops.DeviceInstallation{installation("alloc-a", "ran", ops.PhaseSucceeded, 3, earlier)}},
		"another ran first":                                 {recorded: NoPredecessor, refused: true, others: []*ops.DeviceInstallation{installation("alloc-a", "ran", ops.PhaseSucceeded, 3, later)}},
		"another replaced the recorded one":                 {recorded: ran, refused: true, others: []*ops.DeviceInstallation{installation("alloc-a", "ran", ops.PhaseSucceeded, 3, earlier), installation("alloc-a", "next", ops.PhaseSucceeded, 4, later)}},
		"the recorded one ran last":                         {recorded: ran, others: []*ops.DeviceInstallation{installation("alloc-a", "ran", ops.PhaseSucceeded, 4, earlier), installation("alloc-a", "next", ops.PhaseSucceeded, 3, later)}},
		"another failed":                                    {recorded: NoPredecessor, others: []*ops.DeviceInstallation{installation("alloc-a", "ran", ops.PhaseFailed, 3, later)}},
		"another allocation's":                              {recorded: NoPredecessor, others: []*ops.DeviceInstallation{installation("alloc-b", "ran", ops.PhaseSucceeded, 3, later)}},
		"made before the record, nothing installed":         {},
		"made before the record, after the current":         {others: []*ops.DeviceInstallation{installation("alloc-a", "ran", ops.PhaseSucceeded, 3, earlier)}},
		"made before the record, another ran first":         {refused: true, others: []*ops.DeviceInstallation{installation("alloc-a", "ran", ops.PhaseSucceeded, 3, later)}},
		"made before the record, another ran in its second": {refused: true, others: []*ops.DeviceInstallation{installation("alloc-a", "ran", ops.PhaseSucceeded, 3, created)}},
	} {
		t.Run(name, func(t *testing.T) {
			subject := installation("alloc-a", "subject", ops.PhasePending, 0, time.Time{})
			if test.recorded != "" {
				subject.Annotations = map[string]string{ops.AnnotationPredecessor: test.recorded}
			}
			builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(subject)
			for _, other := range test.others {
				builder.WithObjects(other)
			}
			refusal := checkPredecessor(context.Background(), &Admission{Operation: subject, Reader: builder.Build()})
			if (refusal != nil) != test.refused || (refusal != nil && (refusal.Reason != ReasonPredecessorMismatch || refusal.Retry)) {
				t.Fatalf("refusal = %+v, want refused %v", refusal, test.refused)
			}
		})
	}
	unreadable := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
		return errors.New("example")
	}}).Build()
	if refusal := checkPredecessor(context.Background(), &Admission{Operation: installation("alloc-a", "subject", ops.PhasePending, 0, time.Time{}), Reader: unreadable}); refusal == nil || !refusal.Retry {
		t.Fatalf("refusal = %+v, want a retry", refusal)
	}
}
