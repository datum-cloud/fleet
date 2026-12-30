package staging

import (
	"context"
	"fmt"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	"go.datum.net/fleet/internal/manager"
)

// resultHold is how long a result's status waits for its Event. A lost Event
// loses one History entry, never the result.
const resultHold = 2 * time.Minute

// recordResult writes a result Event before the status write that records
// the result. While the Event cannot be written it returns an error, so the
// caller requeues and holds the status, for up to resultHold from the first
// failure this manager saw. After that it logs the loss and returns nil, so
// the status goes on without the Event.
func (h Handler) recordResult(ctx context.Context, event manager.ResultEvent) error {
	name := event.Name()
	err := manager.RecordResult(ctx, h.Live, h.Public, event)
	if err == nil {
		if h.resultHolds != nil {
			h.resultHolds.Delete(name)
		}
		return nil
	}
	now := time.Now()
	if h.Now != nil {
		now = h.Now()
	}
	if h.resultHolds != nil {
		first, _ := h.resultHolds.LoadOrStore(name, now)
		if now.Sub(first.(time.Time)) < resultHold {
			return fmt.Errorf("the %s Event of Machine %s/%s is not recorded yet: %w", event.Reason, event.Namespace, event.Machine, err)
		}
		h.resultHolds.Delete(name)
	}
	log.FromContext(ctx).Info("the result Event could not be recorded; the result is written without it",
		"namespace", event.Namespace, "machine", event.Machine, "reason", event.Reason, "event", name, "error", err.Error())
	return nil
}
