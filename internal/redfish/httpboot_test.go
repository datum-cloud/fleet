package redfish

import (
	"bytes"
	"cmp"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	bootUUID = "0e1d2c3b-bead-4687-9a8b-000000000001"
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
	rejectEmpty           bool
	partialOnReject       bool
	staleBeforePatch      bool
	lieAfterPatch         bool
	patches               []map[string]json.RawMessage
	certificates          map[string]string
	certificatesOutside   bool
	manufacturer, model   string
	noURI                 bool
	noETag                bool
	// power, when set, replaces the reported PowerState On. onlyEnabled
	// applies only BootSourceOverrideEnabled of a Boot PATCH.
	power       string
	onlyEnabled bool
	secureBoot  map[string]any
	// requireOwner refuses a certificate POST without Oem.Ami.OwnerGuid, as
	// the AMI MegaRAC BMC does. rejectPost answers every POST with it.
	requireOwner bool
	rejectPost   int
	posts        []map[string]any
	// owners is the Oem.Ami.OwnerGuid each certificate was enrolled under.
	owners   map[string]string
	pageSize int
	// ownerStatus and ownerBody, when set, replace the answer to a POST
	// that carries no owner GUID.
	ownerStatus      int
	ownerBody        []byte
	deletes          []string
	bodyless         map[string]map[string]any
	renumber         bool
	stageDelete      int
	stageBody        string
	rejectID         string
	memberETags      bool
	onMember         func(id string)
	rejectDelete     int
	rejectDeleteBody []byte
	// allowedModes, when set, are the BootSourceOverrideMode values the BMC
	// advertises. noMode reports a null BootSourceOverrideMode while the
	// override has that Enabled value.
	allowedModes []string
	noMode       func(enabled string) bool

	downAfterPatch, down, appliedStatus int

	refuseStatus int
	refuseBody   string
}

// amiOwnerMissing is the body an MSI CX171-S4056's AMI MegaRAC BMC answered,
// with HTTP 400, to a boot certificate POST that carried no owner GUID.
//
//go:embed testdata/ami-owner-guid-missing.json
var amiOwnerMissing []byte

// amiVendorOwner is the owner GUID of the certificate that BMC shipped with.
const amiVendorOwner = "FE9C6606-8B49-44A3-8B6B-DEA3A0E0324D"

func newQuirkyBMC() *quirkyBMC {
	return &quirkyBMC{enabled: "Disabled", target: "None", mode: "UEFI", uri: json.RawMessage(`""`), bootNext: "Boot0001",
		bootOrder: []string{"Boot0000", "Boot0001", "Boot0002"}, etag: 1, rejectNull: true, manufacturer: "MSI", model: "CX171-S4056", certificates: map[string]string{}, owners: map[string]string{}}
}

