package hardwaretelemetrydiscovery

import (
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

func (credential Credential) CollectionEndpoint(device Device) string {
	if credential.Route != "" {
		return credential.Route
	}
	return device.Endpoint
}

func CollectionOrigin(endpoint string) (string, bool) {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Opaque != "" || parsed.Path != "" || parsed.RawPath != "" || parsed.RawQuery != "" || parsed.ForceQuery || strings.ContainsAny(endpoint, "#%\\") {
		return "", false
	}
	host := parsed.Hostname()
	if host == "" {
		return "", false
	}
	if address, err := netip.ParseAddr(host); err == nil {
		if address.Zone() != "" || (address.Is4() && strings.ContainsAny(parsed.Host, "[]")) {
			return "", false
		}
		host = address.Unmap().String()
	} else {
		if strings.ContainsAny(parsed.Host, "[]") || len(host) > 253 {
			return "", false
		}
		host = strings.ToLower(strings.TrimSuffix(host, "."))
		for _, label := range strings.Split(host, ".") {
			if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
				return "", false
			}
			for _, char := range label {
				if !(char >= 'a' && char <= 'z' || char >= '0' && char <= '9' || char == '-') {
					return "", false
				}
			}
		}
	}
	port := parsed.Port()
	if port == "" {
		if strings.HasSuffix(parsed.Host, ":") {
			return "", false
		}
		port = "443"
	}
	number, err := strconv.Atoi(port)
	if err != nil || number < 1 || number > 65535 {
		return "", false
	}
	if strings.Contains(parsed.Hostname(), ":") && !strings.HasPrefix(parsed.Host, "[") {
		return "", false
	}
	return net.JoinHostPort(host, strconv.Itoa(number)), true
}
