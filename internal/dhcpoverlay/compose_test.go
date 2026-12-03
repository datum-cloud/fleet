package dhcpoverlay

import (
	"bytes"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

const syntheticBase = `{
  "Logging": {"opaque": [null, true, 9007199254740993, 1.00]},
  "Dhcp4": {
    "interfaces-config": {"interfaces": ["synthetic0"]},
    "lease-database": {"type": "memfile", "persist": false},
    "valid-lifetime": 600,
    "option-data": [{"name":"domain-name-servers", "data":"192.0.2.53"}],
    "subnet4": [{
      "id": 7, "subnet": "192.0.2.0/24",
      "option-data": [{"name":"routers", "code":3, "data":"192.0.2.1"}],
      "user-context": {"boot-file-name":"metadata, not a boot setting"},
      "reservations": [
        {"hostname":"SRV1", "hw-address":"02:00:00:00:01:01", "ip-address":"192.0.2.11"},
        {"hostname":"SRV1-alias", "hw-address":"02:00:00:00:01:02", "ip-address":"192.0.2.11"},
        {"hostname":"SRV2", "hw-address":"02:00:00:00:02:01", "ip-address":"192.0.2.12", "user-context":{"asset":"SRV2"}},
        {"hostname":"SRV2-alias", "hw-address":"02:00:00:00:02:02", "ip-address":"192.0.2.12"},
        {"hostname":"SRV3", "hw-address":"02:00:00:00:03:01", "ip-address":"192.0.2.13"},
        {"hostname":"SRV3-alias", "hw-address":"02:00:00:00:03:02", "ip-address":"192.0.2.13"}
      ]
    }]
  }
}`

func fixture(t *testing.T) ([]byte, Request, []Authorization, time.Time) {
	t.Helper()
	base := []byte(syntheticBase)
	digest, err := CanonicalDigest(base)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	overlay := Overlay{
		Scope: "synthetic-scope", SubnetID: 7, DeviceUID: "device-SRV2", OperationUID: "operation-SRV2",
		Fence: 4, AdmissionDigest: "sha256:" + strings.Repeat("a", 64), MAC: "02:00:00:00:02:01", IP: "192.0.2.12",
		ExpiresAt: now.Add(time.Minute), Boot: BootFields{NextServer: "192.0.2.2", ServerHostname: "boot.example.invalid", BootFileName: "synthetic.efi"},
	}
	request := Request{Version: Version, Scope: overlay.Scope, BaseDigest: digest, Overlays: []Overlay{overlay}}
	return base, request, []Authorization{{Reference: "retained-network-owner-record", BaseDigest: digest, Tuple: overlay}}, now
}

func TestComposePreservesAliasesAndUnrelatedSettings(t *testing.T) {
	base, request, authorizations, now := fixture(t)
	before := append([]byte(nil), base...)
	result, err := Compose(base, request, authorizations, now)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(base, before) || !sameTuple(request.Overlays[0], authorizations[0].Tuple) {
		t.Fatal("mutated caller input")
	}
	root, _, err := decode(result)
	if err != nil {
		t.Fatal(err)
	}
	subnet := root["Dhcp4"].(map[string]any)["subnet4"].([]any)[0].(map[string]any)
	reservations := subnet["reservations"].([]any)
	if len(reservations) != 6 {
		t.Fatal("removed duplicate-IP aliases")
	}
	selected := reservations[2].(map[string]any)
	for key, expected := range map[string]string{"next-server": "192.0.2.2", "server-hostname": "boot.example.invalid", "boot-file-name": "synthetic.efi"} {
		if selected[key] != expected {
			t.Fatalf("missing approved %s", key)
		}
		delete(selected, key)
	}
	withoutOverlay, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	_, canonical, _ := decode(base)
	if !bytes.Equal(withoutOverlay, canonical) {
		t.Fatal("changed data outside the selected reservation's allowlisted boot fields")
	}
	if !bytes.Contains(result, []byte("9007199254740993")) || !bytes.Contains(result, []byte("1.00")) {
		t.Fatal("lost numeric precision or lexical representation")
	}
}

func TestEmptyOverlayRestoresOriginalBase(t *testing.T) {
	base, request, _, now := fixture(t)
	request.Overlays = nil
	result, err := Compose(base, request, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	_, canonical, _ := decode(base)
	if !bytes.Equal(result, canonical) {
		t.Fatal("empty overlay changed base semantics")
	}
	base = []byte(`{"Dhcp4":{"client-classes":[{"name":"existing", "boot-file-name":"existing.efi"}], "shared-networks":[]}}`)
	request.BaseDigest, _ = CanonicalDigest(base)
	if _, err := Compose(base, request, nil, now); err != nil {
		t.Fatalf("empty overlay must preserve unsupported, untouched settings: %v", err)
	}
}

func TestCanonicalDigest(t *testing.T) {
	left, err := CanonicalDigest([]byte(`{"Dhcp4":{},"extra":{"b":2,"a":1}}`))
	if err != nil {
		t.Fatal(err)
	}
	right, err := CanonicalDigest([]byte(" {\n\"extra\":{\"a\":1,\"b\":2},\"Dhcp4\":{} } "))
	if err != nil || left != right {
		t.Fatal("canonical digest depends on whitespace or object order")
	}
	for _, raw := range []string{
		``, `null`, `[]`, `{}`, `{"Dhcp4":null}`, `{"Dhcp4":[]}`, `{"Dhcp4":{}} {}`,
		`{"Dhcp4":{/* comment */}}`, `{"Dhcp4":{"a":1,"a":2}}`, `{"Dhcp4":{"a":1,"\u0061":2}}`,
		`{"Dhcp4":{"x":[{"a":1,"a":1}]}}`, "{\"Dhcp4\":{},\"x\":\"\xff\"}",
	} {
		t.Run(raw, func(t *testing.T) {
			if _, err := CanonicalDigest([]byte(raw)); err == nil {
				t.Fatal("accepted malformed or ambiguous JSON")
			}
		})
	}
}

func TestInvalidOverlay(t *testing.T) {
	changes := map[string]func(*Overlay){
		"scope":                func(overlay *Overlay) { overlay.Scope = "another-scope" },
		"subnet":               func(overlay *Overlay) { overlay.SubnetID = 0 },
		"device":               func(overlay *Overlay) { overlay.DeviceUID = "" },
		"operation":            func(overlay *Overlay) { overlay.OperationUID = "operation with whitespace" },
		"fence":                func(overlay *Overlay) { overlay.Fence = 0 },
		"digest":               func(overlay *Overlay) { overlay.AdmissionDigest = "not-a-digest" },
		"uppercase digest":     func(overlay *Overlay) { overlay.AdmissionDigest = "sha256:" + strings.Repeat("A", 64) },
		"MAC":                  func(overlay *Overlay) { overlay.MAC = "bad" },
		"noncanonical MAC":     func(overlay *Overlay) { overlay.MAC = "02-00-00-00-02-01" },
		"multicast MAC":        func(overlay *Overlay) { overlay.MAC = "01:00:00:00:02:01" },
		"zero MAC":             func(overlay *Overlay) { overlay.MAC = "00:00:00:00:00:00" },
		"IP":                   func(overlay *Overlay) { overlay.IP = "192.0.2.12/24" },
		"IPv6":                 func(overlay *Overlay) { overlay.IP = "2001:db8::1" },
		"zero expiry":          func(overlay *Overlay) { overlay.ExpiresAt = time.Time{} },
		"empty boot":           func(overlay *Overlay) { overlay.Boot = BootFields{} },
		"server IP":            func(overlay *Overlay) { overlay.Boot.NextServer = "boot.example.invalid" },
		"control boot string":  func(overlay *Overlay) { overlay.Boot.BootFileName = "bad\nfile" },
		"oversize boot string": func(overlay *Overlay) { overlay.Boot.BootFileName = strings.Repeat("x", 128) },
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			base, request, authorizations, now := fixture(t)
			change(&request.Overlays[0])
			authorizations[0].Tuple = request.Overlays[0]
			requireRejected(t, base, request, authorizations, now)
		})
	}
}

