package redfish

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/stmcginnis/gofish"
	"github.com/stmcginnis/gofish/schemas"
)

// BootOption is one member of a System's BootOptions collection.
type BootOption struct {
	Reference  string `json:"reference"`
	DevicePath string `json:"devicePath"`
	// Disabled is a member whose BootOptionEnabled reads false.
	Disabled bool `json:"disabled,omitempty"`
}

// The bounds of one BootOptions read.
const (
	maxBootOptions     = 64
	maxBootOptionPages = 8
)

// BootOptions lists the System's BootOptions with GETs only. Firmware
// rebuilds the list at each power-on self test, so it describes the last
// one. A System that links no BootOptions, or more than the read's bounds,
// wraps ErrUnsupported.
func (c *Client) BootOptions(ctx context.Context, sys System) ([]BootOption, error) {
	api, err := c.connect(ctx)
	if err != nil {
		return nil, err
	}
	settings, err := readBoot(api, sys)
	if err != nil {
		return nil, err
	}
	return bootOptions(api, settings)
}

// BootOptionsFrom is BootOptions at the link an earlier read of the System
// gave, so it does not read the System or check its identity again.
func (c *Client) BootOptionsFrom(ctx context.Context, settings BootSettings) ([]BootOption, error) {
	api, err := c.connect(ctx)
	if err != nil {
		return nil, err
	}
	return bootOptions(api, settings)
}

func bootOptions(api *gofish.APIClient, settings BootSettings) ([]BootOption, error) {
	if settings.bootOptions == "" {
		return nil, fmt.Errorf("%w: BootOptions", ErrUnsupported)
	}
	paths, more, err := walkMembers(api, settings.bootOptions, maxBootOptions, maxBootOptionPages)
	switch {
	case errors.Is(err, errOutsideCollection):
		return nil, fmt.Errorf("%w: boot option outside the collection", ErrIdentity)
	case err != nil:
		return nil, err
	case more:
		return nil, fmt.Errorf("%w: the boot option collection exceeds its bound", ErrUnsupported)
	}
	var out []BootOption
	for _, path := range paths {
		var doc struct {
			Reference  string `json:"BootOptionReference"`
			DevicePath string `json:"UefiDevicePath"`
			Enabled    *bool  `json:"BootOptionEnabled"`
		}
		if err := getJSON(api, path, &doc); err != nil {
			return nil, err
		}
		if len(doc.DevicePath) > 1024 {
			return nil, errors.New("redfish: a boot option's device path exceeds its bound")
		}
		out = append(out, BootOption{Reference: clipID(doc.Reference), DevicePath: doc.DevicePath, Disabled: doc.Enabled != nil && !*doc.Enabled})
	}
	return out, nil
}

// DevicePathsReported reports whether any option carries a UefiDevicePath.
// Only then does a list without an HTTP boot option show that firmware has
// none.
func DevicePathsReported(options []BootOption) bool {
	for _, option := range options {
		if strings.TrimSpace(option.DevicePath) != "" {
			return true
		}
	}
	return false
}

// HTTPBootOption reports whether an enabled option is a UEFI HTTP boot over
// IPv4 from one of macs: its UefiDevicePath has a MAC node of that address,
// then an IPv4 node, then a Uri node. This is how UEFI names the HTTP boot
// option it creates for a NIC when HTTP boot is on, whatever the vendor.
func HTTPBootOption(options []BootOption, macs []string) bool {
	for _, option := range options {
		if option.Disabled {
			continue
		}
		mac, ipv4 := "", false
		for _, node := range devicePathNodes(option.DevicePath) {
			name, args := devicePathNode(node)
			switch {
			case name == "mac":
				mac, ipv4 = nodeMAC(args), false
			case name == "ipv4" && mac != "":
				ipv4 = true
			case name == "uri" && ipv4 && containsMAC(macs, mac):
				return true
			}
		}
	}
	return false
}

func URIBootMACs(options []BootOption, match func(uri string) bool) []string {
	var out []string
	for _, option := range options {
		mac := ""
		for _, node := range devicePathNodes(option.DevicePath) {
			name, args := devicePathNode(node)
			switch {
			case name == "mac":
				mac = nodeMAC(args)
			case name == "uri" && match(strings.TrimSpace(args)):
				out = append(out, mac)
			}
		}
	}
	return out
}

