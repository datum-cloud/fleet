package redfish

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// amiNetworkStack is the Network Stack page of the BIOS attribute registry
// an MSI CX171-S4056's AMI BMC served: its seven attributes and the
// dependencies that hide them when the stack is off, unchanged. The full
// registry lists 1072 attributes, and the matcher finds the same one in it.
//
//go:embed testdata/ami-bios-registry-network-stack.json
var amiNetworkStack []byte

// amiBootOptions is that server's BootOptions with HTTP boot off: its disk
// and four PXE options, with synthetic MACs and disk GUID.
//
//go:embed testdata/ami-boot-options-no-http.json
var amiBootOptions []byte

// amiCurrent are the Network Stack's current values as the Bios reported
// them, with IPv4 HTTP Support at its factory Disabled.
func amiCurrent() map[string]json.RawMessage {
	return map[string]json.RawMessage{"NWSK000": json.RawMessage(`"NWSK000Enabled"`), "NWSK001": json.RawMessage(`"NWSK001Enabled"`), "NWSK002": json.RawMessage(`"NWSK002Disabled"`),
		"NWSK004": json.RawMessage(`0`), "NWSK005": json.RawMessage(`5`), "NWSK006": json.RawMessage(`"NWSK006Disabled"`), "NWSK007": json.RawMessage(`"NWSK007Disabled"`)}
}

func amiRegistry(t *testing.T) BiosRegistry {
	t.Helper()
	registry, err := ParseBiosRegistry(amiNetworkStack)
	if err != nil {
		t.Fatal(err)
	}
	return registry
}

func TestFindHTTPBootSettingInTheAMIRegistry(t *testing.T) {
	setting, err := FindHTTPBootSetting(amiRegistry(t), amiCurrent())
	if err != nil || setting.Attribute != "NWSK006" || setting.DisplayName != "IPv4 HTTP Support" || string(setting.Enabled) != `"NWSK006Enabled"` || setting.On() {
		t.Fatalf("%+v %v", setting, err)
	}
	current := amiCurrent()
	current["NWSK006"] = json.RawMessage(`"NWSK006Enabled"`)
	if setting, err := FindHTTPBootSetting(amiRegistry(t), current); err != nil || !setting.On() {
		t.Fatalf("an enabled setting reads %+v %v", setting, err)
	}
}

func TestFindHTTPBootSettingRefuses(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*BiosRegistry, map[string]json.RawMessage)
		want   error
	}{
		"no match": {func(r *BiosRegistry, _ map[string]json.RawMessage) {
			r.Attributes = filter(r.Attributes, func(a BiosAttribute) bool { return a.Name != "NWSK006" })
		}, ErrNoHTTPBootSetting},
		"two matches": {func(r *BiosRegistry, _ map[string]json.RawMessage) {
			r.Attributes = append(r.Attributes, BiosAttribute{Name: "OEM042", DisplayName: "UEFI HTTP Boot (IPv4)", Type: "Boolean"})
		}, ErrHTTPBootSettingAmbiguous},
		"read-only":  {func(r *BiosRegistry, _ map[string]json.RawMessage) { attribute(r, "NWSK006").ReadOnly = true }, ErrHTTPBootSettingLocked},
		"greyed out": {func(r *BiosRegistry, _ map[string]json.RawMessage) { attribute(r, "NWSK006").GrayOut = true }, ErrHTTPBootSettingLocked},
		"hidden by the network stack": {func(_ *BiosRegistry, current map[string]json.RawMessage) {
			current["NWSK000"] = json.RawMessage(`"NWSK000Disabled"`)
		}, ErrHTTPBootSettingLocked},
		"a dependency it cannot evaluate": {func(r *BiosRegistry, _ map[string]json.RawMessage) {
			for i := range r.Dependencies {
				if r.Dependencies[i].Dependency.ToAttribute == "NWSK006" {
					r.Dependencies[i].Dependency.MapFrom[0].Condition = "GTR"
				}
			}
		}, ErrHTTPBootSettingLocked},
		"three values": {func(r *BiosRegistry, _ map[string]json.RawMessage) {
			a := attribute(r, "NWSK006")
			a.Values = append(a.Values, BiosValue{Name: "NWSK006Auto", DisplayName: "Auto"})
		}, ErrHTTPBootSettingValues},
		"a value outside the registry": {func(_ *BiosRegistry, current map[string]json.RawMessage) {
			current["NWSK006"] = json.RawMessage(`"NWSK006Value3"`)
		}, ErrHTTPBootSettingOutOfRange},
		"a number outside the registry": {func(_ *BiosRegistry, current map[string]json.RawMessage) { current["NWSK006"] = json.RawMessage(`3`) }, ErrHTTPBootSettingOutOfRange},
		"a null value": {func(_ *BiosRegistry, current map[string]json.RawMessage) {
			current["NWSK006"] = json.RawMessage(`null`)
		}, ErrHTTPBootSettingUnread},
		"a value outside the registry while hidden": {func(_ *BiosRegistry, current map[string]json.RawMessage) {
			current["NWSK006"], current["NWSK000"] = json.RawMessage(`"NWSK006Value3"`), json.RawMessage(`"NWSK000Disabled"`)
		}, ErrHTTPBootSettingLocked},
		"not reported": {func(_ *BiosRegistry, current map[string]json.RawMessage) { delete(current, "NWSK006") }, ErrHTTPBootSettingUnread},
	} {
		t.Run(name, func(t *testing.T) {
			registry, current := amiRegistry(t), amiCurrent()
			test.change(&registry, current)
			if _, err := FindHTTPBootSetting(registry, current); !errors.Is(err, test.want) {
				t.Fatalf("%v, want %v", err, test.want)
			}
		})
	}
}

