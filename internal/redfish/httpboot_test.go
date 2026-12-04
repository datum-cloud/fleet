package redfish

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	bootUUID = "f4ae43d8-bead-01df-d311-000000000001"
	bootURI  = "https://192.0.2.10/boot/v1/ipxe.efi"
)

// quirkyBMC behaves like the AMI MegaRAC BMC observed on the MSI CX171-S4056:
// a Boot PATCH without BootSourceOverrideEnabled or BootSourceOverrideMode,
// or with a null HttpBootUri, is rejected with 400 and nothing applied.
type quirkyBMC struct {
	mu                    sync.Mutex
	enabled, target, mode string
	uri                   json.RawMessage
	bootNext              string
	bootOrder             []string
	etag                  int
	rejectNull            bool
	staleBeforePatch      bool
	lieAfterPatch         bool
	patches               []map[string]json.RawMessage
	certificates          map[string]string
	certificatesOutside   bool
	manufacturer, model   string
	noURI                 bool
	noETag                bool
	secureBoot            map[string]any
}

func newQuirkyBMC() *quirkyBMC {
	return &quirkyBMC{enabled: "Disabled", target: "None", mode: "UEFI", uri: json.RawMessage(`""`), bootNext: "Boot0001",
		bootOrder: []string{"Boot0000", "Boot0001", "Boot0002"}, etag: 1, rejectNull: true, manufacturer: "MSI", model: "CX171-S4056", certificates: map[string]string{}}
}

func (b *quirkyBMC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	path := strings.TrimSuffix(r.URL.Path, "/")
	system := "/redfish/v1/Systems/Self"
	if r.Method == http.MethodPatch && path == system {
		var body struct{ Boot map[string]json.RawMessage }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		b.patches = append(b.patches, body.Boot)
		if b.staleBeforePatch {
			b.etag++
		}
		if !b.noETag && r.Header.Get("If-Match") != b.tag() {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		_, hasEnabled := body.Boot["BootSourceOverrideEnabled"]
		_, hasMode := body.Boot["BootSourceOverrideMode"]
		if !hasEnabled || !hasMode || (b.rejectNull && string(body.Boot["HttpBootUri"]) == "null") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		set := func(key string, into *string) {
			if raw, ok := body.Boot[key]; ok {
				json.Unmarshal(raw, into)
			}
		}
		set("BootSourceOverrideEnabled", &b.enabled)
		set("BootSourceOverrideTarget", &b.target)
		set("BootSourceOverrideMode", &b.mode)
		if raw, ok := body.Boot["HttpBootUri"]; ok {
			b.uri = raw
		}
		if b.lieAfterPatch {
			b.uri = json.RawMessage(`"https://192.0.2.99/other.efi"`)
		}
		b.etag++
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	certs := system + "/Boot/Certificates"
	if b.certificatesOutside {
		certs = "/redfish/v1/Managers/Self/Certificates"
	}
	boot := map[string]any{"BootSourceOverrideEnabled": b.enabled, "BootSourceOverrideTarget": b.target, "BootSourceOverrideMode": b.mode,
		"BootNext": b.bootNext, "BootOrder": b.bootOrder, "Certificates": map[string]string{"@odata.id": certs},
		"BootSourceOverrideTarget@Redfish.AllowableValues":  []string{"None", "Pxe", "Hdd", "UefiHttp"},
		"BootSourceOverrideEnabled@Redfish.AllowableValues": []string{"Disabled", "Once", "Continuous"}}
	if !b.noURI {
		boot["HttpBootUri"] = b.uri
	}
	var members []any
	for id := range b.certificates {
		members = append(members, map[string]string{"@odata.id": certs + "/" + id})
	}
	docs := map[string]any{
		"/redfish/v1":         map[string]any{"Systems": map[string]string{"@odata.id": "/redfish/v1/Systems"}},
		"/redfish/v1/Systems": map[string]any{"Members": []any{map[string]string{"@odata.id": system}}},
		system: map[string]any{"@odata.id": system, "Id": "Self", "UUID": bootUUID, "PowerState": "On", "Manufacturer": b.manufacturer, "Model": b.model, "Boot": boot,
			"Actions": map[string]any{"#ComputerSystem.Reset": map[string]any{"target": system + "/Actions/ComputerSystem.Reset", "ResetType@Redfish.AllowableValues": []string{"On", "GracefulShutdown"}}}},
		certs: map[string]any{"Members": members},
	}
	for id, value := range b.certificates {
		docs[certs+"/"+id] = map[string]any{"Id": id, "CertificateString": value, "CertificateType": "PEM"}
	}
	if !b.noETag {
		docs[system].(map[string]any)["@odata.etag"] = b.tag()
	}
	if b.secureBoot != nil {
		docs[system].(map[string]any)["SecureBoot"] = map[string]string{"@odata.id": system + "/SecureBoot"}
		docs[system+"/SecureBoot"] = b.secureBoot
	}
	doc, ok := docs[path]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	json.NewEncoder(w).Encode(doc)
}

func anyBoot(BootSettings) bool { return true }

func (b *quirkyBMC) tag() string { return `W/"` + strconv.Itoa(b.etag) + `"` }

func (b *quirkyBMC) patchCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.patches)
}