// devicePathNodes splits a device path's text form at the slashes outside
// parentheses: a Uri node may hold a URL.
func devicePathNodes(path string) []string {
	var nodes []string
	depth, start := 0, 0
	for i, r := range path {
		switch r {
		case '(':
			depth++
		case ')':
			depth = max(depth-1, 0)
		case '/':
			if depth == 0 {
				nodes = append(nodes, path[start:i])
				start = i + 1
			}
		}
	}
	return append(nodes, path[start:])
}

func devicePathNode(node string) (name, args string) {
	open := strings.IndexByte(node, '(')
	if open < 0 || !strings.HasSuffix(node, ")") {
		return strings.ToLower(strings.TrimSpace(node)), ""
	}
	return strings.ToLower(strings.TrimSpace(node[:open])), node[open+1 : len(node)-1]
}

// nodeMAC is a MAC node's address as twelve lowercase hex digits. UEFI may
// print the 32-byte field whole, so trailing zero bytes are dropped.
func nodeMAC(args string) string {
	hex, _, _ := strings.Cut(args, ",")
	hex = strings.ToLower(strings.TrimSpace(hex))
	if len(hex) < 12 || strings.Trim(hex[12:], "0") != "" {
		return ""
	}
	for _, r := range hex {
		if !strings.ContainsRune("0123456789abcdef", r) {
			return ""
		}
	}
	return hex[:12]
}

func containsMAC(macs []string, hex string) bool {
	for _, mac := range macs {
		if hex != "" && strings.ReplaceAll(strings.ReplaceAll(strings.ToLower(mac), ":", ""), "-", "") == hex {
			return true
		}
	}
	return false
}

// Bios is one read of a System's BIOS attributes: the current values, the
// registry that describes them, and the settings object that holds the
// values the next power-on self test applies.
type Bios struct {
	Registry     string                     `json:"registry"`
	Attributes   map[string]json.RawMessage `json:"-"`
	SettingsPath string                     `json:"settingsPath"`
	// Pending is the settings object's Attributes. A BMC may list every
	// attribute there, so only a value that differs from Attributes is a
	// pending change.
	Pending map[string]json.RawMessage `json:"-"`
	// OnReset is a settings object that advertises the OnReset apply time.
	OnReset bool `json:"-"`
	// CurrentETag is the ETag of the current attributes. A BMC changes it
	// when the BIOS reports its settings.
	CurrentETag string `json:"-"`
	etag        string
}

// PendingChanges names the attributes whose pending value differs from the
// current one.
func (b Bios) PendingChanges() []string {
	var changed []string
	for name, value := range b.Pending {
		if !SameValue(value, b.Attributes[name]) {
			changed = append(changed, name)
		}
	}
	return changed
}

// SameValue reports whether two attribute values are the same JSON value.
func SameValue(a, b json.RawMessage) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	ja, _ := json.Marshal(x)
	jb, _ := json.Marshal(y)
	return bytes.Equal(ja, jb)
}

// The bounds of one BIOS read.
const maxBiosAttributes = 4096

type biosDocument struct {
	ODataEtag  string                     `json:"@odata.etag"`
	Registry   string                     `json:"AttributeRegistry"`
	Attributes map[string]json.RawMessage `json:"Attributes"`
	Settings   struct {
		Object struct {
			ID string `json:"@odata.id"`
		} `json:"SettingsObject"`
		ApplyTimes []string `json:"SupportedApplyTimes"`
	} `json:"@Redfish.Settings"`
}

func getBios(api *gofish.APIClient, path string) (biosDocument, string, error) {
	resp, err := api.Get(path)
	var doc biosDocument
	if err == nil {
		err = json.NewDecoder(resp.Body).Decode(&doc)
	}
	var header string
	if resp != nil {
		header = resp.Header.Get("ETag")
	}
	schemas.DeferredCleanupHTTPResponse(resp)
	if err != nil {
		return biosDocument{}, "", classify(err)
	}
	if len(doc.Attributes) > maxBiosAttributes {
		return biosDocument{}, "", errors.New("redfish: BIOS attributes exceed their bound")
	}
	etag := doc.ODataEtag
	if etag == "" {
		etag = header
	}
	return doc, etag, nil
}

func readBios(api *gofish.APIClient, sys System) (Bios, error) {
	settings, err := readBoot(api, sys)
	if err != nil {
		return Bios{}, err
	}
	return biosFrom(api, sys, settings)
}