func TestHTTPBootSettingIgnoresNeighbours(t *testing.T) {
	for _, attribute := range []BiosAttribute{
		{DisplayName: "IPv6 HTTP Support", HelpText: "Enable/Disable IPv6 HTTP boot support."},
		{DisplayName: "IPv4 PXE Support", HelpText: "Enable/Disable IPv4 PXE boot support."},
		{DisplayName: "HTTP Boot Proxy", HelpText: "IPv4 HTTP boot proxy server."},
		{DisplayName: "HTTP Boot URI", HelpText: "IPv4 HTTP boot URI."},
		{DisplayName: "Redfish Host Interface", HelpText: "HTTP over IPv4 to the BMC."},
		{DisplayName: "IPv4 HTTP Support", HelpText: "Enable/Disable IPv4 and IPv6 HTTP boot support."},
		{DisplayName: "Disable IPv4 HTTP Boot", HelpText: "IPv4 HTTP boot support."},
		{DisplayName: "Skip IPv4 HTTP Boot", HelpText: "IPv4 HTTP boot support."},
		{DisplayName: "Ignore IPv4 HTTP Support", HelpText: "IPv4 HTTP boot support."},
		{DisplayName: "Hide IPv4 HTTP Boot", HelpText: "IPv4 HTTP boot support."},
		{DisplayName: "No IPv4 HTTP Boot", HelpText: "IPv4 HTTP boot support."},
		{DisplayName: "IPv4 HTTP Boot Not Supported", HelpText: "IPv4 HTTP boot support."},
		{DisplayName: "Block IPv4 HTTP Boot", HelpText: "IPv4 HTTP boot support."},
		{DisplayName: "Deny IPv4 HTTP Boot", HelpText: "IPv4 HTTP boot support."},
		{DisplayName: "IPv4 HTTP Boot Disabled", HelpText: "IPv4 HTTP boot support."},
	} {
		if describesHTTPBoot(attribute) {
			t.Fatalf("%q matched", attribute.DisplayName)
		}
	}
	if !describesHTTPBoot(BiosAttribute{DisplayName: "HTTPS Boot", HelpText: "UEFI HTTPS boot over IPv4"}) {
		t.Fatal("a plain IPv4 HTTPS boot attribute did not match")
	}
}

func filter(in []BiosAttribute, keep func(BiosAttribute) bool) []BiosAttribute {
	var out []BiosAttribute
	for _, a := range in {
		if keep(a) {
			out = append(out, a)
		}
	}
	return out
}

func attribute(r *BiosRegistry, name string) *BiosAttribute {
	for i := range r.Attributes {
		if r.Attributes[i].Name == name {
			return &r.Attributes[i]
		}
	}
	panic(name)
}