func requireRejected(t *testing.T, base []byte, request Request, authorizations []Authorization, now time.Time) {
	t.Helper()
	before := append([]byte(nil), base...)
	result, err := Compose(base, request, authorizations, now)
	if err == nil || result != nil || !bytes.Equal(before, base) {
		t.Fatalf("expected atomic rejection with untouched base, got output=%s error=%v", result, err)
	}
}

func TestAuthorizationMustMatchEveryField(t *testing.T) {
	changes := map[string]func(*Authorization){
		"reference":       func(auth *Authorization) { auth.Reference = "" },
		"base":            func(auth *Authorization) { auth.BaseDigest = "sha256:" + strings.Repeat("b", 64) },
		"scope":           func(auth *Authorization) { auth.Tuple.Scope = "other" },
		"subnet":          func(auth *Authorization) { auth.Tuple.SubnetID++ },
		"device":          func(auth *Authorization) { auth.Tuple.DeviceUID += "-other" },
		"operation":       func(auth *Authorization) { auth.Tuple.OperationUID += "-other" },
		"fence":           func(auth *Authorization) { auth.Tuple.Fence++ },
		"admission":       func(auth *Authorization) { auth.Tuple.AdmissionDigest = "sha256:" + strings.Repeat("b", 64) },
		"MAC":             func(auth *Authorization) { auth.Tuple.MAC = "02:00:00:00:02:02" },
		"IP":              func(auth *Authorization) { auth.Tuple.IP = "192.0.2.13" },
		"expiry":          func(auth *Authorization) { auth.Tuple.ExpiresAt = auth.Tuple.ExpiresAt.Add(time.Nanosecond) },
		"next server":     func(auth *Authorization) { auth.Tuple.Boot.NextServer = "192.0.2.3" },
		"server hostname": func(auth *Authorization) { auth.Tuple.Boot.ServerHostname = "other.example.invalid" },
		"boot file":       func(auth *Authorization) { auth.Tuple.Boot.BootFileName = "other.efi" },
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			base, request, authorizations, now := fixture(t)
			change(&authorizations[0])
			requireRejected(t, base, request, authorizations, now)
		})
	}
}

