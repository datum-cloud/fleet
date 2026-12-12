package uuidcompletion

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/registration"
)

const (
	FieldManager = "fleet-uuid-completer"
	HourlyLimit  = 4

	limitWindow    = time.Hour
	requestTimeout = 30 * time.Second
	settleTime     = time.Minute
	backoffBase    = 30 * time.Second
	backoffMax     = 15 * time.Minute
	clockTolerance = time.Minute
)

type Completer struct {
	Client client.Client
	Settle time.Duration
	Now    func() time.Time

	mu         sync.Mutex
	quietUntil time.Time
	nextSlot   time.Time
	completed  map[types.UID]time.Time
	failures   map[types.NamespacedName]failure
	notices    map[types.NamespacedName]notice
}

type notice struct {
	uid    types.UID
	reason string
}

type failure struct {
	uid   types.UID
	delay time.Duration
	until time.Time
}

func NewCompleter(direct client.Client) *Completer {
	return &Completer{Client: direct, Settle: settleTime, Now: time.Now, completed: map[types.UID]time.Time{}, failures: map[types.NamespacedName]failure{}, notices: map[types.NamespacedName]notice{}}
}

func (c *Completer) Reconcile(ctx context.Context, request ctrl.Request) (ctrl.Result, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	now := c.Now()
	if c.quietUntil.IsZero() {
		c.quietUntil = now.Add(c.Settle)
	}
	if now.Before(c.quietUntil) {
		return ctrl.Result{RequeueAfter: c.quietUntil.Sub(now)}, nil
	}
	var device inventory.Device
	if err := c.Client.Get(ctx, request.NamespacedName, &device); err != nil {
		if apierrors.IsNotFound(err) {
			c.forget(request.NamespacedName)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if device.Spec.Identity.SystemUUID != "" {
		c.forget(request.NamespacedName)
		return ctrl.Result{}, nil
	}
	if last, ok := c.failures[request.NamespacedName]; ok && last.uid == device.UID && now.Before(last.until) {
		return ctrl.Result{RequeueAfter: last.until.Sub(now)}, nil
	}
	uuid, err := registration.ObservedCompletionUUID(&device, now)
	if err != nil {
		refusals.WithLabelValues(refusedEvidence).Inc()
		c.reportEvidence(ctx, request.NamespacedName, &device)
		return ctrl.Result{RequeueAfter: untilObserved(&device, now)}, nil
	}
	wait, err := c.untilSlot(ctx, now)
	if err != nil {
		return ctrl.Result{}, err
	}
	if wait > 0 {
		refusals.WithLabelValues(refusedRateLimit).Inc()
		log.FromContext(ctx).Info("hourly system UUID limit reached", "retryAfter", wait.String())
		return ctrl.Result{RequeueAfter: wait}, nil
	}
	return c.complete(ctx, request.NamespacedName, &device, uuid)
}

func (c *Completer) complete(ctx context.Context, key types.NamespacedName, device *inventory.Device, uuid string) (ctrl.Result, error) {
	body, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"resourceVersion": device.ResourceVersion},
		"spec":     map[string]any{"identity": map[string]any{"systemUUID": uuid}},
	})
	if err != nil {
		return ctrl.Result{}, err
	}
	uid := device.UID
	err = c.Client.Patch(ctx, device, client.RawPatch(types.MergePatchType, body), client.FieldOwner(FieldManager))
	now := c.Now()
	if err == nil {
		c.completed[uid] = now
		c.forget(key)
		completions.Inc()
		log.FromContext(ctx).Info("completed the system UUID from discovery")
		return ctrl.Result{}, nil
	}
	reason := refusalReason(err)
	refusals.WithLabelValues(reason).Inc()
	if reason == refusedUncertain {
		c.quietUntil = now.Add(c.Settle)
	}
	delay := backoffBase
	if last, ok := c.failures[key]; ok && last.uid == uid {
		delay = min(last.delay*2, backoffMax)
	}
	c.failures[key] = failure{uid: uid, delay: delay, until: now.Add(delay)}
	log.FromContext(ctx).Info("system UUID not completed", "reason", reason, "retryAfter", delay.String(), "error", err.Error())
	return ctrl.Result{RequeueAfter: delay}, nil
}