func amiOptions(t *testing.T) []BootOption {
	t.Helper()
	var doc struct {
		Members []struct {
			Reference  string `json:"BootOptionReference"`
			DevicePath string `json:"UefiDevicePath"`
		}
	}
	if err := json.Unmarshal(amiBootOptions, &doc); err != nil {
		t.Fatal(err)
	}
	var out []BootOption
	for _, m := range doc.Members {
		out = append(out, BootOption{Reference: m.Reference, DevicePath: m.DevicePath})
	}
	return out
}

// httpOption is the option UEFI adds for a NIC once HTTP boot is on.
const httpOption = "PciRoot(0x1)/Pci(0x1,0x1)/Pci(0x0,0x0)/MAC(020000000001,0x1)/IPv4(0.0.0.0,0x0,DHCP,0.0.0.0,0.0.0.0,0.0.0.0)/Uri()"

func TestHTTPBootOption(t *testing.T) {
	options := amiOptions(t)
	if !DevicePathsReported(options) || HTTPBootOption(options, []string{"02:00:00:00:00:01"}) {
		t.Fatal("the server with HTTP boot off reads as having an HTTP boot option")
	}
	with := append(options, BootOption{Reference: "Boot0005", DevicePath: httpOption})
	for mac, want := range map[string]bool{"02:00:00:00:00:01": true, "02-00-00-00-00-01": true, "02:00:00:00:00:02": false} {
		if HTTPBootOption(with, []string{mac}) != want {
			t.Fatalf("%s: want %v", mac, want)
		}
	}
	for path, want := range map[string]bool{
		strings.Replace(httpOption, "Uri()", "Uri(https://192.0.2.1/boot/ipxe.efi)", 1):              true,
		strings.Replace(httpOption, "020000000001,", "0200000000010000000000000000000000000000,", 1): true,
		strings.Replace(httpOption, "IPv4(", "IPv6(", 1):                                             false,
		strings.Replace(httpOption, "/Uri()", "", 1):                                                 false,
	} {
		if HTTPBootOption([]BootOption{{DevicePath: path}}, []string{"02:00:00:00:00:01"}) != want {
			t.Fatalf("%s: want %v", path, want)
		}
	}
	if HTTPBootOption([]BootOption{{DevicePath: httpOption, Disabled: true}}, []string{"02:00:00:00:00:01"}) {
		t.Fatal("a disabled option counts")
	}
	if DevicePathsReported([]BootOption{{Reference: "Boot0000"}}) {
		t.Fatal("options without device paths read as reported")
	}
}

func TestURIBootMACs(t *testing.T) {
	const uri = "https://192.0.2.1/boot/w/secret/loader.efi"
	options := append(amiOptions(t),
		BootOption{Reference: "Boot0004", DevicePath: "PciRoot(0x1)/Pci(0x1,0x1)/Pci(0x0,0x0)/MAC(020000000001,0x1)/IPv4(0:0:0:0)/Uri(" + uri + ")"},
		BootOption{Reference: "Boot0005", DevicePath: strings.Replace(httpOption, "020000000001,", "020000000002,", 1)},
		BootOption{Reference: "Boot0006", DevicePath: "Uri(" + uri + ")"},
	)
	got := URIBootMACs(options, func(u string) bool { return u == uri })
	if !slices.Equal(got, []string{"020000000001", ""}) {
		t.Fatalf("got %q", got)
	}
	if got := URIBootMACs(amiOptions(t), func(string) bool { return true }); len(got) != 0 {
		t.Fatalf("options without a Uri node matched: %q", got)
	}
}

// biosBMC serves a System with Bios, its settings object, BootOptions, the
// BIOS attribute registry and Boot.Certificates, as the AMI BMC lays them
// out.
type biosBMC struct {
	mu         sync.Mutex
	current    map[string]json.RawMessage
	pending    map[string]json.RawMessage
	etag       int
	noETag     bool
	applyTimes []string
	patches    []map[string]any
	reject     int
	options    []byte
	incomplete bool
	registry   []byte
}

func newBiosBMC() *biosBMC {
	b := &biosBMC{current: amiCurrent(), pending: amiCurrent(), etag: 7, options: amiBootOptions, registry: amiNetworkStack}
	return b
}

