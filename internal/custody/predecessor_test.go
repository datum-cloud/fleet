package custody

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// The message is for every server, and None is refused on an adopted one.
func TestThePredecessorUnknownMessageCoversAnAdoptedServer(t *testing.T) {
	if !strings.Contains(PredecessorUnknownMessage, "None, or ExistingWorkload if the server ran a workload before Fleet took it over") {
		t.Fatal(PredecessorUnknownMessage)
	}
}

// TestAnInstallationRunsOnlyOverThePredecessorItRecorded covers the check
// admission makes for an allocation's installation.
func TestAnInstallationRunsOnlyOverThePredecessorItRecorded(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := ops.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	installation := func(allocation, request string, phase ops.Phase, fence int64, finished time.Time) *ops.DeviceInstallation {
		out := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: InstallationName(allocation, request), Namespace: "default", CreationTimestamp: metav1.NewTime(created), Labels: map[string]string{ops.LabelDeviceUID: "device-1"}}}
		out.Spec.Authority = ops.Authority{AllocationRef: &ops.LocalReference{Name: allocation}}
		at := metav1.NewTime(finished)
		out.Status = ops.OperationStatus{Phase: phase, Fence: fence, FinishedAt: &at}
		return out
	}
	later, earlier := created.Add(time.Minute), created.Add(-DefaultSkewMargin-time.Second)
	ran := InstallationName("alloc-a", "ran")
	ended := func(fence int64, reason string) *ops.DeviceInstallation {
		out := installation("alloc-a", "ran", ops.PhaseFailed, fence, later)
		out.Status.Reason = reason
		if fence != 0 {
			out.Status.Admission = admitted(fence)
		}
		return out
	}
	for name, test := range map[string]struct {
		others   []*ops.DeviceInstallation
		recorded string
		refused  string
	}{
		"nothing installed":                                 {recorded: NoPredecessor},
		"the recorded one still runs":                       {recorded: ran, others: []*ops.DeviceInstallation{installation("alloc-a", "ran", ops.PhaseSucceeded, 3, earlier)}},
		"another ran first":                                 {recorded: NoPredecessor, refused: ReasonPredecessorMismatch, others: []*ops.DeviceInstallation{installation("alloc-a", "ran", ops.PhaseSucceeded, 3, later)}},
		"another replaced the recorded one":                 {recorded: ran, refused: ReasonPredecessorMismatch, others: []*ops.DeviceInstallation{installation("alloc-a", "ran", ops.PhaseSucceeded, 3, earlier), installation("alloc-a", "next", ops.PhaseSucceeded, 4, later)}},
		"the recorded one ran last":                         {recorded: ran, others: []*ops.DeviceInstallation{installation("alloc-a", "ran", ops.PhaseSucceeded, 4, earlier), installation("alloc-a", "next", ops.PhaseSucceeded, 3, later)}},
		"another was refused before admission":              {recorded: NoPredecessor, others: []*ops.DeviceInstallation{ended(0, ReasonHolderMismatch)}},
		"another was withdrawn":                             {recorded: NoPredecessor, others: []*ops.DeviceInstallation{ended(3, ReasonWithdrawn)}},
		"no site process began another":                     {recorded: NoPredecessor, others: []*ops.DeviceInstallation{ended(3, ReasonStale)}},
		"another passed its deadline":                       {recorded: NoPredecessor, refused: ReasonPredecessorUnknown, others: []*ops.DeviceInstallation{ended(3, ReasonDeadlineExceeded)}},
		"another's evidence was rejected":                   {recorded: NoPredecessor, refused: ReasonPredecessorUnknown, others: []*ops.DeviceInstallation{ended(3, ReasonInvalidEvidence)}},
		"another lost its BMC":                              {recorded: NoPredecessor, refused: ReasonPredecessorUnknown, others: []*ops.DeviceInstallation{ended(3, ReasonBMCUnavailable)}},
		"asked for after another passed its deadline":       {recorded: ran, others: []*ops.DeviceInstallation{ended(3, ReasonDeadlineExceeded)}},
		"made before the record, within the clocks' margin": {refused: ReasonPredecessorMismatch, others: []*ops.DeviceInstallation{installation("alloc-a", "ran", ops.PhaseSucceeded, 3, created.Add(-time.Second))}},
		"another allocation's":                              {recorded: NoPredecessor, others: []*ops.DeviceInstallation{installation("alloc-b", "ran", ops.PhaseSucceeded, 3, later)}},
		"made before the record, nothing installed":         {},
		"made before the record, after the current":         {others: []*ops.DeviceInstallation{installation("alloc-a", "ran", ops.PhaseSucceeded, 3, earlier)}},
		"made before the record, another ran first":         {refused: ReasonPredecessorMismatch, others: []*ops.DeviceInstallation{installation("alloc-a", "ran", ops.PhaseSucceeded, 3, later)}},
		"made before the record, another ran in its second": {refused: ReasonPredecessorMismatch, others: []*ops.DeviceInstallation{installation("alloc-a", "ran", ops.PhaseSucceeded, 3, created)}},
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
			refusal := checkPredecessor(context.Background(), &Admission{Operation: subject, Reader: builder.Build(), SkewMargin: DefaultSkewMargin})
			if (refusal == nil) != (test.refused == "") || (refusal != nil && (refusal.Reason != test.refused || refusal.Retry)) {
				t.Fatalf("refusal = %+v, want %q", refusal, test.refused)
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
