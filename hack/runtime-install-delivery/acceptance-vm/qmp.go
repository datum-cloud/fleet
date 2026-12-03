package acceptancevm

import (
	"encoding/json"
	"errors"

	"go.datum.net/fleet/internal/guestinstall"
)

type PowerEvent string

const (
	PowerUnknown       PowerEvent = "unknown"
	PowerGuestShutdown PowerEvent = "guest-shutdown"
	PowerGuestReset    PowerEvent = "guest-reset"
	PowerHostShutdown  PowerEvent = "host-shutdown"
)

func ParsePowerEvent(raw []byte) (PowerEvent, error) {
	if len(raw) > 64<<10 {
		return PowerUnknown, errors.New("QMP event exceeds limit")
	}
	var message struct {
		Event     string          `json:"event"`
		Data      json.RawMessage `json:"data"`
		Timestamp json.RawMessage `json:"timestamp"`
	}
	if err := guestinstall.Decode(raw, &message); err != nil {
		return PowerUnknown, errors.New("invalid QMP event")
	}
	if message.Event != "SHUTDOWN" && message.Event != "RESET" {
		return PowerUnknown, nil
	}
	var data struct {
		Guest  *bool  `json:"guest"`
		Reason string `json:"reason"`
	}
	if guestinstall.Decode(message.Data, &data) != nil || data.Guest == nil || data.Reason == "" {
		return PowerUnknown, errors.New("QMP power event lacks guest/reason evidence")
	}
	if !*data.Guest {
		if message.Event == "SHUTDOWN" && (data.Reason == "host-qmp-quit" || data.Reason == "host-signal" || data.Reason == "host-ui") {
			return PowerHostShutdown, nil
		}
		return PowerUnknown, nil
	}
	if message.Event == "SHUTDOWN" && data.Reason == "guest-shutdown" {
		return PowerGuestShutdown, nil
	}
	if data.Reason == "guest-reset" {
		return PowerGuestReset, nil
	}
	return PowerUnknown, nil
}
