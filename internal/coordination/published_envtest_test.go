package coordination

import (
	"context"
	"errors"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// These tests call the site's status write directly, against the cell API
// server and with no manager, so nothing else writes the handoff or the
// site's record of it. They prove the record after a failed write.

var errNoAnswer = errors.New("the API server did not answer")

// unmanaged is a site reconciler with no manager, and a handoff on the cell
// API server whose status carries landed when it is not nil. Each status
// write of the reconciler passes through around.
func unmanaged(t *testing.T, name string, landed *Observation, around func(*MachineAllocationHandoff, func() error) error) (*SiteReconciler, *MachineAllocationHandoff) {
	t.Helper()
	_, admin := cellAPI(t)
	// Another cell's label: no site manager of these tests caches it.
	cell := "cell-example-unmanaged"
	handoff := &MachineAllocationHandoff{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: map[string]string{CellLabel: cell, RoleLabel: RoleReport}}, Spec: Spec{Cell: cell, Device: device}}
	if err := admin.Create(context.Background(), handoff); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := admin.Delete(context.Background(), handoff); err != nil && !apierrors.IsNotFound(err) {
			t.Error(err)
		}
	})
	if landed != nil {
		handoff.Status.Observation = landed
		if err := admin.Status().Update(context.Background(), handoff); err != nil {
			t.Fatal(err)
		}
	}
	r := &SiteReconciler{Client: onStatusWrite(admin, around), Reader: admin, Namespace: namespace, Cell: cellName}
	r.init()
	return r, handoff
}

func refuse(*MachineAllocationHandoff, func() error) error { return errNoAnswer }

// twoWrites holds two status writes of one handoff in the API server's call,
// and refuses each one when the test lets it go.
type twoWrites struct {
	calls   chan int
	in, out [2]chan struct{}
}

func newTwoWrites() *twoWrites {
	w := &twoWrites{calls: make(chan int, 2)}
	w.calls <- 0
	w.calls <- 1
	for i := range w.in {
		w.in[i], w.out[i] = make(chan struct{}), make(chan struct{})
	}
	return w
}

func (w *twoWrites) around(*MachineAllocationHandoff, func() error) error {
	i := <-w.calls
	close(w.in[i])
	<-w.out[i]
	return errNoAnswer
}

// write starts the status write of an observation with the digest, and
// returns once the write waits in the API server's call.
func (w *twoWrites) write(r *SiteReconciler, handoff *MachineAllocationHandoff, digest string, i int) <-chan error {
	done := make(chan error, 1)
	go func() {
		done <- r.writeStatus(context.Background(), handoff, Observation{Cell: cellName, AssignmentDigest: digest})
	}()
	<-w.in[i]
	return done
}

func record(r *SiteReconciler, name string) (Observation, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	observation, ok := r.published[name]
	return observation, ok
}

// TestTwoFailedWritesKeepTheLandedRecord: two status writes of one handoff
// overlap (the worker's begun record and a reconcile's observation), and
// both fail. The one that began first fails first. The site's record must be
// the one that landed before both, which the API server holds.
func TestTwoFailedWritesKeepTheLandedRecord(t *testing.T) {
	w := newTwoWrites()
	landed := Observation{Cell: cellName, AssignmentDigest: "landed"}
	r, handoff := unmanaged(t, "handoff-example-two-failed-writes", &landed, w.around)
	r.published[handoff.Name] = landed
	first := w.write(r, handoff, "first", 0)
	second := w.write(r, handoff, "second", 1)
	close(w.out[0])
	<-first
	close(w.out[1])
	<-second
	if got, _ := record(r, handoff.Name); got.AssignmentDigest != "landed" {
		t.Fatalf("both writes failed, and the site's record is %q, a write that never landed", got.AssignmentDigest)
	}
}

// TestAFailedWriteKeepsTheRecordOfALaterWrite: a status write fails while a
// later write of the same handoff is still in the API server's call. The
// site's record stays the later write's, so the site knows that write's own
// event if the write lands.
func TestAFailedWriteKeepsTheRecordOfALaterWrite(t *testing.T) {
	w := newTwoWrites()
	landed := Observation{Cell: cellName, AssignmentDigest: "landed"}
	r, handoff := unmanaged(t, "handoff-example-later-write", &landed, w.around)
	r.published[handoff.Name] = landed
	first := w.write(r, handoff, "first", 0)
	second := w.write(r, handoff, "second", 1)
	close(w.out[0])
	<-first
	got, _ := record(r, handoff.Name)
	close(w.out[1])
	<-second
	if got.AssignmentDigest != "second" {
		t.Fatalf("the first write failed while the second was in flight, and the site's record is %q, not the second write's", got.AssignmentDigest)
	}
}

// TestAFailedWriteLeavesNoRecordWhenNoneIsKnown: a status write fails, and
// the API server holds no observation of the handoff, or the site cannot
// read it. The site then keeps no record. Its next reconcile reads the
// handoff from the API server only when the cache shows an observation.
func TestAFailedWriteLeavesNoRecordWhenNoneIsKnown(t *testing.T) {
	landed := Observation{Cell: cellName, AssignmentDigest: "landed"}
	for _, c := range []struct {
		name, handoff string
		landed        *Observation
		unreadable    bool
	}{
		{name: "the API server holds no observation", handoff: "handoff-example-no-observation"},
		{name: "the handoff cannot be read", handoff: "handoff-example-unreadable", landed: &landed, unreadable: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, handoff := unmanaged(t, c.handoff, c.landed, refuse)
			if c.landed != nil {
				r.published[handoff.Name] = *c.landed
			}
			if c.unreadable {
				r.Reader = interceptor.NewClient(unwatched{r.Reader.(ctrlclient.Client)}, interceptor.Funcs{
					Get: func(context.Context, ctrlclient.WithWatch, ctrlclient.ObjectKey, ctrlclient.Object, ...ctrlclient.GetOption) error {
						return errNoAnswer
					},
				})
			}
			if err := r.writeStatus(context.Background(), handoff, Observation{Cell: cellName, AssignmentDigest: "refused"}); !errors.Is(err, errNoAnswer) {
				t.Fatalf("the write returned %v", err)
			}
			if got, ok := record(r, handoff.Name); ok {
				t.Fatalf("the write failed, and the site keeps the record %q", got.AssignmentDigest)
			}
		})
	}
}
