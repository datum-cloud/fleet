package dhcpoverlay

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const Version = 3

type BootFields struct {
	NextServer     string
	ServerHostname string
	BootFileName   string
}

type Overlay struct {
	Scope           string
	SubnetID        uint32
	DeviceUID       string
	OperationUID    string
	Fence           uint64
	AdmissionDigest string
	MAC             string
	IP              string
	ExpiresAt       time.Time
	Boot            BootFields
}

type Request struct {
	Version    int
	Scope      string
	BaseDigest string
	Overlays   []Overlay
}

type Authorization struct {
	Reference  string
	BaseDigest string
	Tuple      Overlay
}

func CanonicalDigest(base []byte) (string, error) {
	_, canonical, err := decode(base)
	if err != nil {
		return "", err
	}
	return digest(canonical), nil
}

func Compose(base []byte, request Request, authorizations []Authorization, now time.Time) ([]byte, error) {
	root, canonical, err := decode(base)
	if err != nil {
		return nil, err
	}
	if request.Version != Version || !identifier(request.Scope) || now.IsZero() {
		return nil, errors.New("DHCP overlay v3 requires an exact scope and supplied time")
	}
	if request.BaseDigest != digest(canonical) {
		return nil, errors.New("canonical base digest mismatch")
	}
	if len(request.Overlays) == 0 {
		return canonical, nil
	}
	dhcp := root["Dhcp4"].(map[string]any)
	if err := safeSettings(dhcp); err != nil {
		return nil, fmt.Errorf("Dhcp4: %w", err)
	}
	for _, key := range []string{"shared-networks", "reservations", "hosts-database", "hosts-databases", "hooks-libraries", "config-control"} {
		if value, exists := dhcp[key]; exists && !emptyArray(value) {
			return nil, fmt.Errorf("unsupported global %s", key)
		}
	}
	subnets, ok := dhcp["subnet4"].([]any)
	if !ok {
		return nil, errors.New("subnet4 must be an array")
	}
	type target struct {
		subnetID    uint32
		subnet      map[string]any
		reservation map[string]any
	}
	byMAC := make(map[string][]target)
	seenSubnet := make(map[uint32]bool)
	for _, value := range subnets {
		subnet, ok := value.(map[string]any)
		if !ok {
			return nil, errors.New("subnet4 entry must be an object")
		}
		var subnetID uint32
		id, ok := subnet["id"].(json.Number)
		if !ok || json.Unmarshal([]byte(id), &subnetID) != nil || subnetID == 0 || seenSubnet[subnetID] {
			return nil, errors.New("subnet IDs must be positive unique integers")
		}
		seenSubnet[subnetID] = true
		reservations, exists := subnet["reservations"]
		if !exists {
			continue
		}
		entries, ok := reservations.([]any)
		if !ok {
			return nil, errors.New("reservations must be an array")
		}
		for _, entry := range entries {
			reservation, ok := entry.(map[string]any)
			if !ok {
				return nil, errors.New("reservation must be an object")
			}
			address, ok := reservation["hw-address"].(string)
			mac, err := net.ParseMAC(address)
			if !ok || err != nil || len(mac) != 6 {
				return nil, errors.New("all reservations must have an unambiguous Ethernet MAC")
			}
			for _, key := range []string{"client-id", "duid", "circuit-id", "flex-id"} {
				if _, exists := reservation[key]; exists {
					return nil, fmt.Errorf("unsupported reservation identifier %s", key)
				}
			}
			byMAC[mac.String()] = append(byMAC[mac.String()], target{subnetID, subnet, reservation})
		}
	}
	seenMAC := make(map[string]bool)
	seenDevice := make(map[string]bool)
	seenOperation := make(map[string]bool)
	for index, overlay := range request.Overlays {
		if err := validate(overlay, request.Scope, now); err != nil {
			return nil, fmt.Errorf("overlay %d: %w", index, err)
		}
		if seenMAC[overlay.MAC] || seenDevice[overlay.DeviceUID] || seenOperation[overlay.OperationUID] {
			return nil, errors.New("duplicate overlay MAC, device or operation")
		}
		seenMAC[overlay.MAC] = true
		seenDevice[overlay.DeviceUID] = true
		seenOperation[overlay.OperationUID] = true
		matches := 0
		for _, authorization := range authorizations {
			if identifier(authorization.Reference) && authorization.BaseDigest == request.BaseDigest && sameTuple(authorization.Tuple, overlay) {
				matches++
			}
		}
		if matches != 1 {
			return nil, errors.New("requires exactly one caller-supplied retained network-owner authorization for the exact tuple and base")
		}
		targets := byMAC[overlay.MAC]
		if len(targets) != 1 || targets[0].subnetID != overlay.SubnetID {
			return nil, errors.New("MAC must uniquely match the authorized subnet reservation")
		}
		selected := targets[0]
		if pools, exists := selected.subnet["pools"]; exists && !emptyArray(pools) {
			return nil, errors.New("pools in the selected subnet are unsupported")
		}
		if selected.reservation["ip-address"] != overlay.IP {
			return nil, errors.New("existing reservation IP differs from authorized IP")
		}
		cidr, _ := selected.subnet["subnet"].(string)
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil || !prefix.Addr().Is4() || !prefix.Contains(netip.MustParseAddr(overlay.IP)) {
			return nil, errors.New("authorized IP is outside the existing IPv4 subnet")
		}
		for _, settings := range []map[string]any{selected.subnet, selected.reservation} {
			if err := safeSettings(settings); err != nil {
				return nil, err
			}
		}
		for key, value := range map[string]string{"next-server": overlay.Boot.NextServer, "server-hostname": overlay.Boot.ServerHostname, "boot-file-name": overlay.Boot.BootFileName} {
			if value != "" {
				selected.reservation[key] = value
			}
		}
	}
	return json.Marshal(root)
}

