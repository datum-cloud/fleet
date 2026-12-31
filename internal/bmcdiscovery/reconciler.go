package bmcdiscovery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// Reconciler discovers one Device per reconcile. Devices without spec.bmc or
// without a credential Secret are skipped and their status is not written.
type Reconciler struct {
	// Devices reads Devices and writes only their status subresource.
	Devices client.Client
	// Secrets reads credential Secrets in Namespace of the local cluster.
	Secrets   client.Reader
	Namespace string
	Project   string
	BMC       BMC
	Requests  client.Reader
	// Custody, when set, reads DeviceCustody past any cache, only for a
	// Device whose watched custody shows an unanswered failed power
	// operation. One still recorded there asks for one BMC read.
	Custody client.Reader
	// Interval, RetryBase and MinContact are Config's durations.
	Interval, RetryBase, MinContact time.Duration
	// PowerInterval, when positive and Custody is watched, is the period of
	// the power-only read of a server whose custody names an allocation.
	PowerInterval time.Duration
	Now                             func() time.Time

	mu      sync.Mutex
	targets map[types.NamespacedName]*target
	// contacts is the last attempt per endpoint, across Devices.
	contacts            map[string]time.Time
	custodies           map[types.NamespacedName]*ops.DeviceCustody
	// allocated is, by Device, the Device UID a custody that names an
	// allocation records.
	allocated           map[types.NamespacedName]string
	custodyWatchRefused bool
	custodyGetFailed    bool
}

const acceptedRetries = 1

// target is the in-memory attempt schedule of one Device.
type target struct {
	next      time.Time
	failures  int
	version   string
	endpoint  string
	accepted  bool
	refused   bool
	misses    int
	unwritten *attempt
	attempted time.Time
	unread    bool
	// powerAttempted is the last power-only read, and powerRefused is set
	// when the BMC refused its credential: power reads then wait for the
	// next full pass to judge the credential.
	powerAttempted time.Time
	powerRefused   bool
	powerUnwritten *inventory.ObservedPower
}

func (r *Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// credentialsFor lists the credential Secrets naming the Device.
func (r *Reconciler) credentialsFor(ctx context.Context, key types.NamespacedName) ([]corev1.Secret, error) {
	var list corev1.SecretList
	if err := r.Secrets.List(ctx, &list, client.InNamespace(r.Namespace), client.MatchingLabels{CredentialLabel: "true"}); err != nil {
		return nil, err
	}
	var out []corev1.Secret
	for _, s := range list.Items {
		if deviceKey(&s, r.Project) == key.String() {
			out = append(out, s)
		}
	}
	return out, nil
}

func versionSHA256(version string) string {
	sum := sha256.Sum256([]byte(version))
	return hex.EncodeToString(sum[:])
}

func (r *Reconciler) seed(key types.NamespacedName, endpoint, version string, status *inventory.DeviceStatus) {
	if r.targets == nil {
		r.targets, r.contacts = map[types.NamespacedName]*target{}, map[string]time.Time{}
	}
	if r.targets[key] != nil || status.Discovery == nil || status.Discovery.LastCredential == nil {
		return
	}
	last := status.Discovery.LastCredential
	if last.Endpoint != endpoint || last.SecretVersionSHA256 != versionSHA256(version) {
		return
	}
	t := &target{version: version, endpoint: endpoint, accepted: last.Accepted, refused: !last.Accepted}
	if t.refused {
		t.next = last.SentAt.Add(r.Interval)
	}
	r.targets[key] = t
}

// due reports whether the Device's BMC should be contacted now, or else how
// long until it should be. refresh is true when only a finished power
// operation makes it due. Such a read waits for the schedule while the last
// attempt read nothing, so a BMC that stays broken is not read more often.
func (r *Reconciler) due(key types.NamespacedName, endpoint, version string, status *inventory.DeviceStatus, now time.Time, requested, afterPower bool) (contact, refresh bool, wait time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seed(key, endpoint, version, status)
	t := r.targets[key]
	if t != nil && (!requested || t.refused || t.misses > 0) && t.version == version && t.endpoint == endpoint && now.Before(t.next) {
		if !afterPower || t.refused || t.misses > 0 || t.unread {
			return false, false, t.next.Sub(now)
		}
		refresh = true
	}
	if last, ok := r.contacts[endpoint]; ok && now.Before(last.Add(r.MinContact)) {
		return false, false, last.Add(r.MinContact).Sub(now)
	}
	return true, refresh, 0
}

// record schedules the next attempt after one finished. A refresh that did
// not complete leaves the schedule as it was.
func (r *Reconciler) record(key types.NamespacedName, endpoint, version string, a *attempt, requested, refresh bool, now time.Time) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.targets == nil {
		r.targets, r.contacts = map[types.NamespacedName]*target{}, map[string]time.Time{}
	}
	r.contacts[endpoint] = now
	t := r.targets[key]
	if t == nil || t.version != version || t.endpoint != endpoint {
		t = &target{version: version, endpoint: endpoint}
		r.targets[key] = t
	}
	t.unwritten, t.attempted, t.unread = nil, a.at.Time, a.inv == nil
	if a.sent {
		t.powerRefused = false
	}
	if requested {
		t.failures = 0
	}
	switch {
	case a.accepted:
		t.accepted, t.refused, t.misses = true, false, 0
	case a.rejected:
		t.accepted, t.refused, t.misses = false, true, 0
	case a.stuck:
	case a.sent && t.accepted && t.misses < acceptedRetries:
		t.misses++
	case a.sent:
		t.accepted, t.refused, t.misses = false, true, 0
	}
	if a.sent {
		a.credential = &inventory.CredentialAttempt{SentAt: a.at, Endpoint: endpoint, SecretVersionSHA256: versionSHA256(version), Accepted: t.accepted && t.misses == 0}
	}
	wait := r.Interval
	if a.uncertain && !(a.sent && t.refused) {
		if refresh {
			return t.next.Sub(now)
		}
		t.failures++
		wait = r.RetryBase << min(t.failures-1, 20)
		if wait <= 0 || wait > r.Interval {
			wait = r.Interval
		}
	} else {
		t.failures = 0
	}
	t.next = now.Add(wait)
	return wait
}

