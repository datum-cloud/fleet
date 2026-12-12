package redfishwork

import (
	"context"
	"errors"
	"net/http"
	"time"

	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
)

const (
	powerOnBusy   = 2 * time.Minute
	resetOn       = "On"
	answeredBusy  = " answered busy"
	neverAccepted = " never accepted"
)

type powerOnCheck int

const (
	powerOnWait powerOnCheck = iota
	powerOnResend
	powerOnBegan
)

func bmcBusy(err error) bool {
	var status redfish.Status
	return errors.As(err, &status) && status.Code == http.StatusServiceUnavailable
}

var errPowerOnRefused = errors.New("every power on was refused with HTTP 503")

func notResent(err error) error {
	why := "the server could not be checked"
	var cause *site.Cause
	if errors.As(err, &cause) {
		why = cause.Message
	}
	return &site.Cause{Message: "the BMC answered it with HTTP 503 and it was not sent again: " + why, Err: errors.Join(errPowerOnRefused, err)}
}

func sendPowerOn(ctx context.Context, work *site.Work, now func() time.Time, poll time.Duration, check func(context.Context) (powerOnCheck, error)) (began bool, err error) {
	connection := conn(work)
	until := now().Add(powerOnBusy)
	send := func() error {
		if superseded(work) {
			return &site.Cause{Message: "it was not sent: a newer operation holds the Device"}
		}
		return connection.Reset(ctx, resetOn)
	}
	refused := send()
	for bmcBusy(refused) {
		if err := sleep(ctx, poll); err != nil {
			return false, err
		}
		next, err := check(ctx)
		switch {
		case err != nil:
			return false, notResent(err)
		case next == powerOnBegan:
			return true, nil
		case !now().Before(until):
			return false, &site.Cause{Message: "the BMC kept answering it with HTTP 503", Err: errors.Join(errPowerOnRefused, refused)}
		case next == powerOnResend:
			refused = send()
		}
	}
	return false, refused
}
