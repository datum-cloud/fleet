package guestproof

import (
	"errors"
	"strings"
)

func observeOS(observer Observer) (string, string, error) {
	raw, err := read(observer, "/etc/os-release")
	if err != nil || len(raw) > 16384 {
		return "", "", errors.New("OS identity unavailable or exceeds bound")
	}
	values := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return "", "", errors.New("invalid OS identity")
		}
		if key != "ID" && key != "VERSION_ID" {
			continue
		}
		if _, exists := values[key]; exists || len(value) > 64 {
			return "", "", errors.New("ambiguous OS identity")
		}
		if len(value) >= 2 && ((value[0] == '"' && value[len(value)-1] == '"') || (value[0] == '\'' && value[len(value)-1] == '\'')) {
			value = value[1 : len(value)-1]
		}
		values[key] = value
	}
	if values["ID"] != "debian" || values["VERSION_ID"] != "12" {
		return "", "", errors.New("OS identity does not match evidence profile")
	}
	return values["ID"], values["VERSION_ID"], nil
}