func (b *quirkyBMC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	path := strings.TrimSuffix(r.URL.Path, "/")
	system := "/redfish/v1/Systems/Self"
	if r.Method == http.MethodGet && path == system && b.down != 0 {
		if b.down < 0 {
			conn, _, _ := w.(http.Hijacker).Hijack()
			_ = conn.Close()
			return
		}
		w.WriteHeader(b.down)
		return
	}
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
		if b.refuseStatus != 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(b.refuseStatus)
			w.Write([]byte(b.refuseBody))
			return
		}
		_, hasEnabled := body.Boot["BootSourceOverrideEnabled"]
		_, hasMode := body.Boot["BootSourceOverrideMode"]
		if !hasEnabled || !hasMode || (b.rejectNull && string(body.Boot["HttpBootUri"]) == "null") || (b.rejectEmpty && string(body.Boot["HttpBootUri"]) == `""`) {
			if raw, ok := body.Boot["HttpBootUri"]; ok && b.partialOnReject {
				b.uri = raw
				b.etag++
			}
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		set := func(key string, into *string) {
			if raw, ok := body.Boot[key]; ok {
				json.Unmarshal(raw, into)
			}
		}
		set("BootSourceOverrideEnabled", &b.enabled)
		if !b.onlyEnabled {
			set("BootSourceOverrideTarget", &b.target)
			set("BootSourceOverrideMode", &b.mode)
			if raw, ok := body.Boot["HttpBootUri"]; ok {
				b.uri = raw
			}
		}
		if b.lieAfterPatch {
			b.uri = json.RawMessage(`"https://192.0.2.99/other.efi"`)
		}
		b.etag++
		b.down = b.downAfterPatch
		if b.appliedStatus != 0 {
			w.WriteHeader(b.appliedStatus)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method == http.MethodPost && path == system+"/Boot/Certificates" {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		b.posts = append(b.posts, body)
		if b.rejectPost != 0 {
			w.WriteHeader(b.rejectPost)
			return
		}
		oem, _ := body["Oem"].(map[string]any)
		ami, _ := oem["Ami"].(map[string]any)
		owner, _ := ami["OwnerGuid"].(string)
		if b.requireOwner && owner == "" {
			status, refusal := http.StatusBadRequest, amiOwnerMissing
			if b.ownerStatus != 0 {
				status, refusal = b.ownerStatus, b.ownerBody
			}
			w.Header().Set("Server", "AMI MegaRAC Redfish Service")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			w.Write(refusal)
			return
		}
		id := strconv.Itoa(len(b.certificates) + 1)
		b.certificates[id], _ = body["CertificateString"].(string)
		created := map[string]any{"@odata.id": system + "/Boot/Certificates/" + id, "Id": id, "CertificateString": b.certificates[id], "CertificateType": "PEM"}
		if owner != "" {
			b.owners[id] = strings.ToUpper(owner)
			created["Oem"] = map[string]any{"Ami": map[string]string{"OwnerGuid": b.owners[id]}}
		}
		w.Header().Set("Location", system+"/Boot/Certificates/"+id)
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(created)
		return
	}
	if r.Method == http.MethodDelete && strings.HasPrefix(path, system+"/Boot/Certificates/") {
		id := strings.TrimPrefix(path, system+"/Boot/Certificates/")
		b.deletes = append(b.deletes, id)
		if _, ok := b.certificates[id]; !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if match := r.Header.Get("If-Match"); match != "" && match != b.memberTag(id) {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		if b.stageDelete != 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(b.stageDelete)
			w.Write([]byte(b.stageBody))
			return
		}
		if b.rejectDelete != 0 && (b.rejectID == "" || b.rejectID == id) {
			if b.rejectDeleteBody != nil {
				w.Header().Set("Server", "AMI MegaRAC Redfish Service")
				w.Header().Set("Content-Type", "application/json")
			}
			w.WriteHeader(b.rejectDelete)
			w.Write(b.rejectDeleteBody)
			return
		}
		delete(b.certificates, id)
		delete(b.owners, id)
		if b.renumber {
			for n, _ := strconv.Atoi(id); b.certificates[strconv.Itoa(n+1)] != ""; n++ {
				b.certificates[strconv.Itoa(n)] = b.certificates[strconv.Itoa(n+1)]
				delete(b.certificates, strconv.Itoa(n+1))
			}
		}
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
	if b.noMode != nil && b.noMode(b.enabled) {
		boot["BootSourceOverrideMode"] = nil
	}
	if b.allowedModes != nil {
		boot["BootSourceOverrideMode@Redfish.AllowableValues"] = b.allowedModes
	}
	if !b.noURI {
		boot["HttpBootUri"] = b.uri
	}
	// The collection is the shape the AMI BMC serves: Members and their
	// count, and no Actions. pageSize splits it into nextLink pages.
	ids := slices.Sorted(maps.Keys(b.certificates))
	skip, _ := strconv.Atoi(r.URL.Query().Get("$skip"))
	skip = min(max(skip, 0), len(ids))
	page := ids[skip:]
	collection := map[string]any{"@odata.id": certs, "Members@odata.count": len(ids)}
	if b.pageSize > 0 && len(page) > b.pageSize {
		page = page[:b.pageSize]
		collection["Members@odata.nextLink"] = certs + "?$skip=" + strconv.Itoa(skip+b.pageSize)
	}
	members := []any{}
	for _, id := range page {
		members = append(members, map[string]string{"@odata.id": certs + "/" + id})
	}
	collection["Members"] = members
	docs := map[string]any{
		"/redfish/v1":         map[string]any{"Systems": map[string]string{"@odata.id": "/redfish/v1/Systems"}},
		"/redfish/v1/Systems": map[string]any{"Members": []any{map[string]string{"@odata.id": system}}},
		system: map[string]any{"@odata.id": system, "Id": "Self", "UUID": bootUUID, "PowerState": cmp.Or(b.power, "On"), "Manufacturer": b.manufacturer, "Model": b.model, "Boot": boot,
			"Actions": map[string]any{"#ComputerSystem.Reset": map[string]any{"target": system + "/Actions/ComputerSystem.Reset", "ResetType@Redfish.AllowableValues": []string{"On", "GracefulShutdown"}}}},
		certs: collection,
	}
	for id, value := range b.certificates {
		member := map[string]any{"@odata.id": certs + "/" + id, "Id": id, "CertificateString": value, "CertificateType": "PEM"}
		if owner := b.owners[id]; owner != "" {
			member["Oem"] = map[string]any{"Ami": map[string]string{"OwnerGuid": owner}}
		}
		if shown := b.bodyless[id]; shown != nil {
			delete(member, "CertificateString")
			maps.Copy(member, shown)
		}
		docs[certs+"/"+id] = member
	}
	if !b.noETag {
		docs[system].(map[string]any)["@odata.etag"] = b.tag()
	}
	if b.secureBoot != nil {
		docs[system].(map[string]any)["SecureBoot"] = map[string]string{"@odata.id": system + "/SecureBoot"}
		docs[system+"/SecureBoot"] = b.secureBoot
	}
	if b.memberETags {
		for id := range b.certificates {
			docs[certs+"/"+id].(map[string]any)["@odata.etag"] = b.memberTag(id)
		}
	}
	if id, ok := strings.CutPrefix(path, certs+"/"); ok && b.onMember != nil {
		defer b.onMember(id)
	}
	doc, ok := docs[path]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	json.NewEncoder(w).Encode(doc)
}

func (b *quirkyBMC) memberTag(id string) string {
	sum := sha256.Sum256([]byte(id + b.certificates[id]))
	return `"` + hex.EncodeToString(sum[:4]) + `"`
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
	for _, manufacturer := range []string{"MSI", "Micro-Star International Co., Ltd.", " micro-star international co., ltd. "} {
		if HTTPBootURIClearStyle(manufacturer, "CX171-S4056") != ClearWithEmptyString {
			t.Fatalf("quirk not selected for %q", manufacturer)
		}
	}
	if HTTPBootURIClearStyle("Other", "CX171-S4056") != ClearWithNull || HTTPBootURIClearStyle("MSI", "Other") != ClearWithNull || HTTPBootURIClearStyle("Micro-Star International Co., Ltd.", "Other") != ClearWithNull || HTTPBootURIClearStyle("Micro-Star", "CX171-S4056") != ClearWithNull {
		t.Fatal("quirk selected for the wrong System")
	}
	t.Run("null refused with 400 is cleared with the empty string", func(t *testing.T) {
		bmc := newQuirkyBMC()
		bmc.manufacturer = "Micro-Star International Co., Ltd. (renamed)"
		bmc.enabled, bmc.target, bmc.uri = "Once", "UefiHttp", json.RawMessage(`"`+bootURI+`"`)
		client, system := bootClient(t, bmc)
		settings, err := client.BootSettings(context.Background(), system)
		if err != nil || HTTPBootURIClearStyle(settings.Manufacturer, settings.Model) != ClearWithNull {
			t.Fatalf("want null chosen for an unknown manufacturer: %v", err)
		}
		if err := client.ClearHTTPBoot(context.Background(), system, ClearWithNull, anyBoot); err != nil {
			t.Fatal(err)
		}
		if bmc.patchCount() != 2 || string(bmc.patches[0]["HttpBootUri"]) != "null" || string(bmc.patches[1]["HttpBootUri"]) != `""` || bmc.enabled != "Disabled" || string(bmc.uri) != `""` {
			t.Fatalf("want null then the empty string, cleared: %v, enabled %s, uri %s", bmc.patches, bmc.enabled, bmc.uri)
		}
	})
	t.Run("empty string refused with 400 is cleared with null", func(t *testing.T) {
		bmc := newQuirkyBMC()
		bmc.rejectNull, bmc.rejectEmpty = false, true
		bmc.enabled, bmc.target, bmc.uri = "Once", "UefiHttp", json.RawMessage(`"`+bootURI+`"`)
		client, system := bootClient(t, bmc)
		if err := client.ClearHTTPBoot(context.Background(), system, ClearWithEmptyString, anyBoot); err != nil {
			t.Fatal(err)
		}
		if bmc.patchCount() != 2 || string(bmc.patches[1]["HttpBootUri"]) != "null" || bmc.enabled != "Disabled" || string(bmc.uri) != "null" {
			t.Fatalf("want the empty string then null, cleared: %v, enabled %s, uri %s", bmc.patches, bmc.enabled, bmc.uri)
		}
	})
	t.Run("both forms refused leaves the override and reports both", func(t *testing.T) {
		bmc := newQuirkyBMC()
		bmc.rejectEmpty = true
		bmc.enabled, bmc.target, bmc.uri = "Once", "UefiHttp", json.RawMessage(`"`+bootURI+`"`)
		client, system := bootClient(t, bmc)
		err := client.ClearHTTPBoot(context.Background(), system, ClearWithNull, anyBoot)
		var status Status
		if !errors.As(err, &status) || status.Code != http.StatusBadRequest || bmc.patchCount() != 2 || bmc.enabled != "Once" || string(bmc.uri) != `"`+bootURI+`"` {
			t.Fatalf("want two refused PATCHes with nothing applied: %v, %d patches", err, bmc.patchCount())
		}
		if !strings.Contains(err.Error(), "Null") || !strings.Contains(err.Error(), "Empty") {
			t.Fatalf("error names neither form: %v", err)
		}
	})
	t.Run("a refusal that applied part of the clear is reported as a refusal", func(t *testing.T) {
		bmc := newQuirkyBMC()
		bmc.partialOnReject = true
		bmc.enabled, bmc.target, bmc.uri = "Once", "UefiHttp", json.RawMessage(`"`+bootURI+`"`)
		client, system := bootClient(t, bmc)
		err := client.ClearHTTPBoot(context.Background(), system, ClearWithNull, func(b BootSettings) bool { return b.URI == bootURI })
		var status Status
		if errors.Is(err, ErrBootChanged) || !errors.As(err, &status) || status.Code != http.StatusBadRequest || bmc.patchCount() != 1 || bmc.enabled != "Once" {
			t.Fatalf("want the 400 reported and no retry sent: %v after %d patches, enabled %s", err, bmc.patchCount(), bmc.enabled)
		}
		if !strings.Contains(err.Error(), "may still be armed") {
			t.Fatalf("error does not say the override may still be armed: %v", err)
		}
	})
	t.Run("a retry is not sent once the override is no longer owned", func(t *testing.T) {
		bmc := newQuirkyBMC()
		bmc.enabled, bmc.target, bmc.uri = "Once", "UefiHttp", json.RawMessage(`"`+bootURI+`"`)
		client, system := bootClient(t, bmc)
		reads := 0
		err := client.ClearHTTPBoot(context.Background(), system, ClearWithNull, func(BootSettings) bool { reads++; return reads == 1 })
		var status Status
		if errors.Is(err, ErrBootChanged) || !errors.As(err, &status) || bmc.patchCount() != 1 || bmc.enabled != "Once" {
			t.Fatalf("want the retry refused before it is sent: %v, %d patches", err, bmc.patchCount())
		}
	})
	t.Run("a refusal other than 400 is not retried", func(t *testing.T) {
		bmc := newQuirkyBMC()
		bmc.staleBeforePatch = true
		bmc.enabled, bmc.target, bmc.uri = "Once", "UefiHttp", json.RawMessage(`"`+bootURI+`"`)
		client, system := bootClient(t, bmc)
		if err := client.ClearHTTPBoot(context.Background(), system, ClearWithEmptyString, anyBoot); !errors.Is(err, ErrPrecondition) || bmc.patchCount() != 1 {
			t.Fatalf("want one PATCH refused on its precondition: %v, %d patches", err, bmc.patchCount())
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

// A BMC that reports no override mode while the override is disabled, as the
// MSI CX171-S4056's does, offers a UEFI override when it allows one, is armed
// only once it reads back UEFI, and reads cleared again without a mode.
func TestBootModeUnreportedWhileDisabled(t *testing.T) {
	newBMC := func() *quirkyBMC {
		bmc := newQuirkyBMC()
		bmc.manufacturer, bmc.uri = "Micro-Star International Co., Ltd.", json.RawMessage(`null`)
		bmc.allowedModes, bmc.noMode = []string{"Legacy", "UEFI"}, func(enabled string) bool { return enabled == "Disabled" }
		return bmc
	}
	bmc := newBMC()
	client, system := bootClient(t, bmc)
	settings, err := client.BootSettings(context.Background(), system)
	if err != nil || settings.OverrideMode != "" || !settings.UEFIOverride() || !Cleared(settings) || !system.OffersUEFIOverride() || system.BootMode != "" {
		t.Fatalf("%+v %v", settings, err)
	}
	if err := client.SetHTTPBootOnce(context.Background(), system, bootURI, anyBoot); err != nil {
		t.Fatal(err)
	}
	style := HTTPBootURIClearStyle(settings.Manufacturer, settings.Model)
	if err := client.ClearHTTPBoot(context.Background(), system, style, anyBoot); err != nil || bmc.patchCount() != 2 || string(bmc.patches[1]["HttpBootUri"]) != `""` {
		t.Fatalf("%v after %d patches", err, bmc.patchCount())
	}
	if settings, err := client.BootSettings(context.Background(), system); err != nil || settings.OverrideMode != "" || !Cleared(settings) {
		t.Fatalf("after the restore %+v %v", settings, err)
	}
	t.Run("an arm that reads back no mode is not armed", func(t *testing.T) {
		bmc := newBMC()
		bmc.noMode = func(string) bool { return true }
		client, system := bootClient(t, bmc)
		if err := client.SetHTTPBootOnce(context.Background(), system, bootURI, anyBoot); err == nil || bmc.patchCount() != 1 {
			t.Fatalf("%v after %d patches", err, bmc.patchCount())
		}
	})
}

func TestClearedAcceptsUEFIOrNoMode(t *testing.T) {
	for mode, want := range map[string]bool{"UEFI": true, "": true, "Legacy": false} {
		for _, uri := range []URIState{URINull, URIEmpty} {
			if got := Cleared(BootSettings{OverrideEnabled: "Disabled", OverrideTarget: "None", OverrideMode: mode, URIState: uri}); got != want {
				t.Fatalf("mode %q, URI %s: cleared %v", mode, uri, got)
			}
		}
	}
	if Cleared(BootSettings{OverrideEnabled: "Once", OverrideTarget: "UefiHttp", URIState: URIEmpty}) || Cleared(BootSettings{OverrideEnabled: "Disabled", URIState: URIValue, URI: bootURI}) {
		t.Fatal("a pending override or URI read as cleared")
	}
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

func TestSetHTTPBootOnceUnverified(t *testing.T) {
	for name, test := range map[string]struct {
		down, applied int
		unverified    bool
		status        int
	}{
		"read 500":            {down: http.StatusInternalServerError, unverified: true},
		"read 503":            {down: http.StatusServiceUnavailable, unverified: true},
		"read dropped":        {down: -1, unverified: true},
		"read 404":            {down: http.StatusNotFound, status: http.StatusNotFound},
		"read 401":            {down: http.StatusUnauthorized},
		"patch 500":           {down: http.StatusInternalServerError, applied: http.StatusInternalServerError, status: http.StatusInternalServerError},
		"patch 500, readable": {applied: http.StatusInternalServerError, status: http.StatusInternalServerError},
	} {
		t.Run(name, func(t *testing.T) {
			bmc := newQuirkyBMC()
			bmc.downAfterPatch, bmc.appliedStatus = test.down, test.applied
			client, system := bootClient(t, bmc)
			err := client.SetHTTPBootOnce(context.Background(), system, bootURI, anyBoot)
			if err == nil || errors.Is(err, ErrUnverified) != test.unverified || bmc.patchCount() != 1 {
				t.Fatalf("%v after %d patches", err, bmc.patchCount())
			}
			var status Status
			if test.status != 0 && (!errors.As(err, &status) || status.Code != test.status) {
				t.Fatalf("%v, want HTTP %d", err, test.status)
			}
		})
	}
}

func TestRestoreBootOrderOnABMCThatRefusesIt(t *testing.T) {
	answer := func(messages ...string) string {
		return `{"error":{"code":"Base.1.10.GeneralError","message":"See ExtendedInfo.","@Message.ExtendedInfo":[` + strings.Join(messages, ",") + `]}}`
	}
	const unknown = `{"MessageId":"Base.1.10.PropertyUnknown","Message":"The property BootOrder is not in the list of valid properties for the resource.","MessageArgs":["BootOrder"],"RelatedProperties":["BootOrder"]}`
	for name, test := range map[string]struct {
		status  int
		body    string
		refused bool
	}{
		"unknown property":       {400, answer(unknown), true},
		"argument":               {400, answer(`{"MessageId":"Base.1.18.PropertyUnknown","MessageArgs":["BootOrder"]}`), true},
		"related property":       {400, answer(`{"MessageId":"Base.1.18.PropertyNotWritable","RelatedProperties":["#/Boot/BootOrder"]}`), true},
		"two such messages":      {400, answer(`{"MessageId":"Base.1.18.PropertyUnknown","MessageArgs":["Boot"]}`, unknown), true},
		"beside resource in use": {400, answer(unknown, `{"MessageId":"Base.1.10.ResourceInUse"}`), false},
		"after locked in POST":   {400, answer(`{"MessageId":"Oem.1.0.LockedDuringPOST"}`, unknown), false},
		"another property":       {400, answer(`{"MessageId":"Base.1.10.PropertyUnknown","MessageArgs":["AliasBootOrder"],"RelatedProperties":["#/Boot/AliasBootOrder"]}`), false},
		"an echoed body":         {400, answer(`{"MessageId":"Base.1.10.PropertyUnknown","Message":"{\"Boot\":{\"BootOrder\":[]}}","MessageArgs":["{\"Boot\":{\"BootOrder\":[]}}"]}`), false},
		"another message":        {400, answer(`{"MessageId":"Base.1.10.PropertyValueNotInList","MessageArgs":["BootOrder"]}`), false},
		"no messages":            {400, answer(), false},
		"no body":                {400, "", false},
		"forbidden":              {403, answer(unknown), false},
		"server error":           {500, answer(unknown), false},
	} {
		t.Run(name, func(t *testing.T) {
			bmc := newQuirkyBMC()
			bmc.refuseStatus, bmc.refuseBody = test.status, test.body
			client, system := bootClient(t, bmc)
			owns := func(BootSettings) bool { return true }
			err := client.RestoreBootOrder(context.Background(), system, []string{"Boot0001", "Boot0000", "Boot0002"}, owns)
			var status Status
			if errors.Is(err, ErrBootOrderRefused) != test.refused || !errors.As(err, &status) || status.Code != test.status || bmc.patchCount() != 1 {
				t.Fatalf("%v after %d PATCHes", err, bmc.patchCount())
			}
			if err := client.SetHTTPBootOnce(context.Background(), system, bootURI, owns); err == nil || errors.Is(err, ErrBootOrderRefused) {
				t.Fatalf("a refused arm = %v", err)
			}
		})
	}
}

func TestUnrenderable(t *testing.T) {
	for err, want := range map[error]bool{
		Status{500}: true, Status{503}: true, errTransport: true, fmt.Errorf("wrapped: %w", Status{502}): true,
		Status{400}: false, Status{404}: false, Status{401}: false, ErrPrecondition: false, ErrIdentity: false, ErrBootChanged: false, ErrUnguarded: false, nil: false,
	} {
		if Unrenderable(err) != want {
			t.Errorf("Unrenderable(%v) = %v", err, !want)
		}
	}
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
	// A member that is not exactly one PEM certificate carries no SHA256.
	// It does not hide the others.
	bmc.certificates["2"], bmc.certificates["3"] = "not a certificate", certificate+certificate
	got, err = client.BootCertificates(context.Background(), system)
	if err != nil || len(got) != 3 || got[0].SHA256 != fingerprint || got[1].SHA256 != "" || got[2].SHA256 != "" {
		t.Fatalf("beside members that are not one certificate: %+v %v", got, err)
	}
	delete(bmc.certificates, "2")
	delete(bmc.certificates, "3")
	// A certificate on a later page is still found.
	second, secondFingerprint := testCertificatePEM(t)
	third, thirdFingerprint := testCertificatePEM(t)
	bmc.certificates["2"], bmc.certificates["3"], bmc.pageSize = second, third, 1
	got, err = client.BootCertificates(context.Background(), system)
	if err != nil || len(got) != 3 || got[1].SHA256 != secondFingerprint || got[2].SHA256 != thirdFingerprint {
		t.Fatalf("across pages: %+v %v", got, err)
	}
	// A collection the read cannot finish is an error, never a short list.
	for id := 4; id <= maxBootCertificatePages+1; id++ {
		bmc.certificates[strconv.Itoa(id)] = certificate
	}
	if got, err := client.BootCertificates(context.Background(), system); err == nil {
		t.Fatalf("a collection past the page bound read as %d certificates", len(got))
	}
	bmc.pageSize = 0
	for id := 1; id <= maxBootCertificates+1; id++ {
		bmc.certificates[strconv.Itoa(id)] = certificate
	}
	if got, err := client.BootCertificates(context.Background(), system); err == nil {
		t.Fatalf("a collection past the member bound read as %d certificates", len(got))
	}
	bmc.certificates = map[string]string{"1": certificate}
	bmc.certificatesOutside = true
	if _, err := client.BootCertificates(context.Background(), system); !errors.Is(err, ErrIdentity) {
		t.Fatalf("followed a collection outside the System: %v", err)
	}
}

func (b *quirkyBMC) certificatePosts() []map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]map[string]any(nil), b.posts...)
}

// The standard body enrolls the certificate on a BMC that takes it. A BMC
// that answers PropertyMissing for Oem/Ami/OwnerGuid is sent the body once
// more with Fleet's owner GUID. The certificate already enrolled stays.
func TestEnrollBootCertificate(t *testing.T) {
	vendor, vendorFingerprint := testCertificatePEM(t)
	root, fingerprint := testCertificatePEM(t)
	for name, requireOwner := range map[string]bool{"standard": false, "ami-owner": true} {
		t.Run(name, func(t *testing.T) {
			bmc := newQuirkyBMC()
			bmc.certificates["1"], bmc.owners["1"], bmc.requireOwner = vendor, amiVendorOwner, requireOwner
			client, system := bootClient(t, bmc)
			owner, err := client.EnrollBootCertificate(context.Background(), system, root)
			if err != nil || owner != requireOwner {
				t.Fatalf("owner %v, %v", owner, err)
			}
			posts := bmc.certificatePosts()
			if first := posts[0]; len(first) != 2 || first["CertificateType"] != "PEM" || strings.TrimSpace(first["CertificateString"].(string)) != strings.TrimSpace(root) {
				t.Fatalf("the first POST is not the standard body: %v", first)
			}
			want := 1
			if requireOwner {
				want = 2
				ami := posts[1]["Oem"].(map[string]any)["Ami"].(map[string]any)
				if len(posts[1]) != 3 || ami["OwnerGuid"] != BootCertificateOwner || posts[1]["CertificateString"] != posts[0]["CertificateString"] {
					t.Fatalf("the retry = %v", posts[1])
				}
			}
			if len(posts) != want || bmc.patchCount() != 0 {
				t.Fatalf("%d POSTs, %d PATCHes", len(posts), bmc.patchCount())
			}
			// The vendor's entry keeps its own owner, and Fleet's is told
			// from it by the owner the BMC echoes.
			if bmc.owners["1"] != amiVendorOwner || (requireOwner && bmc.owners["2"] != BootCertificateOwner) || (!requireOwner && bmc.owners["2"] != "") {
				t.Fatalf("owners = %v", bmc.owners)
			}
			got, err := client.BootCertificates(context.Background(), system)
			if err != nil || len(got) != 2 {
				t.Fatalf("%+v %v", got, err)
			}
			fingerprints := []string{got[0].SHA256, got[1].SHA256}
			if !slices.Contains(fingerprints, fingerprint) || !slices.Contains(fingerprints, vendorFingerprint) {
				t.Fatalf("certificates after the enrollment = %v", fingerprints)
			}
		})
	}
}

// Any other refusal is returned after one POST, and a body that is not one
// certificate, or a System without Boot.Certificates, sends nothing.
func TestEnrollBootCertificateRetriesNothingElse(t *testing.T) {
	root, _ := testCertificatePEM(t)
	for _, code := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusMethodNotAllowed, http.StatusInternalServerError} {
		bmc := newQuirkyBMC()
		bmc.rejectPost, bmc.requireOwner = code, true
		client, system := bootClient(t, bmc)
		owner, err := client.EnrollBootCertificate(context.Background(), system, root)
		var status Status
		if !errors.As(err, &status) || status.Code != code || owner || len(bmc.certificatePosts()) != 1 {
			t.Fatalf("HTTP %d: owner %v, %v after %d POSTs", code, owner, err, len(bmc.certificatePosts()))
		}
	}
	// A failure before the POST says nothing was sent. An answer to the
	// POST never does.
	bmc := newQuirkyBMC()
	client, system := bootClient(t, bmc)
	for _, body := range []string{"", "not a certificate", root + root} {
		if _, err := client.EnrollBootCertificate(context.Background(), system, body); !errors.Is(err, ErrNotSent) || len(bmc.certificatePosts()) != 0 {
			t.Fatalf("%q: %v after %d POSTs", body, err, len(bmc.certificatePosts()))
		}
	}
	bmc.certificatesOutside = true
	if _, err := client.EnrollBootCertificate(context.Background(), system, root); !errors.Is(err, ErrIdentity) || !errors.Is(err, ErrNotSent) || len(bmc.certificatePosts()) != 0 {
		t.Fatalf("a collection outside the System: %v", err)
	}
	bmc = newQuirkyBMC()
	bmc.rejectPost = http.StatusInternalServerError
	client, system = bootClient(t, bmc)
	if _, err := client.EnrollBootCertificate(context.Background(), system, root); err == nil || errors.Is(err, ErrNotSent) || len(bmc.certificatePosts()) != 1 {
		t.Fatalf("a refused POST = %v after %d POSTs", err, len(bmc.certificatePosts()))
	}
	if BootCertificateOwner != "BD3E4FBD-506A-4E41-9DB1-1E20ED75F321" {
		t.Fatal("the owner GUID Fleet enrolls under must not change")
	}
}

func (b *quirkyBMC) certificateDeletes() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.deletes...)
}

func TestRemoveBootCertificateDeletesOnlyTheFingerprint(t *testing.T) {
	vendor, vendorFingerprint := testCertificatePEM(t)
	root, _ := testCertificatePEM(t)
	bmc := newQuirkyBMC()
	bmc.certificates["1"], bmc.owners["1"] = vendor, amiVendorOwner
	bmc.certificates["2"], bmc.owners["2"] = root, BootCertificateOwner
	bmc.certificates["3"] = "not a certificate"
	bmc.certificates["4"] = root
	bmc.pageSize = 1
	client, system := bootClient(t, bmc)
	removed, err := client.RemoveBootCertificate(context.Background(), system, root)
	if err != nil || removed.Deleted != 2 || !slices.Equal(bmc.certificateDeletes(), []string{"4", "2"}) || bmc.patchCount() != 0 || len(bmc.certificatePosts()) != 0 {
		t.Fatalf("removed %+v, %v, DELETEs %v", removed, err, bmc.certificateDeletes())
	}
	got, err := client.BootCertificates(context.Background(), system)
	if err != nil || len(got) != 2 || got[0].SHA256 != vendorFingerprint || bmc.owners["1"] != amiVendorOwner || bmc.certificates["3"] != "not a certificate" {
		t.Fatalf("left %+v %v", got, err)
	}
	if removed, err := client.RemoveBootCertificate(context.Background(), system, root); err != nil || removed.Deleted != 0 || len(bmc.certificateDeletes()) != 2 {
		t.Fatalf("a second removal = %+v, %v, DELETEs %v", removed, err, bmc.certificateDeletes())
	}
}

func TestFindBootRoot(t *testing.T) {
	root, sha := testCertificatePEM(t)
	other, _ := testCertificatePEM(t)
	digest := func(hash crypto.Hash, certificate string) string {
		block, _ := pem.Decode([]byte(certificate))
		sum := hash.New()
		sum.Write(block.Bytes)
		return hex.EncodeToString(sum.Sum(nil))
	}
	colons := func(value string) string {
		return strings.ToUpper(strings.TrimSuffix(regexp.MustCompile("..").ReplaceAllString(value, "$0:"), ":"))
	}
	shown := func(fingerprint, algorithm string) map[string]any {
		return map[string]any{"Fingerprint": fingerprint, "FingerprintHashAlgorithm": algorithm, "Subject": map[string]string{"CommonName": "same"}}
	}
	withBody := func(body string, member map[string]any) map[string]any {
		member["CertificateString"] = body
		return member
	}
	withType := func(kind string, member map[string]any) map[string]any {
		member["CertificateType"] = kind
		return member
	}
	same, different, unknown := BootRootListing{Copies: 1}, BootRootListing{}, BootRootListing{Unidentified: 1}
	for name, test := range map[string]struct {
		member map[string]any
		want   BootRootListing
	}{
		"TPM SHA-1 with colons":            {shown(colons(digest(crypto.SHA1, root)), "TPM_ALG_SHA1"), same},
		"SHA-256":                          {shown(sha, "TPM_ALG_SHA256"), same},
		"SHA-384":                          {shown(digest(crypto.SHA384, root), "SHA-384"), same},
		"SHA-512":                          {shown(digest(crypto.SHA512, root), "sha512"), same},
		"another certificate":              {shown(colons(digest(crypto.SHA1, other)), "TPM_ALG_SHA1"), different},
		"a body over a fingerprint":        {withBody(other, shown(digest(crypto.SHA1, root), "TPM_ALG_SHA1")), different},
		"a root body over a fingerprint":   {withBody(root, shown(digest(crypto.SHA1, other), "TPM_ALG_SHA1")), same},
		"an unreadable body":               {withBody("not a certificate", shown(digest(crypto.SHA1, root), "TPM_ALG_SHA1")), unknown},
		"a blank body":                     {withBody(" \n", shown(digest(crypto.SHA1, root), "TPM_ALG_SHA1")), same},
		"a PKCS7 bundle":                   {withType("PKCS7", shown(digest(crypto.SHA1, root), "TPM_ALG_SHA1")), unknown},
		"a PEM chain":                      {withType("PEMchain", shown(digest(crypto.SHA1, root), "TPM_ALG_SHA1")), unknown},
		"a bundle without the root":        {withBody(other+other, map[string]any{}), different},
		"a bundle with the root":           {withBody(other+root, shown(digest(crypto.SHA1, other), "TPM_ALG_SHA1")), unknown},
		"nothing but a subject":            {map[string]any{"Subject": map[string]string{"CommonName": "same"}}, unknown},
		"no algorithm":                     {shown(digest(crypto.SHA1, root), ""), unknown},
		"an unknown algorithm":             {shown(digest(crypto.SHA1, root), "TPM_ALG_SM3_256"), unknown},
		"a length the algorithm never has": {shown(digest(crypto.SHA1, root), "TPM_ALG_SHA256"), unknown},
		"not hex":                          {shown("zz", "TPM_ALG_SHA1"), unknown},
	} {
		t.Run(name, func(t *testing.T) {
			bmc := newQuirkyBMC()
			bmc.certificates["1"], bmc.bodyless = "shown below", map[string]map[string]any{"1": test.member}
			client, system := bootClient(t, bmc)
			certificates, err := client.BootCertificates(context.Background(), system)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := FindBootRoot(certificates, root); err != nil || got != test.want {
				t.Fatalf("%+v %v, want %+v", got, err, test.want)
			}
			removed, err := client.RemoveBootCertificate(context.Background(), system, root)
			if err != nil || removed.Deleted != test.want.Copies || len(bmc.certificateDeletes()) != test.want.Copies {
				t.Fatalf("removed %+v, %v, DELETEs %v", removed, err, bmc.certificateDeletes())
			}
		})
	}
}

func TestRemoveBootCertificateStagedUntilAReset(t *testing.T) {
	root, _ := testCertificatePEM(t)
	const message = `{"code":"Base.1.10.ResetRequired","message":"reset","@Message.ExtendedInfo":[{"MessageId":"Base.1.10.ResetRequired"}]}`
	for name, test := range map[string]struct {
		status int
		body   string
		staged int
	}{
		"202 with the message": {202, `{"Accepted":` + message + `}`, 2},
		"202 alone":            {202, "", 2},
		"200 with the message": {200, `{"Success":` + message + `}`, 2},
		"400 with the message": {400, `{"error":` + message + `}`, 2},
		"204 and still listed": {204, "", 0},
	} {
		t.Run(name, func(t *testing.T) {
			bmc := newQuirkyBMC()
			bmc.certificates = map[string]string{"1": root, "2": root}
			bmc.stageDelete, bmc.stageBody = test.status, test.body
			client, system := bootClient(t, bmc)
			removal, err := client.RemoveBootCertificate(context.Background(), system, root)
			if err != nil || removal.Staged != test.staged || !slices.Equal(bmc.certificateDeletes(), []string{"2", "1"}) {
				t.Fatalf("%+v, %v, DELETEs %v", removal, err, bmc.certificateDeletes())
			}
		})
	}
}

func TestRemoveBootCertificateChecksEachMemberBeforeItsDelete(t *testing.T) {
	vendor, _ := testCertificatePEM(t)
	root, _ := testCertificatePEM(t)
	t.Run("renumbered beside vendors", func(t *testing.T) {
		bmc := newQuirkyBMC()
		bmc.renumber = true
		for id := 1; id <= 11; id++ {
			bmc.certificates[strconv.Itoa(id)] = vendor
		}
		bmc.certificates["3"], bmc.certificates["10"] = root, root
		client, system := bootClient(t, bmc)
		removal, err := client.RemoveBootCertificate(context.Background(), system, root)
		left := slices.Collect(maps.Values(bmc.certificates))
		if err != nil || removal.Deleted != 2 || len(left) != 9 || slices.Contains(left, root) {
			t.Fatalf("%+v, %v, left %d certificates", removal, err, len(left))
		}
	})
	t.Run("changed after the list", func(t *testing.T) {
		bmc := newQuirkyBMC()
		bmc.certificates = map[string]string{"1": root, "2": vendor}
		reads := 0
		bmc.onMember = func(string) {
			if reads++; reads == 2 {
				bmc.certificates = map[string]string{"1": vendor, "2": root}
			}
		}
		client, system := bootClient(t, bmc)
		removal, err := client.RemoveBootCertificate(context.Background(), system, root)
		if err != nil || removal.Deleted != 1 || !maps.Equal(bmc.certificates, map[string]string{"1": vendor}) {
			t.Fatalf("%+v, %v, DELETEs %v", removal, err, bmc.certificateDeletes())
		}
	})
	t.Run("changed after its last read", func(t *testing.T) {
		bmc := newQuirkyBMC()
		bmc.certificates, bmc.memberETags = map[string]string{"1": root}, true
		reads := 0
		bmc.onMember = func(string) {
			if reads++; reads == 2 {
				bmc.certificates = map[string]string{"1": vendor}
			}
		}
		client, system := bootClient(t, bmc)
		removal, err := client.RemoveBootCertificate(context.Background(), system, root)
		if err != nil || removal.Deleted != 0 || !maps.Equal(bmc.certificates, map[string]string{"1": vendor}) {
			t.Fatalf("%+v, %v, left %d", removal, err, len(bmc.certificates))
		}
	})
	t.Run("gone before its delete", func(t *testing.T) {
		bmc := newQuirkyBMC()
		bmc.certificates = map[string]string{"1": root}
		reads := 0
		bmc.onMember = func(string) {
			if reads++; reads == 2 {
				bmc.certificates = map[string]string{}
			}
		}
		client, system := bootClient(t, bmc)
		if _, err := client.RemoveBootCertificate(context.Background(), system, root); err != nil || len(bmc.certificateDeletes()) != 1 {
			t.Fatalf("%v after DELETEs %v", err, bmc.certificateDeletes())
		}
	})
	t.Run("404 and still listed", func(t *testing.T) {
		bmc := newQuirkyBMC()
		bmc.certificates, bmc.rejectDelete = map[string]string{"1": root}, http.StatusNotFound
		client, system := bootClient(t, bmc)
		if _, err := client.RemoveBootCertificate(context.Background(), system, root); !errors.Is(err, ErrDeleteRefused) || len(bmc.certificateDeletes()) != 1 {
			t.Fatalf("%v after DELETEs %v", err, bmc.certificateDeletes())
		}
	})
	t.Run("one copy refused", func(t *testing.T) {
		bmc := newQuirkyBMC()
		bmc.certificates = map[string]string{"1": root, "2": vendor, "3": root}
		bmc.rejectDelete, bmc.rejectID = http.StatusMethodNotAllowed, "3"
		client, system := bootClient(t, bmc)
		removal, err := client.RemoveBootCertificate(context.Background(), system, root)
		if !errors.Is(err, ErrDeleteRefused) || removal.Deleted != 1 || !maps.Equal(bmc.certificates, map[string]string{"2": vendor, "3": root}) || len(bmc.certificateDeletes()) != 2 {
			t.Fatalf("%+v, %v, DELETEs %v", removal, err, bmc.certificateDeletes())
		}
	})
}

func TestRemoveBootCertificateTellsAnotherCopyGoneFromNoneGone(t *testing.T) {
	vendor, _ := testCertificatePEM(t)
	root, _ := testCertificatePEM(t)
	bmc := newQuirkyBMC()
	bmc.renumber = true
	for id := 1; id <= 10; id++ {
		bmc.certificates[strconv.Itoa(id)] = vendor
	}
	bmc.certificates["9"], bmc.certificates["10"] = root, root
	client, system := bootClient(t, bmc)
	removal, err := client.RemoveBootCertificate(context.Background(), system, root)
	if err != nil || removal.Deleted != 2 || !slices.Equal(bmc.certificateDeletes(), []string{"9", "9"}) || len(bmc.certificates) != 8 {
		t.Fatalf("%+v, %v, DELETEs %v left %d certificates", removal, err, bmc.certificateDeletes(), len(bmc.certificates))
	}
}

func TestRemoveBootCertificateFromABMCThatRenumbers(t *testing.T) {
	vendor, _ := testCertificatePEM(t)
	root, _ := testCertificatePEM(t)
	bmc := newQuirkyBMC()
	bmc.renumber = true
	bmc.certificates = map[string]string{"1": root, "2": root, "3": vendor}
	client, system := bootClient(t, bmc)
	removed, err := client.RemoveBootCertificate(context.Background(), system, root)
	if err != nil || removed.Deleted != 2 || !maps.Equal(bmc.certificates, map[string]string{"1": vendor}) {
		t.Fatalf("removed %+v, %v, left %d certificates", removed, err, len(bmc.certificates))
	}
}

func TestRemoveBootCertificateRetriesNoAMIRefusal(t *testing.T) {
	root, _ := testCertificatePEM(t)
	for _, refusal := range []struct {
		status    int
		messageID string
	}{{http.StatusBadRequest, "Base.1.12.PropertyMissing"}, {http.StatusMethodNotAllowed, "Base.1.12.OperationNotAllowed"}} {
		body, _ := json.Marshal(map[string]any{"error": map[string]any{"code": refusal.messageID, "message": "The request could not be completed.",
			"@Message.ExtendedInfo": []any{map[string]any{"MessageId": refusal.messageID, "RelatedProperties": []string{"#/Oem/Ami/OwnerGuid"}, "Severity": "Critical"}}}})
		bmc := newQuirkyBMC()
		bmc.certificates["1"], bmc.owners["1"], bmc.rejectDelete, bmc.rejectDeleteBody = root, BootCertificateOwner, refusal.status, body
		client, system := bootClient(t, bmc)
		removed, err := client.RemoveBootCertificate(context.Background(), system, root)
		var status Status
		if !errors.As(err, &status) || status.Code != refusal.status || errors.Is(err, ErrNotSent) || removed.Deleted != 0 || len(bmc.certificateDeletes()) != 1 || bmc.certificates["1"] != root {
			t.Fatalf("HTTP %d %s: removed %d, %v after DELETEs %v", refusal.status, refusal.messageID, removed, err, bmc.certificateDeletes())
		}
	}
}

func TestRemoveBootCertificateFailures(t *testing.T) {
	root, _ := testCertificatePEM(t)
	bmc := newQuirkyBMC()
	bmc.certificates["1"], bmc.rejectDelete = root, http.StatusMethodNotAllowed
	client, system := bootClient(t, bmc)
	removed, err := client.RemoveBootCertificate(context.Background(), system, root)
	var status Status
	if !errors.As(err, &status) || status.Code != http.StatusMethodNotAllowed || errors.Is(err, ErrNotSent) || removed.Deleted != 0 || bmc.certificates["1"] != root {
		t.Fatalf("a refused DELETE = %+v, %v", removed, err)
	}
	bmc = newQuirkyBMC()
	bmc.certificates["1"], bmc.certificatesOutside = root, true
	client, system = bootClient(t, bmc)
	if _, err := client.RemoveBootCertificate(context.Background(), system, root); !errors.Is(err, ErrIdentity) || !errors.Is(err, ErrNotSent) || len(bmc.certificateDeletes()) != 0 {
		t.Fatalf("a collection outside the System: %v after DELETEs %v", err, bmc.certificateDeletes())
	}
	bmc = newQuirkyBMC()
	bmc.certificates["1"], bmc.pageSize = root, 1
	for id := 2; id <= maxBootCertificatePages+1; id++ {
		bmc.certificates[strconv.Itoa(id)] = root
	}
	client, system = bootClient(t, bmc)
	if _, err := client.RemoveBootCertificate(context.Background(), system, root); !errors.Is(err, ErrNotSent) || len(bmc.certificateDeletes()) != 0 {
		t.Fatalf("a collection past its bound: %v after DELETEs %v", err, bmc.certificateDeletes())
	}
}

// The owner GUID retry answers the body the AMI BMC sent, the same refusal
// from another Base registry version or carried only in the extended info,
// and nothing else.
func TestOwnerRetryMatchesTheObservedRefusal(t *testing.T) {
	root, _ := testCertificatePEM(t)
	observed := string(amiOwnerMissing)
	if !strings.Contains(observed, `"code":"Base.1.12.PropertyMissing"`) || !strings.Contains(observed, `"RelatedProperties":["/Oem/Ami/OwnerGuid"]`) {
		t.Fatal("the fixture is not the body observed on the AMI BMC")
	}
	general := strings.Replace(observed, `"code":"Base.1.12.PropertyMissing"`, `"code":"Base.1.12.GeneralError"`, 1)
	general = strings.Replace(general, `"message":"The property #/Oem/Ami/OwnerGuid is a required property and must be included in the request."}}`, `"message":"A general error has occurred."}}`, 1)
	for name, test := range map[string]struct {
		status int
		body   string
		retry  bool
	}{
		"observed":           {http.StatusBadRequest, observed, true},
		"another-base":       {http.StatusBadRequest, strings.ReplaceAll(observed, "Base.1.12.", "Base.1.18."), true},
		"extended-info-only": {http.StatusBadRequest, general, true},
		"another-status":     {http.StatusForbidden, observed, false},
		"another-property":   {http.StatusBadRequest, strings.ReplaceAll(observed, "Oem/Ami/OwnerGuid", "CertificateType"), false},
		"another-message":    {http.StatusBadRequest, strings.ReplaceAll(observed, "PropertyMissing", "PropertyValueNotInList"), false},
		"no-body":            {http.StatusBadRequest, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			bmc := newQuirkyBMC()
			bmc.requireOwner, bmc.ownerStatus, bmc.ownerBody = true, test.status, []byte(test.body)
			client, system := bootClient(t, bmc)
			owner, err := client.EnrollBootCertificate(context.Background(), system, root)
			posts := len(bmc.certificatePosts())
			if test.retry && (err != nil || !owner || posts != 2) {
				t.Fatalf("owner %v, %v after %d POSTs", owner, err, posts)
			}
			var status Status
			if !test.retry && (!errors.As(err, &status) || status.Code != test.status || owner || posts != 1) {
				t.Fatalf("owner %v, %v after %d POSTs", owner, err, posts)
			}
		})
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

func TestLabBMCShipsTheObservedAMIRefusal(t *testing.T) {
	lab, err := os.ReadFile("../../hack/redfish-lab/ami-owner-guid-missing.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(amiOwnerMissing) == 0 || !bytes.Equal(lab, amiOwnerMissing) {
		t.Fatal("hack/redfish-lab/ami-owner-guid-missing.json differs from testdata/ami-owner-guid-missing.json; the lab BMC image ships the first and must answer with the second")
	}
	containerfile, err := os.ReadFile("../../hack/redfish-lab/Containerfile")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(containerfile), " ami-owner-guid-missing.json /opt/fleet-lab/") {
		t.Fatal("the lab BMC image does not copy ami-owner-guid-missing.json beside the adapter")
	}
}

// TestBootCertificatesBounds pins the bounds of one Boot.Certificates read:
// 64 members and 8 pages are read whole, and one more of either fails the
// read, so a caller never takes a short list for the whole collection.
func TestBootCertificatesBounds(t *testing.T) {
	certificate, _ := testCertificatePEM(t)
	for name, test := range map[string]struct {
		members, pageSize int
		read              bool
	}{
		"64-members":            {64, 0, true},
		"65-members":            {65, 0, false},
		"8-pages":               {8, 1, true},
		"9-pages":               {9, 1, false},
		"64-members-in-8-pages": {64, 8, true},
		"65-members-in-9-pages": {65, 8, false},
	} {
		t.Run(name, func(t *testing.T) {
			bmc := newQuirkyBMC()
			bmc.pageSize = test.pageSize
			for id := 1; id <= test.members; id++ {
				bmc.certificates[strconv.Itoa(id)] = certificate
			}
			client, system := bootClient(t, bmc)
			got, err := client.BootCertificates(context.Background(), system)
			if test.read && (err != nil || len(got) != test.members) {
				t.Fatalf("read %d of %d certificates: %v", len(got), test.members, err)
			}
			if !test.read && (err == nil || got != nil) {
				t.Fatalf("a collection past the bound read as %d certificates: %v", len(got), err)
			}
			if bmc.patchCount() != 0 || len(bmc.certificatePosts()) != 0 {
				t.Fatal("the read wrote to the BMC")
			}
		})
	}
}

func TestFindBootRootsCountsEveryFleetRoot(t *testing.T) {
	root, _ := testCertificatePEM(t)
	earlier, _ := testCertificatePEM(t)
	vendor, _ := testCertificatePEM(t)
	unrelated, _ := testCertificatePEM(t)
	bmc := newQuirkyBMC()
	bmc.certificates["1"], bmc.certificates["2"], bmc.certificates["3"], bmc.certificates["4"] = vendor, root, earlier, root+earlier
	client, system := bootClient(t, bmc)
	certificates, err := client.BootCertificates(context.Background(), system)
	if err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		roots []string
		want  BootRootListing
	}{
		"the current root":       {[]string{root}, BootRootListing{Copies: 1, Unidentified: 1}},
		"with an earlier root":   {[]string{root, earlier}, BootRootListing{Copies: 2, Unidentified: 1}},
		"only the vendor's":      {[]string{vendor}, BootRootListing{Copies: 1}},
		"a root nothing matches": {[]string{unrelated}, BootRootListing{}},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := FindBootRoots(certificates, test.roots); err != nil || got != test.want {
				t.Fatalf("%+v %v, want %+v", got, err, test.want)
			}
		})
	}
	if _, err := FindBootRoots(certificates, nil); err == nil {
		t.Fatal("no roots found nothing without an error")
	}
	if _, err := FindBootRoots(certificates, []string{root, "not a certificate"}); err == nil {
		t.Fatal("a root that is not a certificate was accepted")
	}
}
