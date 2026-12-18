package redfish

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"
)

// ErrOutsideNetworks means a BMC endpoint is outside the management networks
// its caller is limited to, so nothing connected to it.
var ErrOutsideNetworks = errors.New("redfish: the BMC endpoint is outside the configured management networks")

// Networks are the management networks BMCs live in.
type Networks []netip.Prefix

// ParseNetworks reads a comma-separated list of management networks in CIDR
// form, such as "192.0.2.0/24,198.51.100.0/25". Each must be an IPv4 network
// written with its host bits zero, and none may span every address.
func ParseNetworks(value string) (Networks, error) {
	var networks Networks
	for _, field := range strings.Split(value, ",") {
		field = strings.TrimSpace(field)
		if field == "" {
			continue
		}
		network, err := netip.ParsePrefix(field)
		if err != nil || !network.Addr().Is4() || network != network.Masked() || network.Bits() == 0 {
			return nil, fmt.Errorf("%q is not an IPv4 network in CIDR form, such as 192.0.2.0/24", field)
		}
		networks = append(networks, network)
	}
	return networks, nil
}

// Contains reports whether endpoint is inside one of the networks. An
// endpoint ParseEndpoint refuses is in none. An accepted one holds an IPv4
// address, never a name, and a Client sends to no other host, so the address
// checked here is the address dialled.
func (n Networks) Contains(endpoint string) bool {
	canonical, err := ParseEndpoint(endpoint)
	if err != nil {
		return false
	}
	u, err := url.Parse(canonical)
	if err != nil {
		return false
	}
	address, err := netip.ParseAddr(u.Hostname())
	return err == nil && slices.ContainsFunc(n, func(network netip.Prefix) bool { return network.Contains(address) })
}