func (b *biosBMC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	const system = "/redfish/v1/Systems/A"
	path := strings.TrimSuffix(r.URL.Path, "/")
	if r.Method == http.MethodPatch && path == system+"/Bios/SD" {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		b.patches = append(b.patches, body)
		switch {
		case b.reject != 0:
			w.WriteHeader(b.reject)
			return
		case r.Header.Get("If-Match") != `"`+strconv.Itoa(b.etag)+`"`:
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		attributes, _ := body["Attributes"].(map[string]any)
		for name, value := range attributes {
			b.pending[name], _ = json.Marshal(value)
		}
		b.etag++
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var options struct{ Members []map[string]any }
	json.Unmarshal(b.options, &options)
	members := []any{}
	docs := map[string]any{
		"/redfish/v1":            map[string]any{"Systems": link{system[:len("/redfish/v1/Systems")]}, "Registries": link{"/redfish/v1/Registries"}},
		"/redfish/v1/Systems":    map[string]any{"Members": []any{link{system}}},
		"/redfish/v1/Registries": map[string]any{"Members": []any{link{"/redfish/v1/Registries/Base.1.12.0"}, link{"/redfish/v1/Registries/BiosAttributeRegistry378MS.0.24.0"}}},
		"/redfish/v1/Registries/Base.1.12.0": map[string]any{"Id": "Base.1.12.0", "Registry": "Base.1.12.0",
			"Location": []any{map[string]string{"Language": "en", "Uri": "/redfish/v1/Registries/Base.1.12.0.json"}}},
		"/redfish/v1/Registries/BiosAttributeRegistry378MS.0.24.0": map[string]any{"Id": "BiosAttributeRegistry378MS.0.24.0", "Registry": "BiosAttributeRegistry378MS.0.24.0",
			"Location": []any{map[string]string{"Language": "en-US", "Uri": "/redfish/v1/Registries/BiosAttributeRegistry378MS.en-US.0.24.0.json"}}},
		system: map[string]any{"@odata.id": system, "Id": "A", "UUID": bootUUID, "PowerState": "Off", "Bios": link{system + "/Bios"},
			"Boot": map[string]any{"BootSourceOverrideEnabled": "Disabled", "BootSourceOverrideTarget": "None", "HttpBootUri": "",
				"BootOptions": link{system + "/BootOptions"}, "Certificates": link{system + "/Boot/Certificates"}}},
		system + "/Bios": map[string]any{"@odata.etag": `"1"`, "AttributeRegistry": "BiosAttributeRegistry378MS.0.24.0", "Attributes": b.current,
			"@Redfish.Settings": map[string]any{"SettingsObject": link{system + "/Bios/SD"}, "SupportedApplyTimes": b.applyTimes}},
		system + "/Bios/SD":             map[string]any{"AttributeRegistry": "BiosAttributeRegistry378MS.0.24.0", "Attributes": b.pending},
		system + "/Boot/Certificates":   map[string]any{"Members": []any{link{system + "/Boot/Certificates/1"}}},
		system + "/Boot/Certificates/1": map[string]any{"Id": "1", "CertificateType": "PEM"},
	}
	if !b.noETag {
		docs[system+"/Bios/SD"].(map[string]any)["@odata.etag"] = `"` + strconv.Itoa(b.etag) + `"`
	}
	if b.incomplete {
		docs[system+"/Boot/Certificates"].(map[string]any)["@Message.ExtendedInfo"] = []any{map[string]string{"MessageId": "Ami.1.0.CertificateDataIncomplete"}}
	}
	for _, member := range options.Members {
		id, _ := member["@odata.id"].(string)
		members = append(members, link{id})
		docs[id] = member
	}
	docs[system+"/BootOptions"] = map[string]any{"Members": members}
	if path == "/redfish/v1/Registries/BiosAttributeRegistry378MS.en-US.0.24.0.json" {
		w.Write(b.registry)
		return
	}
	doc, ok := docs[path]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	json.NewEncoder(w).Encode(doc)
}

func biosClient(t *testing.T, bmc *biosBMC) (*Client, System) {
	t.Helper()
	server := httptest.NewServer(bmc)
	t.Cleanup(server.Close)
	client, err := NewClient(server.URL, "operator", "synthetic-secret", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return client, System{Path: "/redfish/v1/Systems/A", ID: "A", UUID: bootUUID}
}

func TestBiosReadsAndRegistry(t *testing.T) {
	bmc := newBiosBMC()
	client, system := biosClient(t, bmc)
	ctx := context.Background()
	bios, err := client.Bios(ctx, system)
	if err != nil || bios.Registry != "BiosAttributeRegistry378MS.0.24.0" || bios.SettingsPath != system.Path+"/Bios/SD" || len(bios.PendingChanges()) != 0 || bios.OnReset || bios.CurrentETag != `"1"` {
		t.Fatalf("%+v %v", bios, err)
	}
	registry, err := client.BiosRegistry(ctx, bios.Registry)
	if err != nil {
		t.Fatal(err)
	}
	if setting, err := FindHTTPBootSetting(registry, bios.Attributes); err != nil || setting.Attribute != "NWSK006" {
		t.Fatalf("%+v %v", setting, err)
	}
	options, err := client.BootOptions(ctx, system)
	if err != nil || len(options) != 5 || HTTPBootOption(options, []string{"02:00:00:00:00:01"}) {
		t.Fatalf("%+v %v", options, err)
	}
	if incomplete, err := client.BootCertificatesIncomplete(ctx, system); err != nil || incomplete {
		t.Fatal(incomplete, err)
	}
	bmc.incomplete = true
	if incomplete, err := client.BootCertificatesIncomplete(ctx, system); err != nil || !incomplete {
		t.Fatal(incomplete, err)
	}
	if _, err := client.BiosRegistry(ctx, "../Systems"); err == nil {
		t.Fatal("a registry name with a path separator was read")
	}
}

// A BootOptions collection past the read's bounds reads as no BootOptions,
// so the caller takes the path it takes for a BMC that links none.
func TestBootOptionsPastTheirBoundReadAsUnsupported(t *testing.T) {
	bmc := newBiosBMC()
	var members []map[string]any
	for i := range maxBootOptions + 1 {
		members = append(members, map[string]any{"@odata.id": fmt.Sprintf("/redfish/v1/Systems/A/BootOptions/%04d", i), "BootOptionReference": fmt.Sprintf("Boot%04d", i),
			"UefiDevicePath": "PciRoot(0x0)"})
	}
	bmc.options, _ = json.Marshal(map[string]any{"Members": members})
	client, system := biosClient(t, bmc)
	if _, err := client.BootOptions(context.Background(), system); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("%v, want ErrUnsupported", err)
	}
}

// A registry larger than the bound every other document has is still read.
func TestBiosRegistryReadsALargeRegistry(t *testing.T) {
	bmc := newBiosBMC()
	var doc map[string]any
	json.Unmarshal(amiNetworkStack, &doc)
	doc["Padding"] = strings.Repeat("x", 2<<20)
	bmc.registry, _ = json.Marshal(doc)
	client, _ := biosClient(t, bmc)
	if _, err := client.BiosRegistry(context.Background(), "BiosAttributeRegistry378MS.0.24.0"); err != nil {
		t.Fatal(err)
	}
}

func TestSetBiosAttribute(t *testing.T) {
	enabled := json.RawMessage(`"NWSK006Enabled"`)
	owns := func(b Bios) bool { return len(b.PendingChanges()) == 0 }
	t.Run("one guarded PATCH of the settings object", func(t *testing.T) {
		bmc := newBiosBMC()
		bmc.applyTimes = []string{"Immediate", "OnReset"}
		client, system := biosClient(t, bmc)
		if err := client.SetBiosAttribute(context.Background(), system, "NWSK006", enabled, owns); err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(bmc.patches)
		if len(bmc.patches) != 1 || string(body) != `[{"@Redfish.SettingsApplyTime":{"ApplyTime":"OnReset"},"Attributes":{"NWSK006":"NWSK006Enabled"}}]` || string(bmc.current["NWSK006"]) != `"NWSK006Disabled"` {
			t.Fatalf("%s", body)
		}
	})
	for name, test := range map[string]struct {
		change func(*biosBMC)
		want   error
		sent   int
	}{
		"someone else's change pending": {func(b *biosBMC) { b.pending["NWSK001"] = json.RawMessage(`"NWSK001Disabled"`) }, ErrBiosChanged, 0},
		"no ETag":                       {func(b *biosBMC) { b.noETag = true }, ErrUnguarded, 0},
		"rejected":                      {func(b *biosBMC) { b.reject = http.StatusBadRequest }, Status{http.StatusBadRequest}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			bmc := newBiosBMC()
			test.change(bmc)
			client, system := biosClient(t, bmc)
			err := client.SetBiosAttribute(context.Background(), system, "NWSK006", enabled, owns)
			if !errors.Is(err, test.want) || len(bmc.patches) != test.sent || (test.sent == 0) != errors.Is(err, ErrNotSent) {
				t.Fatalf("%v after %d patches", err, len(bmc.patches))
			}
		})
	}
}

//go:embed testdata/supermicro-bios-registry-network.json
var supermicroNetwork []byte

func supermicroCurrent() map[string]json.RawMessage {
	return map[string]json.RawMessage{"NetworkStack": json.RawMessage(`"Enabled"`), "IPv4PXESupport": json.RawMessage(`"Enabled"`), "IPv4HTTPSupport": json.RawMessage(`"Disabled"`),
		"IPv6PXESupport": json.RawMessage(`"Enabled"`), "IPv6HTTPSupport": json.RawMessage(`"Disabled"`), "PXEBootWaitTime": json.RawMessage(`0`), "MediaDetectCount": json.RawMessage(`1`)}
}

func TestFindHTTPBootSettingInTheSupermicroRegistry(t *testing.T) {
	registry, err := ParseBiosRegistry(supermicroNetwork)
	if err != nil {
		t.Fatal(err)
	}
	setting, err := FindHTTPBootSetting(registry, supermicroCurrent())
	if err != nil || setting.Attribute != "IPv4HTTPSupport" || string(setting.Enabled) != `"Enabled"` || setting.On() {
		t.Fatalf("%+v %v", setting, err)
	}
	current := supermicroCurrent()
	current["IPv4HTTPSupport"] = json.RawMessage(`"Enabled"`)
	if setting, err := FindHTTPBootSetting(registry, current); err != nil || !setting.On() {
		t.Fatalf("an enabled setting reads %+v %v", setting, err)
	}
	current["IPv4HTTPSupport"] = json.RawMessage(`"0"`)
	if setting, err := FindHTTPBootSetting(registry, current); err != nil || string(setting.Enabled) != `"1"` {
		t.Fatalf("a setting reported by value name writes %+v %v", setting, err)
	}
	current = supermicroCurrent()
	current["NetworkStack"] = json.RawMessage(`"Disabled"`)
	if _, err := FindHTTPBootSetting(registry, current); !errors.Is(err, ErrHTTPBootSettingLocked) {
		t.Fatalf("a hidden setting reads %v", err)
	}
}

func TestFindHTTPBootSettingAcrossValueForms(t *testing.T) {
	registry, err := ParseBiosRegistry(supermicroNetwork)
	if err != nil {
		t.Fatal(err)
	}
	current := supermicroCurrent()
	current["IPv4HTTPSupport"] = json.RawMessage(`"enabled"`)
	if _, err := FindHTTPBootSetting(registry, current); !errors.Is(err, ErrHTTPBootSettingValues) {
		t.Fatalf("an unrecognised value reads %v", err)
	}
	current = supermicroCurrent()
	current["NetworkStack"] = json.RawMessage(`"0"`)
	if _, err := FindHTTPBootSetting(registry, current); !errors.Is(err, ErrHTTPBootSettingLocked) {
		t.Fatalf("a stack reported by value name reads %v", err)
	}
	current = supermicroCurrent()
	current["IPv4HTTPSupport"] = json.RawMessage(`1`)
	if _, err := FindHTTPBootSetting(registry, current); !errors.Is(err, ErrHTTPBootSettingValues) {
		t.Fatalf("a value name reported as a number reads %v", err)
	}
	current["IPv4HTTPSupport"] = json.RawMessage(`7`)
	if _, err := FindHTTPBootSetting(registry, current); !errors.Is(err, ErrHTTPBootSettingOutOfRange) {
		t.Fatalf("a number outside the registry reads %v", err)
	}
}

func TestBiosRegistryServedOutsideRedfish(t *testing.T) {
	var mu sync.Mutex
	authorized := map[string]bool{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		authorized[r.URL.Path] = r.Header.Get("Authorization") != ""
		mu.Unlock()
		docs := map[string]any{
			"/redfish/v1":            map[string]any{"Registries": link{"/redfish/v1/Registries"}},
			"/redfish/v1/Registries": map[string]any{"Members": []any{link{"/redfish/v1/Registries/Base"}, link{"/redfish/v1/Registries/BiosAttributeRegistry"}}},
			"/redfish/v1/Registries/Base": map[string]any{"Id": "Base", "Registry": "Base.1.10.3",
				"Location": []any{map[string]string{"Language": "en", "Uri": "/registries/Base.1.10.3.json"}}},
			"/redfish/v1/Registries/BiosAttributeRegistry": map[string]any{"Id": "BiosAttributeRegistry", "Registry": "BiosAttributeRegistry.1.0.0",
				"Location": []any{map[string]string{"Language": "en", "Uri": "/registries/BiosAttributeRegistry.1.0.0.json"}}},
		}
		if r.URL.Path == "/registries/BiosAttributeRegistry.1.0.0.json" {
			w.Write(supermicroNetwork)
			return
		}
		doc, ok := docs[strings.TrimSuffix(r.URL.Path, "/")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(doc)
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(server.URL, "operator", "synthetic-secret", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := client.BiosRegistry(context.Background(), "BiosAttributeRegistry.v1_0_0")
	if err != nil || len(registry.Attributes) != 7 {
		t.Fatalf("%d attributes, %v", len(registry.Attributes), err)
	}
	mu.Lock()
	defer mu.Unlock()
	if authorized["/registries/BiosAttributeRegistry.1.0.0.json"] {
		t.Fatal("the credential was sent outside /redfish/v1")
	}
	if !authorized["/redfish/v1/Registries/BiosAttributeRegistry"] {
		t.Fatal("a Redfish resource was read without the credential")
	}
}

func TestRegistryVersionMatch(t *testing.T) {
	for _, test := range []struct {
		a, b string
		want bool
	}{
		{"BiosAttributeRegistry.v1_0_0", "BiosAttributeRegistry.1.0.0", true},
		{"BiosAttributeRegistry.v1_0_0", "BiosAttributeRegistry.1_0_0", true},
		{"BiosAttributeRegistry.v1_0_0", "BiosAttributeRegistry", false},
		{"BiosAttributeRegistry.v1_0_0", "BiosAttributeRegistry.1.0.1", false},
		{"BiosAttributeRegistry.v1_0_0", "Base.1.0.0", false},
		{"BiosAttributeRegistry378MS.0.24.0", "BiosAttributeRegistry378MS.en-US.0.24.0", false},
	} {
		if got := sameRegistryVersion(test.a, test.b); got != test.want {
			t.Errorf("%s %s: %v", test.a, test.b, got)
		}
	}
}

func TestGuardAllowsOnlyRegistryFilesOutsideRedfish(t *testing.T) {
	for path, want := range map[string]bool{
		"/registries/BiosAttributeRegistry.1.0.0.json": true,
		"/registries/../redfish/v1.json":               false,
		"/registries/BiosAttributeRegistry.1.0.0":      false,
		"/registries/sub/BiosAttributeRegistry.json":   false,
		"/other/BiosAttributeRegistry.json":            false,
	} {
		if got := anonymousRegistryPath(path); got != want {
			t.Errorf("%s: %v", path, got)
		}
	}
}

func TestGuardRefusesRegistryPathsOutsideARegistryFetch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("request reached the BMC: %s", r.URL.Path)
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(server.URL, "operator", "synthetic-secret", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	request, _ := http.NewRequest(http.MethodGet, server.URL+"/registries/BiosAttributeRegistry.1.0.0.json", nil)
	if _, err := client.config.HTTPClient.Do(request); !errors.Is(err, ErrIdentity) {
		t.Fatalf("a registry path outside a registry fetch reads %v", err)
	}
}