func biosFrom(api *gofish.APIClient, sys System, settings BootSettings) (Bios, error) {
	if settings.bios == "" {
		return Bios{}, fmt.Errorf("%w: Bios", ErrUnsupported)
	}
	current, currentETag, err := getBios(api, settings.bios)
	if err != nil {
		return Bios{}, err
	}
	if current.Settings.Object.ID == "" {
		return Bios{}, fmt.Errorf("%w: a BIOS settings object", ErrUnsupported)
	}
	path, err := cleanPath(current.Settings.Object.ID)
	if err != nil || !strings.HasPrefix(path, sys.Path+"/") {
		return Bios{}, fmt.Errorf("%w: BIOS settings object outside the System", ErrIdentity)
	}
	pending, etag, err := getBios(api, path)
	if err != nil {
		return Bios{}, err
	}
	bios := Bios{Registry: current.Registry, Attributes: current.Attributes, SettingsPath: path, Pending: pending.Attributes, CurrentETag: currentETag, etag: etag}
	bios.OnReset = contains(current.Settings.ApplyTimes, "OnReset")
	return bios, nil
}

// Bios reads the System's current BIOS attributes and its settings object
// with GETs only. A System that links no Bios, or a Bios that advertises no
// settings object, wraps ErrUnsupported.
func (c *Client) Bios(ctx context.Context, sys System) (Bios, error) {
	api, err := c.connect(ctx)
	if err != nil {
		return Bios{}, err
	}
	return readBios(api, sys)
}

// BiosFrom is Bios at the link an earlier read of the System gave, so it
// does not read the System or check its identity again.
func (c *Client) BiosFrom(ctx context.Context, sys System, settings BootSettings) (Bios, error) {
	api, err := c.connect(ctx)
	if err != nil {
		return Bios{}, err
	}
	return biosFrom(api, sys, settings)
}

// ErrBiosChanged means the read made just before a BIOS PATCH did not show
// what the caller expects. Nothing was sent.
var ErrBiosChanged = errors.New("redfish: BIOS settings are not the ones this operation expects")

// SetBiosAttribute reads the Bios and its settings object and, only if owns
// accepts that read, sends exactly one PATCH of the settings object setting
// attribute to value, with If-Match set to the settings object's ETag. A
// settings object that advertises OnReset is asked to apply then. It reads
// the settings object back. A refused precondition or a rejected request is
// returned, never retried. A failure before the PATCH wraps ErrNotSent.
func (c *Client) SetBiosAttribute(ctx context.Context, sys System, attribute string, value json.RawMessage, owns func(Bios) bool) error {
	unsent := func(err error) error { return fmt.Errorf("%w: %w", ErrNotSent, err) }
	api, err := c.connect(ctx)
	if err != nil {
		return unsent(err)
	}
	before, err := readBios(api, sys)
	if err != nil {
		return unsent(err)
	}
	if owns == nil || !owns(before) {
		return unsent(ErrBiosChanged)
	}
	if before.etag == "" {
		return unsent(ErrUnguarded)
	}
	body := map[string]any{"Attributes": map[string]json.RawMessage{attribute: value}}
	if before.OnReset {
		body["@Redfish.SettingsApplyTime"] = map[string]string{"ApplyTime": "OnReset"}
	}
	resp, err := api.PatchWithHeaders(before.SettingsPath, body, map[string]string{"If-Match": before.etag})
	schemas.DeferredCleanupHTTPResponse(resp)
	if err != nil {
		return classify(err)
	}
	after, err := readBios(api, sys)
	if err != nil {
		return err
	}
	if !SameValue(after.Pending[attribute], value) && !SameValue(after.Attributes[attribute], value) {
		return errors.New("redfish: BIOS setting not observed after PATCH")
	}
	return nil
}

// BiosAttribute is one attribute of a BIOS attribute registry.
type BiosAttribute struct {
	Name          string      `json:"AttributeName"`
	DisplayName   string      `json:"DisplayName"`
	HelpText      string      `json:"HelpText"`
	Type          string      `json:"Type"`
	ReadOnly      bool        `json:"ReadOnly"`
	Hidden        bool        `json:"Hidden"`
	GrayOut       bool        `json:"GrayOut"`
	Immutable     bool        `json:"Immutable"`
	ResetRequired *bool       `json:"ResetRequired"`
	Values        []BiosValue `json:"Value"`
}

