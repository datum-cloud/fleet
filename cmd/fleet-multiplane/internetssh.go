package main

import "errors"

const internetSSHEnv = "FLEET_INTERNET_SSH"

// internetSSH reads whether staff tested SSH from the internet to the site's
// servers. The site only passes the statement on; it tests nothing.
func internetSSH(getenv func(string) string) (bool, error) {
	switch getenv(internetSSHEnv) {
	case "":
		return false, nil
	case "Tested":
		return true, nil
	}
	return false, errors.New(internetSSHEnv + " must be Tested or empty")
}