func (r *Reconciler) unwritten(key types.NamespacedName, endpoint, version string) *attempt {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t := r.targets[key]; t != nil && t.version == version && t.endpoint == endpoint {
		return t.unwritten
	}
	return nil
}

func (r *Reconciler) retain(key types.NamespacedName, a *attempt) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t := r.targets[key]; t != nil {
		t.unwritten = a
	}
}

func (r *Reconciler) forget(key types.NamespacedName) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.targets, key)
}

func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	var device inventory.Device
	if err := r.Devices.Get(ctx, req.NamespacedName, &device); err != nil {
		if apierrors.IsNotFound(err) {
			r.forget(req.NamespacedName)
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, err
	}
	if device.Spec.BMC == nil || !device.DeletionTimestamp.IsZero() {
		r.forget(req.NamespacedName)
		return reconcile.Result{}, nil
	}
	secrets, err := r.credentialsFor(ctx, req.NamespacedName)
	if err != nil {
		return reconcile.Result{}, err
	}
	cred, found, credErr := selectCredential(secrets)
	if !found {
		r.forget(req.NamespacedName)
		return reconcile.Result{}, nil
	}
	now := r.now()
	endpoint := device.Spec.BMC.Endpoint
	status := &device.DeepCopyObject().(*inventory.Device).Status
	requested, err := r.refreshRequested(ctx, &device)
	if err != nil {
		return reconcile.Result{}, err
	}
	afterPower, recheck := r.powerRefresh(ctx, &device, now)
	contactNow, refresh, wait := r.due(req.NamespacedName, endpoint, cred.Version, &device.Status, now, requested, afterPower)
	observed := r.unwritten(req.NamespacedName, endpoint, cred.Version)
	// A BMC read can take as long as its request timeouts. When this pass
	// carries conditions to the new generation, it writes them first and
	// reads the BMC on the next pass, so readers that compare generations,
	// such as the staff portal, see an address edit within seconds.
	deferred := carry(status, &device) && contactNow
	if deferred {
		contactNow, wait = false, time.Millisecond
	}
	if contactNow {
		a := contact(ctx, r.BMC, endpoint, cred, credErr, now)
		wait = r.record(req.NamespacedName, endpoint, cred.Version, &a, requested, refresh, now)
		observed = &a
	}
	if observed != nil {
		apply(status, *observed, device.Generation)
	}
	if !contactNow && !deferred {
		read, powerWait := r.powerRead(ctx, &device, cred, credErr, now)
		if read != nil {
			status.Discovery.Power = read
		}
		if powerWait > 0 && (wait <= 0 || powerWait < wait) {
			wait = powerWait
		}
	}
	var all inventory.DeviceList
	if err := r.Devices.List(ctx, &all); err != nil {
		return reconcile.Result{}, err
	}
	derive(status, &device, sharingKey(&device, status, all.Items), metav1.NewTime(now.UTC().Truncate(time.Second)))
	observeSpec(status, &device)
	if !sameStatus(&device.Status, status) {
		patch := client.MergeFromWithOptions(device.DeepCopyObject().(*inventory.Device), client.MergeFromWithOptimisticLock{})
		device.Status = *status
		if err := r.Devices.Status().Patch(ctx, &device, patch); err != nil {
			r.retain(req.NamespacedName, observed)
			r.retainPower(req.NamespacedName, status.Discovery)
			return reconcile.Result{}, err
		}
	}
	r.retain(req.NamespacedName, nil)
	r.retainPower(req.NamespacedName, nil)
	if recheck > 0 && recheck < wait {
		wait = recheck
	}
	return reconcile.Result{RequeueAfter: wait}, nil
}

func sameStatus(a, b *inventory.DeviceStatus) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}
