package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// preflight is a person's record of the read-only checks taken before an
// HTTPS boot diagnostic, written as JSON. Every field is required and every
// check must pass, or no commissioning is printed.
type preflight struct {
	DeviceUID  string          `json:"deviceUID"`
	RecordedBy string          `json:"recordedBy"`
	RecordedAt time.Time       `json:"recordedAt"`
	Checks     preflightChecks `json:"checks"`
}

type preflightChecks struct {
	SecureBoot             *string   `json:"secureBoot"`
	HTTPBootAttribute      *string   `json:"httpBootAttribute"`
	PendingBIOSSettings    *int      `json:"pendingBIOSSettings"`
	BMCClockOffsetSeconds  *int      `json:"bmcClockOffsetSeconds"`
	HostClockOffsetSeconds *int      `json:"hostClockOffsetSeconds"`
	BootOverrideEnabled    *string   `json:"bootOverrideEnabled"`
	HTTPBootURI            *string   `json:"httpBootURI"`
	BootOrder              *[]string `json:"bootOrder"`
	BootNext               *string   `json:"bootNext"`
	HostOS                 *string   `json:"hostOS"`
}

// preflightWindow is how old a record may be when the request is printed.
const preflightWindow = 2 * time.Hour

// checkPreflight refuses a record that is not for this Device, is stale,
// misses a check or records one that fails.
func checkPreflight(data []byte, deviceUID string, now time.Time) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var record preflight
	if err := decoder.Decode(&record); err != nil {
		return fmt.Errorf("the preflight record does not parse: %w", err)
	}
	if decoder.More() {
		return errors.New("the preflight record holds more than one JSON value")
	}
	switch {
	case record.DeviceUID != deviceUID:
		return errors.New("the preflight record is for another Device")
	case record.RecordedBy == "":
		return errors.New("the preflight record names no person")
	case record.RecordedAt.IsZero() || record.RecordedAt.After(now.Add(time.Minute)):
		return errors.New("the preflight record has no time, or a time in the future")
	case now.Sub(record.RecordedAt) > preflightWindow:
		return fmt.Errorf("the preflight record is older than %s; take the checks again", preflightWindow)
	}
	c := record.Checks
	if c.SecureBoot == nil || c.HTTPBootAttribute == nil || c.PendingBIOSSettings == nil || c.BMCClockOffsetSeconds == nil || c.HostClockOffsetSeconds == nil ||
		c.BootOverrideEnabled == nil || c.HTTPBootURI == nil || c.BootOrder == nil || c.BootNext == nil || c.HostOS == nil {
		return errors.New("the preflight record misses a check: record every Before check in the preflight table")
	}
	switch {
	case *c.SecureBoot != "Disabled":
		return errors.New("preflight: Secure Boot is not Disabled")
	case *c.HTTPBootAttribute != "Enabled":
		return errors.New("preflight: the BIOS HTTP boot attribute is not Enabled")
	case *c.PendingBIOSSettings != 0:
		return errors.New("preflight: BIOS settings are pending")
	case abs(*c.BMCClockOffsetSeconds) > 60 || abs(*c.HostClockOffsetSeconds) > 60:
		return errors.New("preflight: the BMC or host clock is more than a minute from UTC")
	case *c.BootOverrideEnabled != "Disabled":
		return errors.New("preflight: a boot override is pending")
	case *c.HTTPBootURI != "Empty" && *c.HTTPBootURI != "Null" && *c.HTTPBootURI != "Absent":
		return errors.New("preflight: an HTTP boot URI is set")
	case len(*c.BootOrder) == 0:
		return errors.New("preflight: BootOrder is not recorded")
	case *c.HostOS != "Up":
		return errors.New("preflight: the host OS was not observed up")
	}
	return nil
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