func TestDeadlinesAndRequestValidation(t *testing.T) {
	base, request, authorizations, now := fixture(t)
	for _, deadline := range []time.Time{now, now.Add(-time.Nanosecond)} {
		request.Overlays[0].ExpiresAt = deadline
		authorizations[0].Tuple = request.Overlays[0]
		requireRejected(t, base, request, authorizations, now)
	}
	request.Overlays[0].ExpiresAt = now.Add(time.Nanosecond)
	authorizations[0].Tuple = request.Overlays[0]
	if _, err := Compose(base, request, authorizations, now); err != nil {
		t.Fatal(err)
	}
	requireRejected(t, base, request, authorizations, time.Time{})
	requireRejected(t, base, request, nil, now)
	requireRejected(t, base, request, append(authorizations, authorizations...), now)
	for _, version := range []int{0, 1, 2, 4} {
		request.Version = version
		requireRejected(t, base, request, authorizations, now)
	}
	request.Version = Version
	request.Scope = ""
	requireRejected(t, base, request, authorizations, now)
	request.Scope = "synthetic-scope"
	request.BaseDigest = "sha256:" + strings.Repeat("b", 64)
	requireRejected(t, base, request, authorizations, now)
	request.Overlays = nil
	requireRejected(t, base, request, nil, now)
}

func TestTargetMismatch(t *testing.T) {
	for _, field := range []string{"subnet", "MAC", "IP"} {
		t.Run(field, func(t *testing.T) {
			base, request, authorizations, now := fixture(t)
			switch field {
			case "subnet":
				request.Overlays[0].SubnetID = 8
			case "MAC":
				request.Overlays[0].MAC = "02:00:00:00:ff:ff"
			case "IP":
				request.Overlays[0].IP = "192.0.2.99"
			}
			authorizations[0].Tuple = request.Overlays[0]
			requireRejected(t, base, request, authorizations, now)
		})
	}
}

