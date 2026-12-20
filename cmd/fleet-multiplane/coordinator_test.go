package main

import (
	"testing"
	"time"
)

func env(value string) func(string) string {
	return func(name string) string {
		if name == labOverridesEnv {
			return value
		}
		return ""
	}
}

func TestCoordinatorRefusesTimingOverridesOutsideALabRun(t *testing.T) {
	for name, overrides := range map[string][2]time.Duration{
		"deadline": {time.Minute, 0},
		"margin":   {0, time.Second},
		"both":     {time.Minute, time.Second},
	} {
		for _, value := range []string{"", "1", "true"} {
			if _, err := coordinatorOptions(env(value), overrides[0], overrides[1]); err == nil {
				t.Errorf("%s override accepted with %s=%q", name, labOverridesEnv, value)
			}
		}
	}
}

func TestCoordinatorTakesTimingOverridesInALabRun(t *testing.T) {
	options, err := coordinatorOptions(env(labOverridesValue), 5*time.Minute, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if options.InstallationDeadline != 5*time.Minute || options.SkewMargin != 30*time.Second {
		t.Fatalf("options = %+v", options)
	}
}

func TestCoordinatorWithoutOverridesNeedsNoLabRun(t *testing.T) {
	options, err := coordinatorOptions(env(""), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if options.InstallationDeadline != 0 || options.SkewMargin != 0 {
		t.Fatalf("options = %+v", options)
	}
}

func TestCoordinatorRefusesNegativeOverrides(t *testing.T) {
	if _, err := coordinatorOptions(env(labOverridesValue), -time.Minute, 0); err == nil {
		t.Error("negative deadline accepted")
	}
	if _, err := coordinatorOptions(env(labOverridesValue), 0, -time.Second); err == nil {
		t.Error("negative margin accepted")
	}
}
