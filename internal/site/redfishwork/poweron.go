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
	powerOnBusy  = 2 * time.Minute
	resetOn      = "On"
	answeredBusy = " answered busy"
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

func notResent(err error) error {
	why := "the server could not be checked"
	var cause *site.Cause
	if errors.As(err, &cause) {
		why = cause.Message
	}
	return &site.Cause{Message: "the BMC answered it with HTTP 503 and it was not sent again: " + why, Err: err}
}

func sendPowerOn(ctx context.Context, work *site.Work, now func() time.Time, poll time.Duration, onBusy func() error, check func(context.Context) (powerOnCheck, error)) (began bool, err error) {
	connection := conn(work)
	until := now().Add(powerOnBusy)
	send := func() error {
		if superseded(work) {
			return &site.Cause{Message: "it was not sent: a newer operation holds the Device"}
		}
		return connection.Reset(ctx, resetOn)
	}
	refused := send()
	if bmcBusy(refused) && onBusy != nil {
		if err := onBusy(); err != nil {
			return false, notResent(err)
		}
	}
	for bmcBusy(refused) {
		if err := sleep(ctx, poll); err != nil {
			return false, err
		}
		next, err := check(ctx)
		expired := !now().Before(until)
		switch {
		case err != nil:
			return false, notResent(err)
		case next == powerOnBegan:
			return true, nil
		case expired && next == powerOnWait:
			return false, notResent(&site.Cause{Message: "the server was not shown to start or to be ready for another", Err: refused})
		case expired:
			return false, &site.Cause{Message: "the BMC kept answering it with HTTP 503", Err: refused}
		case next == powerOnResend:
			refused = send()
		}
	}
	return false, refused
}