// BiosValue is one value of an enumeration attribute.
type BiosValue struct {
	Name        string `json:"ValueName"`
	DisplayName string `json:"ValueDisplayName"`
}

// BiosDependency is one registry dependency: a Map from the current values
// of other attributes to a property of one attribute.
type BiosDependency struct {
	For        string `json:"DependencyFor"`
	Type       string `json:"Type"`
	Dependency struct {
		MapFrom []struct {
			Attribute string          `json:"MapFromAttribute"`
			Property  string          `json:"MapFromProperty"`
			Condition string          `json:"MapFromCondition"`
			Value     json.RawMessage `json:"MapFromValue"`
			Terms     string          `json:"MapTerms"`
		} `json:"MapFrom"`
		ToAttribute string          `json:"MapToAttribute"`
		ToProperty  string          `json:"MapToProperty"`
		ToValue     json.RawMessage `json:"MapToValue"`
	} `json:"Dependency"`
}

// BiosRegistry is the part of a BIOS attribute registry Fleet reads.
type BiosRegistry struct {
	Attributes   []BiosAttribute
	Dependencies []BiosDependency
}

// ParseBiosRegistry decodes an AttributeRegistry document.
func ParseBiosRegistry(data []byte) (BiosRegistry, error) {
	var doc struct {
		Entries struct {
			Attributes   []BiosAttribute  `json:"Attributes"`
			Dependencies []BiosDependency `json:"Dependencies"`
		} `json:"RegistryEntries"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return BiosRegistry{}, errors.New("redfish: unreadable BIOS attribute registry")
	}
	if len(doc.Entries.Attributes) == 0 || len(doc.Entries.Attributes) > maxBiosAttributes {
		return BiosRegistry{}, errors.New("redfish: a BIOS attribute registry lists 1 to 4096 attributes")
	}
	return BiosRegistry{Attributes: doc.Entries.Attributes, Dependencies: doc.Entries.Dependencies}, nil
}

// maxRegistryBody bounds the one BIOS attribute registry read. A registry
// is larger than any other document Fleet reads.
const maxRegistryBody = 8 << 20

// maxRegistries bounds the Registries collection walk.
const maxRegistries = 64

// BiosRegistry reads the BIOS attribute registry named, as a Bios reports
// it, from the BMC's own Registries collection: the member whose Id or
// Registry is the name, at the Location the BMC serves, English first.
func (c *Client) BiosRegistry(ctx context.Context, name string) (BiosRegistry, error) {
	if name == "" || len(name) > 128 || strings.ContainsAny(name, "/?#%") {
		return BiosRegistry{}, errors.New("redfish: a BIOS attribute registry name is 1 to 128 characters with no path separators")
	}
	api, err := c.connect(withRegistryFetch(withBodyLimit(ctx, maxRegistryBody)))
	if err != nil {
		return BiosRegistry{}, err
	}
	var root struct {
		Registries link
	}
	if err := getJSON(api, schemas.DefaultServiceRoot, &root); err != nil {
		return BiosRegistry{}, err
	}
	if root.Registries.ID == "" {
		return BiosRegistry{}, fmt.Errorf("%w: Registries", ErrUnsupported)
	}
	paths, _, err := walkMembers(api, root.Registries.ID, maxRegistries, maxCollectionPages)
	if err != nil {
		return BiosRegistry{}, err
	}
	type registryFile struct {
		ID       string `json:"Id"`
		Registry string `json:"Registry"`
		Location []struct {
			Language string `json:"Language"`
			URI      string `json:"Uri"`
		} `json:"Location"`
	}
	var exact, loose []registryFile
	for _, path := range paths {
		var file registryFile
		if err := getJSON(api, path, &file); err != nil {
			return BiosRegistry{}, err
		}
		switch {
		case file.ID == name || file.Registry == name:
			exact = append(exact, file)
		case sameRegistryVersion(file.ID, name) || sameRegistryVersion(file.Registry, name):
			loose = append(loose, file)
		}
	}
	candidates := exact
	if len(candidates) == 0 {
		candidates = loose
	}
	sameLocations := func(files []registryFile) bool {
		for _, file := range files[1:] {
			if !slices.Equal(file.Location, files[0].Location) {
				return false
			}
		}
		return true
	}
	if len(candidates) > 1 && !sameLocations(candidates) {
		return BiosRegistry{}, fmt.Errorf("%w: several registries match the BIOS attribute registry %s", ErrUnsupported, name)
	}
	for _, file := range candidates {
		location := ""
		for _, l := range file.Location {
			if l.URI != "" && (location == "" || strings.HasPrefix(strings.ToLower(l.Language), "en")) {
				location = l.URI
				if strings.HasPrefix(strings.ToLower(l.Language), "en") {
					break
				}
			}
		}
		if location == "" {
			return BiosRegistry{}, fmt.Errorf("%w: the BIOS attribute registry is not served by the BMC", ErrUnsupported)
		}
		clean, err := cleanPath(location)
		if err != nil && anonymousRegistryPath(location) {
			clean, err = location, nil
		}
		if err != nil {
			return BiosRegistry{}, err
		}
		resp, err := api.Get(clean)
		var data []byte
		if err == nil {
			var buf bytes.Buffer
			_, err = buf.ReadFrom(resp.Body)
			data = buf.Bytes()
		}
		schemas.DeferredCleanupHTTPResponse(resp)
		if err != nil {
			return BiosRegistry{}, classify(err)
		}
		return ParseBiosRegistry(data)
	}
	return BiosRegistry{}, fmt.Errorf("%w: the BIOS attribute registry %s", ErrUnsupported, name)
}

// BootCertificatesIncomplete reports whether the System's Boot.Certificates
// collection, or one of its members, carries a Redfish message whose
// MessageId ends in CertificateDataIncomplete: the BMC holds a certificate
// firmware has not taken yet, which it does at its next power-on self test.
func (c *Client) BootCertificatesIncomplete(ctx context.Context, sys System) (bool, error) {
	api, err := c.connect(ctx)
	if err != nil {
		return false, err
	}
	settings, err := readBoot(api, sys)
	if err != nil {
		return false, err
	}
	return certificatesIncomplete(api, settings)
}

// BootCertificatesIncompleteFrom is BootCertificatesIncomplete at the link
// an earlier read of the System gave, so it does not read the System or
// check its identity again.
func (c *Client) BootCertificatesIncompleteFrom(ctx context.Context, settings BootSettings) (bool, error) {
	api, err := c.connect(ctx)
	if err != nil {
		return false, err
	}
	return certificatesIncomplete(api, settings)
}

func certificatesIncomplete(api *gofish.APIClient, settings BootSettings) (bool, error) {
	if settings.certificates == "" {
		return false, fmt.Errorf("%w: Boot.Certificates", ErrUnsupported)
	}
	var collection any
	if err := getJSON(api, settings.certificates, &collection); err != nil {
		return false, err
	}
	if carriesMessage(collection, "CertificateDataIncomplete", 0) {
		return true, nil
	}
	paths, _, err := walkMembers(api, settings.certificates, maxBootCertificates, maxBootCertificatePages)
	if err != nil {
		return false, err
	}
	for _, path := range paths {
		var member any
		if err := getJSON(api, path, &member); err != nil {
			return false, err
		}
		if carriesMessage(member, "CertificateDataIncomplete", 0) {
			return true, nil
		}
	}
	return false, nil
}

// carriesMessage reports a Redfish message object, anywhere in a document
// to a fixed depth, whose MessageId's last segment is key.
func carriesMessage(v any, key string, depth int) bool {
	if depth > 6 {
		return false
	}
	switch v := v.(type) {
	case map[string]any:
		if id, ok := v["MessageId"].(string); ok {
			if i := strings.LastIndexByte(id, '.'); id[i+1:] == key {
				return true
			}
		}
		for _, value := range v {
			if carriesMessage(value, key, depth+1) {
				return true
			}
		}
	case []any:
		for _, value := range v {
			if carriesMessage(value, key, depth+1) {
				return true
			}
		}
	}
	return false
}

func registryVersionKey(name string) (string, bool) {
	prefix, version, ok := strings.Cut(strings.ToLower(name), ".")
	if !ok || prefix == "" {
		return "", false
	}
	version = strings.TrimPrefix(strings.ReplaceAll(version, "_", "."), "v")
	parts := strings.Split(version, ".")
	if len(parts) != 3 {
		return "", false
	}
	for _, part := range parts {
		if part == "" || strings.Trim(part, "0123456789") != "" {
			return "", false
		}
	}
	return prefix + "." + version, true
}

func sameRegistryVersion(a, b string) bool {
	ka, okA := registryVersionKey(a)
	kb, okB := registryVersionKey(b)
	return okA && okB && ka == kb
}
