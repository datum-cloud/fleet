package redfishwork

import (
	"context"
	"time"

	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
)

// powerWatch reads a server's power while the worker waits for an image that
// reports its own progress to the boot endpoint. Some BMC firmware stops
// serving the System after a fixed number of reads since the BMC last
// restarted, about 780 on one AMI MegaRAC build, and a read at each poll of the
// endpoint spends that within an hour. A server that last read On is read again
// only after every has passed.
type powerWatch struct {
	connection *site.RedfishConnection
	now        func() time.Time
	every      time.Duration
	power      redfish.Power
	at         time.Time
}

func (k HTTPSInstall) watchPower(work *site.Work) *powerWatch {
	return &powerWatch{connection: conn(work), now: k.now, every: k.powerPoll()}
}

// read returns the server's power. It reads the BMC at once when due is set,
// when the last read failed, and when it found any state but On, so a wait for
// Off and the grace of a server that went off are measured on fresh reads.
func (w *powerWatch) read(ctx context.Context, due bool) (redfish.Power, error) {
	if !due && w.power.State == "On" && w.now().Sub(w.at) < w.every {
		return w.power, nil
	}
	at := w.now()
	power, err := w.connection.Observe(ctx)
	if err != nil {
		w.power = redfish.Power{}
		return redfish.Power{}, err
	}
	w.power, w.at = power, at
	return power, nil
}