func TestAmbiguousBaseSettings(t *testing.T) {
	changes := map[string]func(map[string]any, map[string]any, map[string]any){
		"global boot":                 func(dhcp, subnet, reservation map[string]any) { dhcp["next-server"] = "192.0.2.2" },
		"subnet boot":                 func(dhcp, subnet, reservation map[string]any) { subnet["boot-file-name"] = "existing.efi" },
		"reservation boot even equal": func(dhcp, subnet, reservation map[string]any) { reservation["boot-file-name"] = "synthetic.efi" },
		"class": func(dhcp, subnet, reservation map[string]any) {
			dhcp["client-classes"] = []any{map[string]any{"name": "pxe", "test": "true", "boot-file-name": "other.efi"}}
		},
		"target class":   func(dhcp, subnet, reservation map[string]any) { reservation["client-classes"] = []any{"pxe"} },
		"required class": func(dhcp, subnet, reservation map[string]any) { subnet["require-client-classes"] = []any{"pxe"} },
		"option definition": func(dhcp, subnet, reservation map[string]any) {
			dhcp["option-def"] = []any{map[string]any{"code": 224}}
		},
		"shared networks":     func(dhcp, subnet, reservation map[string]any) { dhcp["shared-networks"] = []any{subnet} },
		"global reservations": func(dhcp, subnet, reservation map[string]any) { dhcp["reservations"] = []any{reservation} },
		"external hosts": func(dhcp, subnet, reservation map[string]any) {
			dhcp["hosts-database"] = map[string]any{"type": "mysql"}
		},
		"hooks": func(dhcp, subnet, reservation map[string]any) {
			dhcp["hooks-libraries"] = []any{map[string]any{"library": "synthetic.so"}}
		},
		"config database": func(dhcp, subnet, reservation map[string]any) {
			dhcp["config-control"] = map[string]any{"config-databases": []any{}}
		},
		"duplicate MAC": func(dhcp, subnet, reservation map[string]any) {
			subnet["reservations"] = append(subnet["reservations"].([]any), reservation)
		},
		"duplicate subnet": func(dhcp, subnet, reservation map[string]any) {
			dhcp["subnet4"] = append(dhcp["subnet4"].([]any), subnet)
		},
		"other identifier":  func(dhcp, subnet, reservation map[string]any) { reservation["client-id"] = "alias" },
		"wrong subnet CIDR": func(dhcp, subnet, reservation map[string]any) { subnet["subnet"] = "198.51.100.0/24" },
		"null reservations": func(dhcp, subnet, reservation map[string]any) { subnet["reservations"] = nil },
		"malformed MAC":     func(dhcp, subnet, reservation map[string]any) { reservation["hw-address"] = "invalid" },
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			base, request, authorizations, now := fixture(t)
			root, _, _ := decode(base)
			dhcp := root["Dhcp4"].(map[string]any)
			subnet := dhcp["subnet4"].([]any)[0].(map[string]any)
			reservation := subnet["reservations"].([]any)[2].(map[string]any)
			change(dhcp, subnet, reservation)
			base, _ = json.Marshal(root)
			request.BaseDigest, _ = CanonicalDigest(base)
			authorizations[0].BaseDigest = request.BaseDigest
			requireRejected(t, base, request, authorizations, now)
		})
	}
}

func TestBootOptionsAtEveryScope(t *testing.T) {
	for _, scope := range []string{"global", "subnet", "reservation"} {
		for _, option := range []string{
			`{"code":66}`, `{"code":67}`, `{"name":"boot-file-name"}`, `{"name":"tftp-server-name"}`,
			`{"code":43}`, `{"code":52}`, `{"code":125}`, `{"code":209}`, `{"code":210}`,
			`{"code":150}`, `{"code":175}`, `{"code":224}`, `{"code":224,"space":"vendor"}`, `{"name":"unknown"}`, `{"name":"routers","code":67}`,
			`{"code":"67"}`, `{}`, `null`,
		} {
			t.Run(scope+option, func(t *testing.T) {
				base, request, authorizations, now := fixture(t)
				root, _, _ := decode(base)
				dhcp := root["Dhcp4"].(map[string]any)
				subnet := dhcp["subnet4"].([]any)[0].(map[string]any)
				settings := dhcp
				if scope == "subnet" {
					settings = subnet
				} else if scope == "reservation" {
					settings = subnet["reservations"].([]any)[2].(map[string]any)
				}
				settings["option-data"] = json.RawMessage("[" + option + "]")
				base, _ = json.Marshal(root)
				request.BaseDigest, _ = CanonicalDigest(base)
				authorizations[0].BaseDigest = request.BaseDigest
				requireRejected(t, base, request, authorizations, now)
			})
		}
	}
}