func bootClient(t *testing.T, bmc *quirkyBMC) (*Client, System) {
	t.Helper()
	server := httptest.NewServer(bmc)
	t.Cleanup(server.Close)
	client, err := NewClient(server.URL, "operator", "synthetic-secret", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	system, err := client.Identify(context.Background(), Target{SystemID: "Self", SystemUUID: bootUUID})
	if err != nil {
		t.Fatal(err)
	}
	return client, system
}

func TestBootSettingsDistinguishesNullEmptyAndAbsent(t *testing.T) {
	for raw, want := range map[string]URIState{`null`: URINull, `""`: URIEmpty, `"` + bootURI + `"`: URIValue, "": URIAbsent} {
		bmc := newQuirkyBMC()
		bmc.uri, bmc.noURI = json.RawMessage(raw), raw == ""
		client, system := bootClient(t, bmc)
		settings, err := client.BootSettings(context.Background(), system)
		if err != nil || settings.URIState != want || settings.BootNext != "Boot0001" || len(settings.BootOrder) != 3 || settings.Manufacturer != "MSI" {
			t.Fatalf("%s: %+v %v", raw, settings, err)
		}
		if want == URIValue && settings.URI != bootURI {
			t.Fatalf("uri %q", settings.URI)
		}
	}
}

func TestSetHTTPBootOnceSendsOneCompletePatch(t *testing.T) {
	bmc := newQuirkyBMC()
	client, system := bootClient(t, bmc)
	if err := client.SetHTTPBootOnce(context.Background(), system, bootURI, anyBoot); err != nil {
		t.Fatal(err)
	}
	if bmc.patchCount() != 1 {
		t.Fatalf("%d patches", bmc.patchCount())
	}
	want := map[string]string{"BootSourceOverrideEnabled": `"Once"`, "BootSourceOverrideTarget": `"UefiHttp"`, "BootSourceOverrideMode": `"UEFI"`, "HttpBootUri": `"` + bootURI + `"`}
	if len(bmc.patches[0]) != len(want) {
		t.Fatalf("body %v", bmc.patches[0])
	}
	for key, value := range want {
		if string(bmc.patches[0][key]) != value {
			t.Fatalf("%s = %s", key, bmc.patches[0][key])
		}
	}
}

func TestClearHTTPBootQuirk(t *testing.T) {
	if HTTPBootURIClearStyle("MSI", "CX171-S4056") != ClearWithEmptyString || HTTPBootURIClearStyle("Other", "CX171-S4056") != ClearWithNull || HTTPBootURIClearStyle("MSI", "Other") != ClearWithNull {
		t.Fatal("quirk selected for the wrong System")
	}
	t.Run("null is a definite rejection and is not retried", func(t *testing.T) {
		bmc := newQuirkyBMC()
		bmc.enabled, bmc.target, bmc.uri = "Once", "UefiHttp", json.RawMessage(`"`+bootURI+`"`)
		client, system := bootClient(t, bmc)
		err := client.ClearHTTPBoot(context.Background(), system, ClearWithNull, anyBoot)
		var status Status
		if !errors.As(err, &status) || status.Code != http.StatusBadRequest || bmc.patchCount() != 1 || bmc.enabled != "Once" || string(bmc.uri) != `"`+bootURI+`"` {
			t.Fatalf("want one rejected PATCH with nothing applied: %v, %d patches", err, bmc.patchCount())
		}
	})
	t.Run("empty string clears", func(t *testing.T) {
		bmc := newQuirkyBMC()
		bmc.enabled, bmc.target, bmc.uri = "Once", "UefiHttp", json.RawMessage(`"`+bootURI+`"`)
		client, system := bootClient(t, bmc)
		if err := client.ClearHTTPBoot(context.Background(), system, ClearWithEmptyString, anyBoot); err != nil {
			t.Fatal(err)
		}
		body := bmc.patches[0]
		if bmc.patchCount() != 1 || string(body["HttpBootUri"]) != `""` || string(body["BootSourceOverrideEnabled"]) != `"Disabled"` || string(body["BootSourceOverrideTarget"]) != `"None"` || string(body["BootSourceOverrideMode"]) != `"UEFI"` {
			t.Fatalf("body %v", body)
		}
	})
	t.Run("null clears where accepted", func(t *testing.T) {
		bmc := newQuirkyBMC()
		bmc.rejectNull = false
		client, system := bootClient(t, bmc)
		if err := client.ClearHTTPBoot(context.Background(), system, ClearWithNull, anyBoot); err != nil || string(bmc.patches[0]["HttpBootUri"]) != "null" {
			t.Fatal(err, bmc.patches)
		}
	})
}

func TestBootPatchFailuresAreNotRetried(t *testing.T) {
	t.Run("stale precondition", func(t *testing.T) {
		bmc := newQuirkyBMC()
		bmc.staleBeforePatch = true
		client, system := bootClient(t, bmc)
		if err := client.SetHTTPBootOnce(context.Background(), system, bootURI, anyBoot); !errors.Is(err, ErrPrecondition) || bmc.patchCount() != 1 {
			t.Fatalf("%v after %d patches", err, bmc.patchCount())
		}
	})
	t.Run("read-back mismatch", func(t *testing.T) {
		bmc := newQuirkyBMC()
		bmc.lieAfterPatch = true
		client, system := bootClient(t, bmc)
		if err := client.SetHTTPBootOnce(context.Background(), system, bootURI, anyBoot); err == nil || bmc.patchCount() != 1 {
			t.Fatalf("%v after %d patches", err, bmc.patchCount())
		}
	})
}

func testCertificatePEM(t *testing.T) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(7), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(der)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), hex.EncodeToString(sum[:])
}

