//go:build !linux

package guestbootstrap

func DiscoverAndStage() (string, error) { return "", errInvalid }
