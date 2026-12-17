package manager

import (
	"time"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// PowerExpiry announces a Device whose power reading became too old to
// report. Nothing writes an object then: discovery may have stopped. The
// coordinator's loop already reads every Device and its custody on each pass,
// so it checks their age, and each reading wakes the consumers' Machines at
// most once.
type PowerExpiry struct {
	// MaxAge and Now are the power projector's.
	MaxAge time.Duration
	Now    func() time.Time

	events    chan event.TypedGenericEvent[client.Object]
	announced map[types.UID]time.Time
}

const powerExpiryBuffer = 256

func NewPowerExpiry() *PowerExpiry {
	return &PowerExpiry{events: make(chan event.TypedGenericEvent[client.Object], powerExpiryBuffer), announced: map[types.UID]time.Time{}}
}

// Expire checks one pass's Devices. It never blocks the loop: an announcement
// that finds the buffer full is made on a later pass.
func (p *PowerExpiry) Expire(devices []inventory.Device, custodies []ops.DeviceCustody) {
	states := make(map[client.ObjectKey]*ops.DeviceCustody, len(custodies))
	for index := range custodies {
		states[client.ObjectKeyFromObject(&custodies[index])] = &custodies[index]
	}
	clock := powerClock{now: p.Now, maxAge: p.MaxAge}
	announced := make(map[types.UID]time.Time, len(p.announced))
	for index := range devices {
		device := &devices[index]
		state := states[client.ObjectKeyFromObject(device)]
		if state == nil {
			continue
		}
		read, at := custody.PowerReading(device, state)
		if read == "" || clock.current(at.Time) {
			continue
		}
		if last, ok := p.announced[device.UID]; ok && last.Equal(at.Time) {
			announced[device.UID] = last
			continue
		}
		select {
		case p.events <- event.TypedGenericEvent[client.Object]{Object: device.DeepCopyObject().(*inventory.Device)}:
			announced[device.UID] = at.Time
		default:
		}
	}
	p.announced = announced
}
