package main

import "errors"

const deviceWipeEnv = "FLEET_DEVICE_WIPE"

func deviceWipes(getenv func(string) string) (bool, error) {
	switch getenv(deviceWipeEnv) {
	case "", "Disabled":
		return false, nil
	case "Enabled":
		return true, nil
	}
	return false, errors.New(deviceWipeEnv + " must be Enabled or Disabled")
}
