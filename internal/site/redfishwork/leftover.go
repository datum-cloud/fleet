package redfishwork

import (
	"context"
	"encoding/json"
	"strings"

	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
)

const clearLeftoverSuffix = "-clear-leftover"

const pendingOverride = "another boot override or HTTP boot URI is pending, and Fleet cannot show that it is its own, so it was left in place. " +
	"If nobody needs it, set BootSourceOverrideEnabled to Disabled, BootSourceOverrideTarget to None and HttpBootUri to null or an empty string on the BMC, then try again"

type leftoverPayload struct {
	URI   string             `json:"uri"`
	Style redfish.ClearStyle `json:"style"`
}

func (k HTTPSInstall) leftover(b redfish.BootSettings) bool {
	_, windowURL := bootURISecret(b.URI, k.BootURL)
	return b.URIState == redfish.URIValue && windowURL && ownedOverride(b)
}

func (k HTTPSInstall) leftoverURI(stored string) string {
	secret, _ := bootURISecret(stored, k.BootURL)
	if secret == "" {
		return ""
	}
	return strings.Replace(stored, secret, "redacted", 1)
}

// clearLeftover clears, as the journaled step name, an HTTP boot override
// and URI an earlier Fleet run left: a URI of this endpoint's window loader
// route under an override that is Fleet's own. A server whose BMC hides
// HttpBootUri while it is off is checked again once it is on.
func (k HTTPSInstall) clearLeftover(ctx context.Context, work *site.Work, name string) error {
	connection := conn(work)
	_, journaled, err := journalEntry(work, name)
	if err != nil {
		return err
	}
	var payload leftoverPayload
	if !journaled {
		settings, err := connection.BMC.BootSettings(ctx, connection.System)
		if err != nil {
			return &site.Cause{Message: "the boot settings could not be read", Err: err}
		}
		if !k.leftover(settings) {
			return nil
		}
		payload = leftoverPayload{URI: k.leftoverURI(settings.URI), Style: redfish.HTTPBootURIClearStyle(settings.Manufacturer, settings.Model)}
	}
	err = work.Step(ctx, site.Step{Name: name, Payload: payload, Idempotent: true,
		Send: func(ctx context.Context) error {
			settings, err := connection.BMC.BootSettings(ctx, connection.System)
			switch {
			case err != nil:
				return err
			case redfish.Cleared(settings):
				return nil
			}
			return connection.BMC.ClearHTTPBoot(ctx, connection.System, redfish.HTTPBootURIClearStyle(settings.Manufacturer, settings.Model), k.leftover)
		},
		Observe: func(ctx context.Context, _ json.RawMessage) (bool, error) {
			settings, err := connection.BMC.BootSettings(ctx, connection.System)
			return err == nil && redfish.Cleared(settings), err
		}})
	if err != nil {
		return &site.Cause{Message: "the server holds an HTTP boot override and URI an earlier Fleet run left, and they could not be cleared; nothing else was sent to the server", Err: err}
	}
	return nil
}

func (k HTTPSInstall) leftoverNote(work *site.Work) string {
	at, cleared := work.JournaledAt(k.as().record + clearLeftoverSuffix)
	if !cleared {
		at, cleared = work.JournaledAt(k.as().record + clearLeftoverSuffix + armOnSuffix)
	}
	if !cleared {
		return ""
	}
	return "before the " + k.as().noun + " began, Fleet cleared an HTTP boot override and URI an earlier Fleet run had left on the server, at " + at.UTC().Format("2006-01-02T15:04:05Z")
}