func validate(overlay Overlay, scope string, now time.Time) error {
	if overlay.Scope != scope || !identifier(overlay.DeviceUID) || !identifier(overlay.OperationUID) || overlay.SubnetID == 0 || overlay.Fence == 0 {
		return errors.New("invalid exact identity or fence")
	}
	if !validDigest(overlay.AdmissionDigest) {
		return errors.New("admission digest must be lowercase sha256:<64 hex digits>")
	}
	mac, err := net.ParseMAC(overlay.MAC)
	if err != nil || len(mac) != 6 || mac.String() != overlay.MAC || mac[0]&1 != 0 || overlay.MAC == "00:00:00:00:00:00" {
		return errors.New("MAC must be canonical nonzero unicast Ethernet")
	}
	if !ipv4(overlay.IP) || overlay.ExpiresAt.IsZero() || !now.Before(overlay.ExpiresAt) {
		return errors.New("invalid IPv4 address or expired deadline")
	}
	if overlay.Boot == (BootFields{}) || (overlay.Boot.NextServer != "" && !ipv4(overlay.Boot.NextServer)) {
		return errors.New("approved boot fields are required; next-server must be canonical IPv4")
	}
	for _, value := range []string{overlay.Boot.ServerHostname, overlay.Boot.BootFileName} {
		if value != "" && (!utf8.ValidString(value) || strings.TrimSpace(value) != value || strings.ContainsFunc(value, unicode.IsControl)) {
			return errors.New("invalid boot string")
		}
	}
	if len(overlay.Boot.ServerHostname) > 63 || len(overlay.Boot.BootFileName) > 127 {
		return errors.New("boot string exceeds experimental BOOTP field bound")
	}
	return nil
}

func sameTuple(left, right Overlay) bool {
	if !left.ExpiresAt.Equal(right.ExpiresAt) {
		return false
	}
	left.ExpiresAt, right.ExpiresAt = time.Time{}, time.Time{}
	return left == right
}

func identifier(value string) bool {
	return value != "" && utf8.ValidString(value) && !strings.ContainsFunc(value, func(char rune) bool { return unicode.IsSpace(char) || unicode.IsControl(char) })
}

func ipv4(value string) bool {
	address, err := netip.ParseAddr(value)
	return err == nil && address.Is4() && address.String() == value && address.IsGlobalUnicast() && value != "255.255.255.255"
}

func validDigest(value string) bool {
	if len(value) != 71 || !strings.HasPrefix(value, "sha256:") || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value[7:])
	return err == nil
}

func digest(canonical []byte) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256(canonical))
}

