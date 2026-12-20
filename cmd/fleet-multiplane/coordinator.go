package main

import (
	"errors"
	"time"

	"go.datum.net/fleet/internal/multiplane"
)

const labOverridesEnv = "FLEET_LAB_COORDINATOR_OVERRIDES"

const labOverridesValue = "lab-run"

func coordinatorOptions(getenv func(string) string, installationDeadline, skewMargin time.Duration) (multiplane.CoordinatorOptions, error) {
	if installationDeadline < 0 || skewMargin < 0 {
		return multiplane.CoordinatorOptions{}, errors.New("--installation-deadline and --skew-margin must not be negative")
	}
	if (installationDeadline != 0 || skewMargin != 0) && getenv(labOverridesEnv) != labOverridesValue {
		return multiplane.CoordinatorOptions{}, errors.New("--installation-deadline and --skew-margin are for lab runs and need " + labOverridesEnv + "=" + labOverridesValue)
	}
	return multiplane.CoordinatorOptions{InstallationDeadline: installationDeadline, SkewMargin: skewMargin}, nil
}