func TestMultipleOverlaysAndAtomicFailure(t *testing.T) {
	base, request, authorizations, now := fixture(t)
	second := request.Overlays[0]
	second.MAC, second.IP = "02:00:00:00:03:01", "192.0.2.13"
	second.DeviceUID, second.OperationUID = "device-SRV3", "operation-SRV3"
	request.Overlays = append(request.Overlays, second)
	authorizations = append(authorizations, Authorization{Reference: "record-SRV3", BaseDigest: request.BaseDigest, Tuple: second})
	result, err := Compose(base, request, authorizations, now)
	if err != nil {
		t.Fatal(err)
	}
	request.Overlays[0], request.Overlays[1] = request.Overlays[1], request.Overlays[0]
	reordered, err := Compose(base, request, authorizations, now)
	if err != nil || !bytes.Equal(result, reordered) {
		t.Fatal("composition depends on overlay order")
	}
	request.Overlays[1].IP = "192.0.2.99"
	authorizations[0].Tuple = request.Overlays[1]
	requireRejected(t, base, request, authorizations, now)
	request.Overlays[1] = request.Overlays[0]
	requireRejected(t, base, request, authorizations, now)
}

func TestConcurrentComposition(t *testing.T) {
	base, request, authorizations, now := fixture(t)
	expected, err := Compose(base, request, authorizations, now)
	if err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	for range 16 {
		workers.Go(func() {
			result, err := Compose(base, request, authorizations, now)
			if err != nil || !bytes.Equal(result, expected) {
				t.Errorf("concurrent composition failed: %v", err)
			}
		})
	}
	workers.Wait()
}

func TestDriftDuplicateIdentityAndMACAliases(t *testing.T) {
	base, request, authorizations, now := fixture(t)
	drifted := []byte(strings.ReplaceAll(string(base), `"valid-lifetime": 600`, `"valid-lifetime": 601`))
	requireRejected(t, drifted, request, authorizations, now)
	for _, duplicate := range []string{"device", "operation"} {
		t.Run(duplicate, func(t *testing.T) {
			second := request.Overlays[0]
			second.MAC, second.IP = "02:00:00:00:03:01", "192.0.2.13"
			if duplicate == "device" {
				second.OperationUID = "different-operation"
			} else {
				second.DeviceUID = "different-device"
			}
			updated := request
			updated.Overlays = []Overlay{request.Overlays[0], second}
			approved := []Authorization{authorizations[0], {Reference: "second-record", BaseDigest: request.BaseDigest, Tuple: second}}
			requireRejected(t, base, updated, approved, now)
		})
	}
	for _, crossSubnet := range []bool{false, true} {
		root, _, _ := decode(base)
		dhcp := root["Dhcp4"].(map[string]any)
		subnet := dhcp["subnet4"].([]any)[0].(map[string]any)
		alias := map[string]any{"hw-address": "02-00-00-00-02-01", "ip-address": "192.0.2.12"}
		if crossSubnet {
			dhcp["subnet4"] = append(dhcp["subnet4"].([]any), map[string]any{"id": 8, "subnet": "192.0.2.0/24", "reservations": []any{alias}})
		} else {
			subnet["reservations"] = append(subnet["reservations"].([]any), alias)
		}
		ambiguous, _ := json.Marshal(root)
		updated := request
		updated.BaseDigest, _ = CanonicalDigest(ambiguous)
		approved := []Authorization{authorizations[0]}
		approved[0].BaseDigest = updated.BaseDigest
		requireRejected(t, ambiguous, updated, approved, now)
	}
}