func emptyArray(value any) bool {
	entries, ok := value.([]any)
	return ok && len(entries) == 0
}

func safeSettings(settings map[string]any) error {
	for _, key := range []string{"next-server", "server-hostname", "boot-file-name", "client-class"} {
		if _, exists := settings[key]; exists {
			return fmt.Errorf("pre-existing or inherited %s is unsupported", key)
		}
	}
	for _, key := range []string{"client-classes", "require-client-classes", "evaluate-additional-classes", "option-def"} {
		if value, exists := settings[key]; exists && !emptyArray(value) {
			return fmt.Errorf("ambiguous %s is unsupported", key)
		}
	}
	value, exists := settings["option-data"]
	if !exists {
		return nil
	}
	options, ok := value.([]any)
	if !ok {
		return errors.New("option-data must be an array")
	}
	safeNames := map[string]int{"subnet-mask": 1, "routers": 3, "domain-name-servers": 6, "host-name": 12, "domain-name": 15, "broadcast-address": 28, "ntp-servers": 42, "dhcp-lease-time": 51}
	for _, value := range options {
		option, ok := value.(map[string]any)
		if !ok {
			return errors.New("option must be an object")
		}
		if space, exists := option["space"]; exists && space != "dhcp4" {
			return errors.New("non-dhcp4 option space is unsupported")
		}
		code := 0
		if number, exists := option["code"]; exists {
			numeric, ok := number.(json.Number)
			if !ok || json.Unmarshal([]byte(numeric), &code) != nil || code < 1 || code > 254 {
				return errors.New("invalid DHCP option code")
			}
		}
		if name, exists := option["name"]; exists {
			text, ok := name.(string)
			known := safeNames[text]
			if !ok || known == 0 || (code != 0 && known != code) {
				return errors.New("unrecognized or conflicting named DHCP option")
			}
			code = known
		}
		switch code {
		case 1, 3, 6, 12, 15, 28, 42, 51:
		default:
			return errors.New("boot-related or ambiguous DHCP option is unsupported")
		}
	}
	return nil
}

func decode(raw []byte) (map[string]any, []byte, error) {
	if !utf8.Valid(raw) || !json.Valid(raw) || !validUnicodeEscapes(raw) {
		return nil, nil, errors.New("base must be strict UTF-8 JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	value, err := readValue(decoder)
	if err != nil {
		return nil, nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, nil, errors.New("trailing JSON")
	}
	root, ok := value.(map[string]any)
	if !ok {
		return nil, nil, errors.New("base must be an object")
	}
	if _, ok := root["Dhcp4"].(map[string]any); !ok {
		return nil, nil, errors.New("base must contain a Dhcp4 object")
	}
	canonical, err := json.Marshal(root)
	return root, canonical, err
}

func validUnicodeEscapes(raw []byte) bool {
	for offset := 0; offset < len(raw); {
		if raw[offset] != '\\' {
			offset++
			continue
		}
		if raw[offset+1] != 'u' {
			offset += 2
			continue
		}
		value, _ := strconv.ParseUint(string(raw[offset+2:offset+6]), 16, 16)
		if value >= 0xdc00 && value <= 0xdfff {
			return false
		}
		if value >= 0xd800 && value <= 0xdbff {
			if offset+12 > len(raw) || string(raw[offset+6:offset+8]) != `\u` {
				return false
			}
			low, err := strconv.ParseUint(string(raw[offset+8:offset+12]), 16, 16)
			if err != nil || low < 0xdc00 || low > 0xdfff {
				return false
			}
			offset += 12
			continue
		}
		offset += 6
	}
	return true
}

func readValue(decoder *json.Decoder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('{'):
		object := make(map[string]any)
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			name := key.(string)
			if _, exists := object[name]; exists {
				return nil, errors.New("duplicate JSON object key")
			}
			value, err := readValue(decoder)
			if err != nil {
				return nil, err
			}
			object[name] = value
		}
		_, err := decoder.Token()
		return object, err
	case json.Delim('['):
		array := make([]any, 0)
		for decoder.More() {
			value, err := readValue(decoder)
			if err != nil {
				return nil, err
			}
			array = append(array, value)
		}
		_, err := decoder.Token()
		return array, err
	default:
		return token, nil
	}
}