func refusalReason(err error) string {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return refusedUncertain
	}
	code := status.Status().Code
	switch {
	case code < http.StatusBadRequest || code >= http.StatusInternalServerError || code == http.StatusRequestTimeout:
		return refusedUncertain
	case code == http.StatusConflict:
		return refusedConflict
	case strings.Contains(err.Error(), registration.SharedIdentity):
		return refusedDuplicate
	}
	return refusedDenied
}

func untilObserved(device *inventory.Device, now time.Time) time.Duration {
	if discovery := device.Status.Discovery; discovery != nil && discovery.Inventory != nil {
		if ahead := discovery.Inventory.ObservedAt.Sub(now); ahead > 0 && ahead <= backoffMax {
			return ahead + time.Second
		}
	}
	return 0
}

func (c *Completer) untilSlot(ctx context.Context, now time.Time) (time.Duration, error) {
	if now.Before(c.nextSlot) {
		return c.nextSlot.Sub(now), nil
	}
	var devices inventory.DeviceList
	if err := c.Client.List(ctx, &devices, client.InNamespace(registration.InventoryNamespace)); err != nil {
		return 0, err
	}
	used := map[types.UID]time.Time{}
	for uid, at := range c.completed {
		if now.Sub(at) >= limitWindow {
			delete(c.completed, uid)
			continue
		}
		used[uid] = at
	}
	for index := range devices.Items {
		device := &devices.Items[index]
		if at, ok := completedAt(device, now); ok && at.After(used[device.UID]) {
			used[device.UID] = at
		}
	}
	if len(used) < HourlyLimit {
		return 0, nil
	}
	times := make([]time.Time, 0, len(used))
	for _, at := range used {
		times = append(times, at)
	}
	slices.SortFunc(times, time.Time.Compare)
	c.nextSlot = times[len(times)-HourlyLimit].Add(limitWindow)
	return c.nextSlot.Sub(now), nil
}

func completedAt(device *inventory.Device, now time.Time) (time.Time, bool) {
	if device.Spec.Identity.SystemUUID == "" {
		return time.Time{}, false
	}
	for _, entry := range device.ManagedFields {
		if entry.Manager != FieldManager || entry.Operation != metav1.ManagedFieldsOperationUpdate || entry.Subresource != "" || entry.Time == nil || !ownsUUID(entry.FieldsV1) {
			continue
		}
		if at := entry.Time.Add(time.Second); entry.Time.Sub(now) <= clockTolerance && now.Sub(at) < limitWindow {
			return at, true
		}
	}
	return time.Time{}, false
}

func ownsUUID(fields *metav1.FieldsV1) bool {
	if fields == nil {
		return false
	}
	var owned struct {
		Spec struct {
			Identity map[string]json.RawMessage `json:"f:identity"`
		} `json:"f:spec"`
	}
	if json.Unmarshal(fields.GetRawBytes(), &owned) != nil {
		return false
	}
	_, ok := owned.Spec.Identity["f:systemUUID"]
	return ok
}

func discoveryHealthy(device *inventory.Device) bool {
	for _, kind := range []string{inventory.ConditionAuthenticated, inventory.ConditionDiscovered, inventory.ConditionIdentityMatched, inventory.ConditionPublicKeyUnique} {
		if !meta.IsStatusConditionTrue(device.Status.Conditions, kind) {
			return false
		}
	}
	return true
}

func (c *Completer) reportEvidence(ctx context.Context, key types.NamespacedName, device *inventory.Device) {
	if !discoveryHealthy(device) || device.Status.Discovery == nil || device.Status.Discovery.Inventory == nil {
		delete(c.notices, key)
		return
	}
	_, err := registration.ObservedCompletionUUID(device, device.Status.Discovery.Inventory.ObservedAt.Time)
	if err == nil {
		delete(c.notices, key)
		return
	}
	current := notice{uid: device.UID, reason: err.Error()}
	if c.notices[key] != current {
		c.notices[key] = current
		log.FromContext(ctx).Info("discovery reports a healthy read but the system UUID cannot be completed", "reason", current.reason)
	}
}

func (c *Completer) forget(key types.NamespacedName) {
	delete(c.failures, key)
	delete(c.notices, key)
}
