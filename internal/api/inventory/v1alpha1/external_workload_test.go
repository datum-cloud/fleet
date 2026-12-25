package v1alpha1

import "testing"

// TestExternalWorkloadAdmission checks that a recorded workload can only be
// ended by a new revision, never removed.
func TestExternalWorkloadAdmission(t *testing.T) {
	workload := func(state ExternalWorkloadState, revision int32, reason string) *ExternalWorkload {
		return &ExternalWorkload{State: state, Revision: revision, Reason: reason}
	}
	running := workload(ExternalWorkloadRunning, 1, "serves a cluster")
	for name, test := range map[string]struct {
		old, next *ExternalWorkload
		refused   bool
	}{
		"mark":                       {nil, running, false},
		"mark at a later revision":   {nil, workload(ExternalWorkloadRunning, 2, "serves a cluster"), true},
		"mark without a reason":      {nil, workload(ExternalWorkloadRunning, 1, " "), true},
		"unknown state":              {nil, workload("Paused", 1, "serves a cluster"), true},
		"unchanged":                  {running, workload(ExternalWorkloadRunning, 1, "serves a cluster"), false},
		"removed":                    {running, nil, true},
		"ended":                      {running, workload(ExternalWorkloadEnded, 2, "left the cluster"), false},
		"ended at the same revision": {running, workload(ExternalWorkloadEnded, 1, "left the cluster"), true},
		"ended, skipping a revision": {running, workload(ExternalWorkloadEnded, 3, "left the cluster"), true},
		"ended, then removed":        {workload(ExternalWorkloadEnded, 2, "left the cluster"), nil, true},
		"marked again":               {workload(ExternalWorkloadEnded, 2, "left the cluster"), workload(ExternalWorkloadRunning, 3, "joined again"), false},
	} {
		t.Run(name, func(t *testing.T) {
			old, next := syntheticDevice(), syntheticDevice()
			old.Spec.ExternalWorkload, next.Spec.ExternalWorkload = test.old, test.next
			if errs := admit(t, "Device", object(t, next), object(t, old)); (len(errs) != 0) != test.refused {
				t.Fatalf("errors = %v, want refused %v", errs, test.refused)
			}
		})
	}
	marked := syntheticDevice()
	marked.Spec.ExternalWorkload = running
	if errs := admit(t, "Device", object(t, marked), nil); len(errs) != 0 {
		t.Fatalf("a Device created with the mark: %v", errs)
	}
	marked.Spec.ExternalWorkload = workload("", 1, "serves a cluster")
	if !RunsExternalWorkload(&marked) {
		t.Fatal("a mark with no known state does not protect the server")
	}
}