func TestBootCertificatesReadOnly(t *testing.T) {
	certificate, fingerprint := testCertificatePEM(t)
	bmc := newQuirkyBMC()
	bmc.certificates["1"] = certificate
	client, system := bootClient(t, bmc)
	got, err := client.BootCertificates(context.Background(), system)
	if err != nil || len(got) != 1 || got[0].SHA256 != fingerprint || bmc.patchCount() != 0 {
		t.Fatalf("%+v %v", got, err)
	}
	bmc.certificates["2"] = "not a certificate"
	if _, err := client.BootCertificates(context.Background(), system); err == nil {
		t.Fatal("accepted a malformed certificate")
	}
	delete(bmc.certificates, "2")
	bmc.certificatesOutside = true
	if _, err := client.BootCertificates(context.Background(), system); !errors.Is(err, ErrIdentity) {
		t.Fatalf("followed a collection outside the System: %v", err)
	}
}

func TestBootPatchSendsNothingUnlessOwnedAndGuarded(t *testing.T) {
	armed := func(b BootSettings) bool { return b.OverrideEnabled == "Disabled" && b.CarriesNoURI() }
	t.Run("foreign override", func(t *testing.T) {
		bmc := newQuirkyBMC()
		bmc.enabled, bmc.target = "Once", "Pxe"
		client, system := bootClient(t, bmc)
		if err := client.SetHTTPBootOnce(context.Background(), system, bootURI, armed); !errors.Is(err, ErrBootChanged) || bmc.patchCount() != 0 || bmc.target != "Pxe" {
			t.Fatalf("%v after %d patches, target %s", err, bmc.patchCount(), bmc.target)
		}
		if err := client.ClearHTTPBoot(context.Background(), system, ClearWithEmptyString, func(b BootSettings) bool { return b.URI == bootURI }); !errors.Is(err, ErrBootChanged) || bmc.patchCount() != 0 {
			t.Fatalf("restore overwrote a foreign override: %v after %d patches", err, bmc.patchCount())
		}
	})
	t.Run("no etag", func(t *testing.T) {
		bmc := newQuirkyBMC()
		bmc.noETag = true
		client, system := bootClient(t, bmc)
		if err := client.SetHTTPBootOnce(context.Background(), system, bootURI, armed); !errors.Is(err, ErrUnguarded) || bmc.patchCount() != 0 {
			t.Fatalf("%v after %d patches", err, bmc.patchCount())
		}
	})
	t.Run("if-match is the guarded read's etag", func(t *testing.T) {
		bmc := newQuirkyBMC()
		client, system := bootClient(t, bmc)
		var seen string
		owns := func(b BootSettings) bool { seen = b.etag; return armed(b) }
		if err := client.SetHTTPBootOnce(context.Background(), system, bootURI, owns); err != nil || seen != `W/"1"` {
			t.Fatalf("%v, guarded etag %q", err, seen)
		}
	})
}

func TestSecureBootReadOnly(t *testing.T) {
	yes, no := true, false
	for _, c := range []struct {
		doc  map[string]any
		want string
	}{
		{nil, SecureBootUnreported},
		{map[string]any{"SecureBootEnable": no, "SecureBootCurrentBoot": "Disabled"}, SecureBootDisabled},
		{map[string]any{"SecureBootEnable": yes, "SecureBootCurrentBoot": "Disabled"}, SecureBootEnabled},
		{map[string]any{"SecureBootEnable": no, "SecureBootCurrentBoot": "Enabled"}, SecureBootEnabled},
		{map[string]any{}, SecureBootUnreported},
	} {
		bmc := newQuirkyBMC()
		bmc.secureBoot = c.doc
		client, system := bootClient(t, bmc)
		got, err := client.SecureBoot(context.Background(), system)
		if err != nil || got != c.want || bmc.patchCount() != 0 {
			t.Fatalf("%v: %q %v", c.doc, got, err)
		}
	}
}