func TestNonTargetBootSettingsAndPartialBootFields(t *testing.T) {
	base, request, authorizations, now := fixture(t)
	root, _, _ := decode(base)
	dhcp := root["Dhcp4"].(map[string]any)
	subnet := dhcp["subnet4"].([]any)[0].(map[string]any)
	sibling := subnet["reservations"].([]any)[3].(map[string]any)
	sibling["boot-file-name"] = "unrelated.efi"
	base, _ = json.Marshal(root)
	request.BaseDigest, _ = CanonicalDigest(base)
	request.Overlays[0].Boot = BootFields{BootFileName: "only-file.efi"}
	authorizations[0].BaseDigest, authorizations[0].Tuple = request.BaseDigest, request.Overlays[0]
	result, err := Compose(base, request, authorizations, now)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(result, []byte("unrelated.efi")) || !bytes.Contains(result, []byte("only-file.efi")) || bytes.Contains(result, []byte("next-server")) {
		t.Fatal("failed to preserve unrelated boot settings or wrote absent boot field")
	}
}

func TestSelectedSubnetPoolsRejected(t *testing.T) {
	for _, code := range []int{66, 67, 43, 125} {
		base, request, authorizations, now := fixture(t)
		root, _, _ := decode(base)
		subnet := root["Dhcp4"].(map[string]any)["subnet4"].([]any)[0].(map[string]any)
		subnet["pools"] = []any{map[string]any{"pool": "192.0.2.10-192.0.2.20", "option-data": []any{map[string]any{"code": code, "data": "other.efi"}}}}
		base, _ = json.Marshal(root)
		request.BaseDigest, _ = CanonicalDigest(base)
		authorizations[0].BaseDigest = request.BaseDigest
		requireRejected(t, base, request, authorizations, now)
		request.Overlays = nil
		if _, err := Compose(base, request, nil, now); err != nil {
			t.Fatalf("empty overlay must preserve untouched pool configuration: %v", err)
		}
	}
	for _, pools := range []any{nil, "invalid", []any{map[string]any{"pool": "192.0.2.10-192.0.2.20"}}, []any{}} {
		base, request, authorizations, now := fixture(t)
		root, _, _ := decode(base)
		subnet := root["Dhcp4"].(map[string]any)["subnet4"].([]any)[0].(map[string]any)
		subnet["pools"] = pools
		base, _ = json.Marshal(root)
		request.BaseDigest, _ = CanonicalDigest(base)
		authorizations[0].BaseDigest = request.BaseDigest
		_, err := Compose(base, request, authorizations, now)
		if (err == nil) != emptyArray(pools) {
			t.Fatalf("unexpected pool acceptance %v: %v", pools, err)
		}
	}
}

func TestUnicodeSurrogatePreservation(t *testing.T) {
	for _, encoded := range []string{`\ud800`, `\ud801`, `\udfff`, `\ud800\u0041`, `\ud800\ud800`, `\ud800\\udc00`, `\ud800x`, `\ud800\udc00\udfff`} {
		for _, raw := range []string{`{"Dhcp4":{},"extra":"` + encoded + `"}`, `{"Dhcp4":{},"` + encoded + `":true}`} {
			if _, err := CanonicalDigest([]byte(raw)); err == nil {
				t.Fatalf("accepted lossy surrogate escape: %s", raw)
			}
			if _, err := Compose([]byte(raw), Request{Version: Version, Scope: "synthetic"}, nil, time.Now()); err == nil {
				t.Fatalf("empty overlay accepted lossy surrogate escape: %s", raw)
			}
		}
	}
	for _, encoded := range []string{`\ud800\udc00`, `\uDBFF\uDFFF`, `\ufffd`, "�", `\\ud800`, `\\\ud800\udc00`} {
		for _, raw := range []string{`{"Dhcp4":{},"extra":"` + encoded + `"}`, `{"Dhcp4":{},"` + encoded + `":true}`} {
			pin, err := CanonicalDigest([]byte(raw))
			if err != nil {
				t.Fatalf("rejected valid Unicode: %s: %v", raw, err)
			}
			result, err := Compose([]byte(raw), Request{Version: Version, Scope: "synthetic", BaseDigest: pin}, nil, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			var before, after any
			json.Unmarshal([]byte(raw), &before)
			json.Unmarshal(result, &after)
			beforeJSON, _ := json.Marshal(before)
			afterJSON, _ := json.Marshal(after)
			if !bytes.Equal(beforeJSON, afterJSON) {
				t.Fatalf("changed Unicode semantics: %s", raw)
			}
		}
	}
}
