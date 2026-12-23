package redfishwork

import (
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha1"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/bmcdiscovery"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	diagURL    = "https://192.0.2.200/boot/v1/ipxe.efi"
	diagRoot   = "1111111111111111111111111111111111111111111111111111111111111111"
	diagLoader = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

var diagSource = netip.MustParseAddr("192.0.2.21")

// diagEvidence is the boot service's evidence listener.
type diagEvidence struct {
	mu       sync.Mutex
	instance string
	digest   string
	records  []httpsboot.Delivery
	next     uint64
	unread   bool
}

func newDiagEvidence() *diagEvidence {
	return &diagEvidence{instance: "instance-a", digest: diagLoader, next: 1}
}

func (e *diagEvidence) add(route, source, mac string, complete bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.records = append(e.records, httpsboot.Delivery{Seq: e.next, At: time.Now().UTC(), Route: route, Source: source, MAC: mac, Bytes: 287232, Complete: complete})
	e.next++
}

func (e *diagEvidence) Deliveries(context.Context) (httpsboot.Snapshot, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.unread {
		return httpsboot.Snapshot{}, errors.New("unreachable")
	}
	first := e.next
	if len(e.records) > 0 {
		first = e.records[0].Seq
	}
	return httpsboot.Snapshot{Instance: e.instance, LoaderSHA256: diagLoader, First: first, Next: e.next, Deliveries: append([]httpsboot.Delivery(nil), e.records...)}, nil
}

func (e *diagEvidence) LoaderDigest(context.Context) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.digest, nil
}

// diagBMC wraps the lab: it serves System A with UEFI HTTP boot, the MSI
// HttpBootUri quirk and Boot.Certificates, and runs the armed boot on On.
type diagBMC struct {
	*lab
	mu                       sync.Mutex
	enabled, target, mode    string
	uri                      json.RawMessage
	bootOrder                []string
	bootNext                 string
	certificate              bool
	rootPEM                  string
	noOff                    bool
	rejectArm, rejectRestore bool
	acceptNull               bool
	patches                  []map[string]json.RawMessage
	resets                   []string
	firmware                 func(d *diagBMC)
	etag                     int
	noETag                   bool
	secureBoot               *bool
	lateConsume              bool
	consumedTarget           string
	refuseOrder              string
	// beforePatch and afterPatch run under the lock around each accepted
	// or refused Boot PATCH, to inject another actor's writes.
	beforePatch, afterPatch func(d *diagBMC, enabled string)
	// resetTypes, when set, replaces the reset types the System offers.
	resetTypes []string
	// requireOwner refuses a certificate POST without Oem.Ami.OwnerGuid, as
	// an AMI MegaRAC BMC does. rejectEnroll answers every POST with it.
	// onEnroll runs after a POST the BMC applied, before it answers.
	requireOwner     bool
	rejectEnroll     int
	onEnroll         func()
	enrollments      []map[string]any
	removals         int
	rejectRemove     int
	rejectRemoveBody []byte
	removedWith      []string
	// vendorPEM is the certificate the BMC shipped with, member 1 of
	// Boot.Certificates. The boot root, once enrolled, is member 2.
	vendorPEM string
	// rootOwner is the Oem.Ami.OwnerGuid the root was enrolled under.
	rootOwner string
	// listLag has the collection list a new certificate this long after
	// the BMC accepted it, as some BMCs do.
	listLag  time.Duration
	listedAt time.Time
	// lists counts reads of the collection. After dropCertificatesAfter of
	// them, when set, the System stops linking Boot.Certificates.
	lists, dropCertificatesAfter int
	// failListsFrom, when set, answers that read of the collection and
	// every later one with failListStatus.
	failListsFrom, failListStatus int
	// extraCertificates adds that many vendor certificates to the
	// collection, listed before the boot root. certificatePageSize, when
	// set, splits the collection into nextLink pages.
	extraCertificates, certificatePageSize int
	dropBodies, booted, unidentified       bool
	olderCopies                            []string
	earlierPEM                             string
	dropAtBoot                             bool
	stageRemovals, keepStaged              bool
	staged, pending                        []string
	stageOnly                              string
	onRemove                               func()
	onListStaged, onList                   func()
	strayDeletes                           []string
	// resetStatus answers one reset of a type with an HTTP status in place
	// of 202. resetApplied names the types the BMC applies all the same.
	resetStatus  map[string]int
	resetApplied map[string]bool
	// onReset runs in the request after a reset was applied or refused,
	// before the BMC answers.
	onReset func(kind string)
	// manufacturer, when set, replaces the reported "MSI". allowedModes, when
	// set, are the advertised BootSourceOverrideMode values, and noModeWhen
	// reports a null mode while the override has one of those Enabled values.
	manufacturer string
	allowedModes []string
	noModeWhen   []string
	// fw, when set, serves the firmware's BIOS settings, their registry and
	// the BootOptions, and runs a power-on self test on each power on.
	fw *fakeFirmware
	// hideURIOff leaves HttpBootUri out of the System while the server is
	// off, and applies only BootSourceOverrideEnabled of a Boot PATCH taken
	// then, as one AST2600 BMC does. The URI it holds is kept and shown
	// again once the server is on.
	hideURIOff bool
	// partialOff applies only BootSourceOverrideEnabled of a Boot PATCH
	// taken while the server is off, and still reports HttpBootUri, as such
	// a BMC does for a while after a power off. noURI never reports it.
	partialOff, noURI bool
}

// likeAST2600 serves what a synthetic AST2600 BMC reports: HttpBootUri
// only while the host is on, null at rest, and power on, ForceOff,
// GracefulShutdown, GracefulRestart and ForceRestart.
func (d *diagBMC) likeAST2600() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.manufacturer, d.uri, d.hideURIOff = "Example Systems", json.RawMessage(`null`), true
	d.acceptNull = true
	d.resetTypes = []string{"On", "ForceOff", "GracefulShutdown", "GracefulRestart", "ForceRestart"}
}

// labPower is the lab's power state. The caller does not hold d.mu: the
// lab's lock is taken before it, never after.
func (d *diagBMC) labPower() string {
	d.lab.mu.Lock()
	defer d.lab.mu.Unlock()
	return d.lab.power
}

// likeCX171 serves what the MSI CX171-S4056's AMI BMC reported at rest: its
// full manufacturer name, a null HttpBootUri, and a null override mode while
// the override is disabled, with Legacy and UEFI allowed.
func (d *diagBMC) likeCX171() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.manufacturer, d.uri = "Micro-Star International Co., Ltd.", json.RawMessage(`null`)
	d.allowedModes, d.noModeWhen = []string{"Legacy", "UEFI"}, []string{"Disabled"}
}

// amiOwnerMissing is the body an MSI CX171-S4056's AMI MegaRAC BMC answered,
// with HTTP 400, to a boot certificate POST that carried no owner GUID. It
// is the fixture the Redfish client's own tests use.
func amiOwnerMissing() []byte {
	body, err := os.ReadFile("../../redfish/testdata/ami-owner-guid-missing.json")
	if err != nil {
		panic(err)
	}
	return body
}

// amiVendorOwner is the owner GUID of the certificate that BMC shipped with.
const amiVendorOwner = "FE9C6606-8B49-44A3-8B6B-DEA3A0E0324D"

// set changes the boot settings as another actor or the firmware would,
// moving the ETag.
func (d *diagBMC) set(enabled, target string, uri json.RawMessage) {
	d.enabled, d.target = enabled, target
	if uri != nil {
		d.uri = uri
	}
	d.etag++
}

func (d *diagBMC) tag() string { return `"` + strconv.Itoa(d.etag) + `"` }

func newDiagBMC(t *testing.T) *diagBMC {
	l := newLab(t)
	l.power = "On"
	l.graceful = true
	off := false
	d := &diagBMC{lab: l, enabled: "Disabled", target: "None", mode: "UEFI", uri: json.RawMessage(`""`), bootOrder: []string{"Boot0000", "Boot0001", "Boot0002"}, bootNext: "Boot0001", certificate: true, rootPEM: testRootPEM(t), vendorPEM: testRootPEM(t), etag: 1, secureBoot: &off}
	l.server.Config.Handler = d
	return d
}

func (d *diagBMC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const path = "/redfish/v1/Systems/A"
	p := strings.TrimSuffix(r.URL.Path, "/")
	user, password, ok := r.BasicAuth()
	if !ok || user != "operator" || password != "synthetic-secret" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if d.fw != nil && d.fw.serve(d, w, r) {
		return
	}
	switch {
	case r.Method == http.MethodPatch && p == path:
		var body struct{ Boot map[string]json.RawMessage }
		json.NewDecoder(r.Body).Decode(&body)
		off := d.labPower() != "On"
		d.mu.Lock()
		defer d.mu.Unlock()
		d.patches = append(d.patches, body.Boot)
		_, hasEnabled := body.Boot["BootSourceOverrideEnabled"]
		_, hasMode := body.Boot["BootSourceOverrideMode"]
		var enabled string
		json.Unmarshal(body.Boot["BootSourceOverrideEnabled"], &enabled)
		if d.beforePatch != nil {
			d.beforePatch(d, enabled)
		}
		if !d.noETag && r.Header.Get("If-Match") != d.tag() {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		if raw, ok := body.Boot["BootOrder"]; ok && !hasEnabled && !hasMode && len(body.Boot) == 1 {
			if d.refuseOrder != "" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				w.Write([]byte(d.refuseOrder))
				return
			}
			d.etag++
			json.Unmarshal(raw, &d.bootOrder)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if !hasEnabled || !hasMode || (string(body.Boot["HttpBootUri"]) == "null" && !d.acceptNull) || (d.rejectArm && enabled == "Once") || (d.rejectRestore && enabled == "Disabled") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		d.etag++
		if d.afterPatch != nil {
			defer d.afterPatch(d, enabled)
		}
		json.Unmarshal(body.Boot["BootSourceOverrideEnabled"], &d.enabled)
		if (d.hideURIOff || d.partialOff) && off {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		json.Unmarshal(body.Boot["BootSourceOverrideTarget"], &d.target)
		json.Unmarshal(body.Boot["BootSourceOverrideMode"], &d.mode)
		if raw, ok := body.Boot["HttpBootUri"]; ok {
			d.uri = raw
		}
		w.WriteHeader(http.StatusNoContent)
		return
	case r.Method == http.MethodPost && p == path+"/Actions/ComputerSystem.Reset":
		var body struct{ ResetType string }
		json.NewDecoder(r.Body).Decode(&body)
		boots := body.ResetType == "On" || (isRestart(body.ResetType) && d.labPower() == "On")
		d.mu.Lock()
		d.resets = append(d.resets, body.ResetType)
		status, after := d.resetStatus[body.ResetType], d.onReset
		inSetup := d.fw != nil && d.target == "BiosSetup"
		delete(d.resetStatus, body.ResetType)
		applied := status == 0 || d.resetApplied[body.ResetType]
		d.mu.Unlock()
		if applied {
			d.lab.mu.Lock()
			switch body.ResetType {
			case "GracefulShutdown":
				if !d.noOff && !inSetup {
					d.lab.power = "Off"
				}
			case "ForceOff":
				d.lab.power = "Off"
			case "On", "ForceRestart", "GracefulRestart":
				if !boots {
					break
				}
				d.lab.power = "On"
				d.mu.Lock()
				d.booted = true
				switch {
				case !d.dropAtBoot || d.keepStaged:
				case len(d.pending) == 0:
					d.certificate, d.olderCopies, d.dropAtBoot = false, nil, false
				default:
					gone := map[string]bool{}
					for _, id := range d.pending {
						gone[d.memberBody(id)] = true
					}
					d.certificate = d.certificate && !gone[d.rootPEM]
					d.olderCopies = slices.DeleteFunc(d.olderCopies, func(id string) bool { return gone[d.memberBody(id)] })
					d.pending, d.dropAtBoot = nil, false
				}
				d.mu.Unlock()
			}
			d.lab.mu.Unlock()
		}
		if after != nil {
			after(body.ResetType)
		}
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		if boots {
			d.mu.Lock()
			var stored string
			json.Unmarshal(d.uri, &stored)
			once := d.enabled == "Once" && d.target == "UefiHttp" && stored != ""
			armed := once && stored == diagURL
			if d.fw != nil {
				d.fw.post(d)
			}
			if once && !d.lateConsume {
				d.set("Disabled", cmp.Or(d.consumedTarget, d.target), nil)
			}
			firmware := d.firmware
			d.mu.Unlock()
			if armed && firmware != nil {
				firmware(d)
			}
		}
		w.WriteHeader(http.StatusAccepted)
		return
	case r.Method == http.MethodPost && p == path+"/Boot/Certificates":
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		d.mu.Lock()
		d.enrollments = append(d.enrollments, body)
		oem, _ := body["Oem"].(map[string]any)
		ami, _ := oem["Ami"].(map[string]any)
		owner, _ := ami["OwnerGuid"].(string)
		posted, _ := body["CertificateString"].(string)
		switch {
		case d.rejectEnroll != 0:
			d.mu.Unlock()
			w.WriteHeader(d.rejectEnroll)
		case d.requireOwner && owner == "":
			d.mu.Unlock()
			w.Header().Set("Server", "AMI MegaRAC Redfish Service")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			w.Write(amiOwnerMissing())
		case strings.TrimSpace(posted) != strings.TrimSpace(d.rootPEM) || body["CertificateType"] != "PEM":
			d.mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
		default:
			if d.certificate {
				d.olderCopies = append(d.olderCopies, "copy-"+strconv.Itoa(len(d.enrollments)))
			}
			d.certificate, d.rootOwner, d.listedAt = true, strings.ToUpper(owner), time.Now().Add(d.listLag)
			d.booted = false
			after := d.onEnroll
			created := d.rootMember(path)
			d.mu.Unlock()
			if after != nil {
				after()
			}
			w.Header().Set("Location", path+"/Boot/Certificates/2")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(created)
		}
		return
	case r.Method == http.MethodDelete && d.stageRemovals && strings.HasPrefix(p, path+"/Boot/Certificates/"):
		d.mu.Lock()
		if d.onRemove != nil {
			d.onRemove()
		}
		if id := strings.TrimPrefix(p, path+"/Boot/Certificates/"); d.stageOnly != "" && id != d.stageOnly {
			d.mu.Unlock()
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		d.dropAtBoot = true
		d.staged = append(d.staged, strings.TrimPrefix(p, path+"/Boot/Certificates/"))
		d.pending = append(d.pending, strings.TrimPrefix(p, path+"/Boot/Certificates/"))
		d.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		w.Write([]byte(`{"Accepted":{"code":"Base.1.10.Accepted","@Message.ExtendedInfo":[{"MessageId":"Base.1.10.ResetRequired"}]}}`))
		return
	case r.Method == http.MethodDelete && p == path+"/Boot/Certificates/2":
		d.lab.mu.Lock()
		power := d.lab.power
		d.lab.mu.Unlock()
		d.mu.Lock()
		defer d.mu.Unlock()
		d.removals++
		switch {
		case !d.certificate:
			w.WriteHeader(http.StatusNotFound)
		case d.rejectRemove != 0:
			if d.rejectRemoveBody != nil {
				w.Header().Set("Server", "AMI MegaRAC Redfish Service")
				w.Header().Set("Content-Type", "application/json")
			}
			w.WriteHeader(d.rejectRemove)
			w.Write(d.rejectRemoveBody)
		default:
			d.certificate, d.rootOwner = false, ""
			d.removedWith = append(d.removedWith, d.enabled+" "+string(d.uri)+" "+power)
			w.WriteHeader(http.StatusNoContent)
		}
		return
	case r.Method == http.MethodDelete && strings.HasPrefix(p, path+"/Boot/Certificates/"):
		d.mu.Lock()
		defer d.mu.Unlock()
		id := strings.TrimPrefix(p, path+"/Boot/Certificates/")
		if i := slices.Index(d.olderCopies, id); i >= 0 {
			d.olderCopies = slices.Delete(d.olderCopies, i, i+1)
			d.removals++
		} else {
			d.strayDeletes = append(d.strayDeletes, id)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	case r.Method == http.MethodGet && d.earlierPEM != "" && strings.HasPrefix(p, path+"/Boot/Certificates/earlier-"):
		json.NewEncoder(w).Encode(bodyless(p, d.earlierPEM))
		return
	case r.Method == http.MethodGet && strings.HasPrefix(p, path+"/Boot/Certificates/copy-"):
		json.NewEncoder(w).Encode(bodyless(p, d.rootPEM))
		return
	case r.Method == http.MethodGet && p == path+"/Boot/Certificates/unidentified":
		json.NewEncoder(w).Encode(map[string]any{"@odata.id": p, "Id": "unidentified", "CertificateType": "PEM", "Subject": map[string]string{"CommonName": "synthetic boot root"}})
		return
	case r.Method == http.MethodGet && p == path+"/Boot/Certificates":
		// The shape the AMI BMC serves: Members, their count, no Actions.
		members := []any{map[string]string{"@odata.id": path + "/Boot/Certificates/1"}}
		d.mu.Lock()
		d.lists++
		if d.onListStaged != nil && len(d.staged) > 0 {
			d.onListStaged()
		}
		if d.failListsFrom > 0 && d.lists >= d.failListsFrom {
			status := d.failListStatus
			d.mu.Unlock()
			w.WriteHeader(status)
			return
		}
		for extra := 1; extra <= d.extraCertificates; extra++ {
			members = append(members, map[string]string{"@odata.id": path + "/Boot/Certificates/vendor-" + strconv.Itoa(extra)})
		}
		if d.certificate && !time.Now().Before(d.listedAt) {
			members = append(members, map[string]string{"@odata.id": path + "/Boot/Certificates/2"})
		}
		for _, id := range d.olderCopies {
			members = append(members, map[string]string{"@odata.id": path + "/Boot/Certificates/" + id})
		}
		if d.unidentified {
			members = append(members, map[string]string{"@odata.id": path + "/Boot/Certificates/unidentified"})
		}
		size, incomplete, listed := d.certificatePageSize, d.fw != nil && d.fw.incomplete, d.onList
		d.mu.Unlock()
		if listed != nil {
			listed()
		}
		collection := map[string]any{"@odata.id": path + "/Boot/Certificates", "Members@odata.count": len(members)}
		if incomplete {
			collection["@Message.ExtendedInfo"] = []any{map[string]any{"MessageId": "Ami.1.0.CertificateDataIncomplete", "Severity": "Warning"}}
		}
		if size > 0 {
			skip, _ := strconv.Atoi(r.URL.Query().Get("$skip"))
			members = members[min(max(skip, 0), len(members)):]
			if len(members) > size {
				members = members[:size]
				collection["Members@odata.nextLink"] = path + "/Boot/Certificates?$skip=" + strconv.Itoa(skip+size)
			}
		}
		collection["Members"] = members
		json.NewEncoder(w).Encode(collection)
		return
	case r.Method == http.MethodGet && p == path+"/SecureBoot":
		d.mu.Lock()
		doc := map[string]any{"SecureBootEnable": *d.secureBoot}
		d.mu.Unlock()
		json.NewEncoder(w).Encode(doc)
		return
	case r.Method == http.MethodGet && (p == path+"/Boot/Certificates/1" || strings.HasPrefix(p, path+"/Boot/Certificates/vendor-")):
		if d.dropBodies {
			json.NewEncoder(w).Encode(bodyless(p, d.vendorPEM))
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"@odata.id": p, "Id": "1", "CertificateString": d.vendorPEM, "CertificateType": "PEM",
			"Oem": map[string]any{"Ami": map[string]string{"OwnerGuid": amiVendorOwner}}})
		return
	case r.Method == http.MethodGet && p == path+"/Boot/Certificates/2":
		d.mu.Lock()
		member, enrolled := d.rootMember(path), d.certificate
		d.mu.Unlock()
		if !enrolled {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(member)
		return
	case r.Method == http.MethodGet && p == path:
		recorder := httptest.NewRecorder()
		d.lab.ServeHTTP(recorder, r)
		var doc map[string]any
		json.Unmarshal(recorder.Body.Bytes(), &doc)
		d.mu.Lock()
		doc["Manufacturer"], doc["Model"] = "MSI", "CX171-S4056"
		if d.manufacturer != "" {
			doc["Manufacturer"] = d.manufacturer
		}
		boot := map[string]any{"BootSourceOverrideEnabled": d.enabled, "BootSourceOverrideTarget": d.target, "BootSourceOverrideMode": d.mode, "HttpBootUri": d.uri,
			"BootNext": d.bootNext, "BootOrder": d.bootOrder, "Certificates": map[string]string{"@odata.id": path + "/Boot/Certificates"},
			"BootSourceOverrideTarget@Redfish.AllowableValues":  []string{"None", "Pxe", "Hdd", "UefiHttp"},
			"BootSourceOverrideEnabled@Redfish.AllowableValues": []string{"Disabled", "Once", "Continuous"}}
		if slices.Contains(d.noModeWhen, d.enabled) {
			boot["BootSourceOverrideMode"] = nil
		}
		if d.noURI || (d.hideURIOff && doc["PowerState"] != "On") {
			delete(boot, "HttpBootUri")
		}
		if d.allowedModes != nil {
			boot["BootSourceOverrideMode@Redfish.AllowableValues"] = d.allowedModes
		}
		if d.dropCertificatesAfter > 0 && d.lists >= d.dropCertificatesAfter {
			delete(boot, "Certificates")
		}
		if d.fw != nil {
			d.fw.system(doc, boot)
		}
		doc["Boot"] = boot
		if !d.noETag {
			doc["@odata.etag"] = d.tag()
		}
		if d.secureBoot != nil {
			doc["SecureBoot"] = map[string]string{"@odata.id": path + "/SecureBoot"}
		}
		offered := []string{"On", "GracefulShutdown"}
		if d.resetTypes != nil {
			offered = d.resetTypes
		}
		d.mu.Unlock()
		doc["Actions"] = map[string]any{"#ComputerSystem.Reset": map[string]any{"target": path + "/Actions/ComputerSystem.Reset", "ResetType@Redfish.AllowableValues": offered}}
		json.NewEncoder(w).Encode(doc)
		return
	}
	d.lab.ServeHTTP(w, r)
}

func isRestart(kind string) bool { return kind == "ForceRestart" || kind == "GracefulRestart" }

// rootMember is the boot root's member of Boot.Certificates, which echoes
// the owner GUID it was enrolled under. The caller holds the lock.
func (d *diagBMC) rootMember(system string) map[string]any {
	member := map[string]any{"@odata.id": system + "/Boot/Certificates/2", "Id": "2", "CertificateString": d.rootPEM, "CertificateType": "PEM"}
	if d.dropBodies && d.booted {
		return bodyless(system+"/Boot/Certificates/2", d.rootPEM)
	}
	if d.rootOwner != "" {
		member["Oem"] = map[string]any{"Ami": map[string]string{"OwnerGuid": d.rootOwner}}
	}
	return member
}

func (d *diagBMC) counts() (patches int, resets []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.patches), append([]string(nil), d.resets...)
}

func (d *diagBMC) memberBody(id string) string {
	if strings.HasPrefix(id, "earlier-") {
		return d.earlierPEM
	}
	return d.rootPEM
}

func bodyless(path, certificate string) map[string]any {
	block, _ := pem.Decode([]byte(certificate))
	pairs := []string{}
	for _, b := range sha1.Sum(block.Bytes) {
		pairs = append(pairs, fmt.Sprintf("%02X", b))
	}
	return map[string]any{"@odata.id": path, "Id": path[strings.LastIndexByte(path, '/')+1:], "CertificateType": "PEM",
		"Subject": map[string]string{"CommonName": "synthetic boot root"}, "Issuer": map[string]string{"CommonName": "synthetic boot root"},
		"Fingerprint": strings.Join(pairs, ":"), "FingerprintHashAlgorithm": "TPM_ALG_SHA1"}
}

func testRootPEM(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(9), Subject: pkix.Name{CommonName: "synthetic boot root"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

type diagRun struct {
	bmc      *diagBMC
	evidence *diagEvidence
	runner   *site.Runner
	worker   Commissioning
	spec     ops.DeviceCommissioningSpec
	work     site.Assignment
}

func newDiagRun(t *testing.T) *diagRun {
	t.Helper()
	bmc := newDiagBMC(t)
	evidence := newDiagEvidence()
	runner := commissioningRunner(t, bmc.lab)
	worker := runner.Kinds["DeviceCommissioning"].(Commissioning)
	worker.BurnInDigest = ""
	worker.PowerOffBound = 2 * time.Second
	worker.HTTPSBoot = &HTTPSBoot{Device: device, BootURL: httpsboot.BootURL{URL: diagURL, Addr: netip.MustParseAddr("192.0.2.200")}, LoaderDigest: diagLoader, RootPEM: bmc.rootPEM, RootSHA256: rootFingerprint(t, bmc.rootPEM), Trust: TrustEnrolled, Source: diagSource, Evidence: evidence, Settle: 30 * time.Millisecond}
	runner.Kinds["DeviceCommissioning"] = worker
	spec := planSpec(t, func(plan *ops.CommissioningPlanContent) {
		plan.BurnIn = ops.CommissioningBurnIn{Method: ops.HTTPSBootDiagnostic, Image: ops.ImageInput{Name: "fleet-https-diagnostic", Digest: diagLoader}, Duration: metav1.Duration{Duration: time.Minute}}
	})
	spec.Plan.Approval, spec.Plan.PlanUID = "", "plan-uid"
	work := assignment(bmc.lab, "DeviceCommissioning", "diag", 1, spec)
	work.Snapshot.BootMACAddress = ""
	work.Snapshot.Extra = map[string]string{custody.SnapshotSerialNumber: bmc.serial}
	return &diagRun{bmc: bmc, evidence: evidence, runner: runner, worker: worker, spec: spec, work: work}
}

func rootFingerprint(t *testing.T, root string) string {
	t.Helper()
	sum, err := httpsboot.RootFingerprint([]byte(root))
	if err != nil {
		t.Fatal(err)
	}
	return sum
}

func (r *diagRun) deliver(mac string, marker bool) func(*diagBMC) {
	return func(*diagBMC) {
		go func() {
			time.Sleep(20 * time.Millisecond)
			r.evidence.add(httpsboot.RouteLoaderHead, diagSource.String(), "", true)
			r.evidence.add(httpsboot.RouteLoader, diagSource.String(), "", true)
			if marker {
				r.evidence.add(httpsboot.RouteMarker, diagSource.String(), mac, true)
			}
		}()
	}
}

func (r *diagRun) run(t *testing.T) (custody.SiteResult, ops.CommissioningEvidence) {
	t.Helper()
	r.runner.Kinds["DeviceCommissioning"] = r.worker
	result, err := r.runner.Run(context.Background(), r.work)
	if err != nil {
		t.Fatal(err)
	}
	var evidence ops.CommissioningEvidence
	if result.Phase == ops.PhaseSucceeded {
		if err := json.Unmarshal(result.Evidence, &evidence); err != nil {
			t.Fatal(err)
		}
		operation := &ops.DeviceCommissioning{Spec: r.spec, Status: ops.OperationStatus{Snapshot: &r.work.Snapshot}}
		if _, err := custody.DeviceCommissioningKind().Evidence(operation, result.Evidence); err != nil {
			t.Fatalf("the kind rejects the diagnostic's evidence: %v\n%s", err, result.Evidence)
		}
	}
	return result, evidence
}

// fastClock makes the worker's wait bound pass after a few polls.
func fastClock() func() time.Time { return stepClock(5 * time.Second) }

// stepClock advances by step at each reading, so a wait bound passes after
// a number of polls, however fast the machine runs.
func stepClock(step time.Duration) func() time.Time {
	var mu sync.Mutex
	now := time.Now()
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(step)
		return now
	}
}

func TestHTTPSBootDiagnosticDelivered(t *testing.T) {
	for _, original := range []string{`""`, `null`} {
		t.Run(original, func(t *testing.T) {
			r := newDiagRun(t)
			r.bmc.uri = json.RawMessage(original)
			r.bmc.firmware = r.deliver(mac, true)
			result, evidence := r.run(t)
			if result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningFailed || evidence.BurnIn == nil || evidence.BurnIn.Result != ops.BurnInPassed {
				t.Fatalf("%+v %+v", result, evidence)
			}
			boot := evidence.BurnIn.HTTPSBoot
			wantOriginal := "Empty"
			if original == "null" {
				wantOriginal = "Null"
			}
			if !boot.Restored || !boot.OverrideConsumed || boot.MarkerMAC != mac || boot.OriginalURI != wantOriginal || boot.RestoredURI != "Empty" || boot.BootURI != diagURL || strings.Contains(string(result.Evidence), "token") {
				t.Fatalf("%+v", boot)
			}
			patches, resets := r.bmc.counts()
			if patches != 2 || !slices.Equal(resets, []string{"GracefulShutdown", "On"}) {
				t.Fatalf("%d patches, resets %v", patches, resets)
			}
			restore := r.bmc.patches[1]
			if string(restore["HttpBootUri"]) != `""` || string(restore["BootSourceOverrideEnabled"]) != `"Disabled"` || string(restore["BootSourceOverrideMode"]) != `"UEFI"` {
				t.Fatalf("restore body %v", restore)
			}
			if !slices.Equal(r.bmc.bootOrder, []string{"Boot0000", "Boot0001", "Boot0002"}) || r.bmc.bootNext != "Boot0001" {
				t.Fatal("boot order changed")
			}
			if again, _ := r.run(t); again.Phase != result.Phase {
				t.Fatal("rerun changed the result")
			}
			if patches, resets := r.bmc.counts(); patches != 2 || len(resets) != 2 {
				t.Fatal("rerun sent another effect")
			}
		})
	}
}

func TestHTTPSBootDiagnosticTakesADisabledOverrideAsNone(t *testing.T) {
	for _, target := range []string{"Cd", "Pxe", "Hdd"} {
		t.Run(target, func(t *testing.T) {
			r := newDiagRun(t)
			r.bmc.set("Disabled", target, nil)
			r.bmc.firmware = r.deliver(mac, true)
			result, evidence := r.run(t)
			if result.Phase != ops.PhaseSucceeded || evidence.BurnIn == nil || evidence.BurnIn.HTTPSBoot == nil || !evidence.BurnIn.HTTPSBoot.Restored {
				t.Fatalf("%+v %+v", result, evidence)
			}
			if patches, _ := r.bmc.counts(); patches != 2 || string(r.bmc.patches[1]["BootSourceOverrideTarget"]) != `"None"` {
				t.Fatalf("%d patches %v", patches, r.bmc.patches)
			}
		})
	}
}

// A BMC that reports no override mode at rest, and allows UEFI, is armed,
// booted and restored; a consumed override that reads back without a mode is
// still this diagnostic's to clear.
func TestHTTPSBootDiagnosticWithModeUnreported(t *testing.T) {
	r := newDiagRun(t)
	r.bmc.likeCX171()
	r.bmc.firmware = r.deliver(mac, true)
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.BurnIn == nil || evidence.BurnIn.HTTPSBoot == nil || !evidence.BurnIn.HTTPSBoot.Restored || evidence.BurnIn.HTTPSBoot.OriginalURI != "Null" {
		t.Fatalf("%+v %+v", result, evidence)
	}
	if evidence.Hardware != nil && evidence.Hardware.BootMode != "" {
		t.Fatalf("evidence names boot mode %q the BMC did not report", evidence.Hardware.BootMode)
	}
	patches, _ := r.bmc.counts()
	if patches != 2 || string(r.bmc.patches[0]["BootSourceOverrideMode"]) != `"UEFI"` || string(r.bmc.patches[1]["HttpBootUri"]) != `""` {
		t.Fatalf("%d patches %v", patches, r.bmc.patches)
	}
}

// likeCX171NoModeWhenArmed is likeCX171 with a null mode reported for the
// pending one-time override as well, so the arm cannot be shown applied.
func (d *diagBMC) likeCX171NoModeWhenArmed() {
	d.likeCX171()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.noModeWhen = []string{"Disabled", "Once"}
}

// An arm that reads back no mode is unproven, and the restore still clears
// the override, which its URI shows is the diagnostic's own. Power is never
// cycled.
func TestHTTPSBootDiagnosticArmWithoutModeIsCleared(t *testing.T) {
	r := newDiagRun(t)
	r.bmc.likeCX171NoModeWhenArmed()
	result, _ := r.run(t)
	patches, resets := r.bmc.counts()
	r.bmc.lab.mu.Lock()
	power := r.bmc.power
	r.bmc.lab.mu.Unlock()
	if result.Phase != ops.PhaseFailed || patches != 2 || len(resets) != 0 || r.bmc.enabled != "Disabled" || string(r.bmc.uri) != `""` || power != "On" {
		t.Fatalf("%+v after %d patches, resets %v, override %s, URI %s", result, patches, resets, r.bmc.enabled, r.bmc.uri)
	}
}

func TestHTTPSBootDiagnosticWithoutDelivery(t *testing.T) {
	for _, scenario := range []string{"refused-by-firmware", "loader-only", "stale-records", "foreign-mac", "foreign-source"} {
		t.Run(scenario, func(t *testing.T) {
			r := newDiagRun(t)
			r.worker.Now = fastClock()
			switch scenario {
			case "loader-only":
				r.bmc.firmware = r.deliver(mac, false)
			case "stale-records":
				r.evidence.add(httpsboot.RouteLoader, diagSource.String(), "", true)
				r.evidence.add(httpsboot.RouteMarker, diagSource.String(), mac, true)
			case "foreign-mac":
				r.bmc.firmware = r.deliver("02:00:00:00:00:99", true)
			case "foreign-source":
				r.bmc.firmware = func(*diagBMC) {
					r.evidence.add(httpsboot.RouteLoader, "192.0.2.99", "", true)
					r.evidence.add(httpsboot.RouteMarker, "192.0.2.99", mac, true)
				}
			}
			result, evidence := r.run(t)
			if result.Phase != ops.PhaseSucceeded || evidence.BurnIn == nil || evidence.BurnIn.Result != ops.BurnInFailed || !evidence.BurnIn.HTTPSBoot.Restored || evidence.BurnIn.HTTPSBoot.MarkerAt != nil {
				t.Fatalf("%+v %+v", result, evidence)
			}
			if (scenario == "loader-only" || scenario == "foreign-mac") != (evidence.BurnIn.HTTPSBoot.LoaderDeliveredAt != nil) {
				t.Fatalf("loader evidence %+v", evidence.BurnIn.HTTPSBoot)
			}
			if patches, resets := r.bmc.counts(); patches != 2 || !slices.Equal(resets, []string{"GracefulShutdown", "On"}) {
				t.Fatalf("%d patches, resets %v", patches, resets)
			}
		})
	}
}

func TestHTTPSBootDiagnosticRefusesBeforeAnyEffect(t *testing.T) {
	for _, scenario := range []string{"pending-override", "consumed-setup-boot", "disabled-uefi-http", "pending-uri", "root-missing", "root-present-control", "bodyless-root-control", "unidentified-control", "wrong-loader", "plan-digest", "no-uefi-http", "another-device", "secure-boot-on", "no-etag", "no-mode-unoffered"} {
		t.Run(scenario, func(t *testing.T) {
			r := newDiagRun(t)
			switch scenario {
			case "pending-override":
				r.bmc.enabled, r.bmc.target = "Once", "Pxe"
			case "consumed-setup-boot":
				r.bmc.enabled, r.bmc.target = "Disabled", "BiosSetup"
			case "disabled-uefi-http":
				r.bmc.enabled, r.bmc.target = "Disabled", "UefiHttp"
			case "pending-uri":
				r.bmc.uri = json.RawMessage(`"https://198.51.100.1/other.efi"`)
			case "root-missing":
				r.bmc.certificate = false
			case "root-present-control":
				r.worker.HTTPSBoot.Trust = TrustUnenrolledControl
			case "bodyless-root-control":
				r.worker.HTTPSBoot.Trust, r.bmc.dropBodies, r.bmc.booted = TrustUnenrolledControl, true, true
			case "unidentified-control":
				r.worker.HTTPSBoot.Trust, r.bmc.certificate, r.bmc.unidentified = TrustUnenrolledControl, false, true
			case "wrong-loader":
				r.evidence.digest = "sha256:" + strings.Repeat("3", 64)
			case "plan-digest":
				r.worker.HTTPSBoot.LoaderDigest = "sha256:" + strings.Repeat("4", 64)
			case "no-uefi-http":
				r.bmc.mode = "Legacy"
			case "another-device":
				r.worker.HTTPSBoot.Device = "server-example-002"
			case "secure-boot-on":
				on := true
				r.bmc.secureBoot = &on
			case "no-etag":
				r.bmc.noETag = true
			case "no-mode-unoffered":
				r.bmc.likeCX171()
				r.bmc.allowedModes = []string{"Legacy"}
			}
			result, _ := r.run(t)
			patches, resets := r.bmc.counts()
			if result.Phase != ops.PhaseFailed || patches != 0 || len(resets) != 0 {
				t.Fatalf("%+v after %d patches, resets %v", result, patches, resets)
			}
		})
	}
}

// The diagnostic reads nothing of a site's enrollment. For a Device the site
// does not enroll it runs on the target the admitted snapshot names, and a
// snapshot that does not fully name the target is refused before a
// credential is read or a connection opened.
func TestHTTPSBootDiagnosticRunsOnItsSnapshotTarget(t *testing.T) {
	r := newDiagRun(t)
	access := r.runner.Access.(site.RedfishAccess)
	read := &readCredentials{Credentials: access.Credentials}
	dials := 0
	access.Targets, access.Credentials, access.Snapshot = nil, read, site.SnapshotKinds("DeviceCommissioning")
	access.Dial = func(endpoint, username, password, pin string) (*redfish.Client, error) {
		dials++
		return redfish.NewPinnedClient(endpoint, username, password, pin, site.BMCRequestTimeout)
	}
	r.runner.Access = access
	r.work.Snapshot.Extra[custody.SnapshotSystemID] = "A"
	for name, test := range map[string]struct {
		change  func(*ops.DeviceSnapshot)
		reason  string
		message string
	}{
		"no-endpoint":  {func(s *ops.DeviceSnapshot) { s.BMCEndpoint = "" }, site.ReasonNotEnrolled, "no BMC endpoint"},
		"no-uuid":      {func(s *ops.DeviceSnapshot) { s.SystemUUID = "" }, site.ReasonNotEnrolled, "no system UUID"},
		"no-system-id": {func(s *ops.DeviceSnapshot) { s.Extra = nil }, site.ReasonNotEnrolled, "no Redfish System ID"},
		"no-key":       {func(s *ops.DeviceSnapshot) { s.BMCPublicKeySHA256 = "" }, site.ReasonPublicKeyMismatch, "no BMC TLS key"},
	} {
		incomplete := r.work
		test.change(&incomplete.Snapshot)
		_, refusal := access.Prepare(t.Context(), incomplete)
		if refusal == nil || refusal.Reason != test.reason || !strings.Contains(refusal.Message, test.message) || read.count != 0 || dials != 0 {
			t.Errorf("%s = %+v after %d credential reads and %d connections", name, refusal, read.count, dials)
		}
	}
	r.bmc.firmware = r.deliver(mac, true)
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.BurnIn == nil || evidence.BurnIn.Result != ops.BurnInPassed || !evidence.BurnIn.HTTPSBoot.Restored || read.count == 0 {
		t.Fatalf("%+v %+v", result, evidence)
	}
}

// A diagnostic the site does not serve for the Device is refused from the
// admitted inputs, before the site reads the Device's credential.
func TestADiagnosticTheSiteDoesNotServeReadsNoCredential(t *testing.T) {
	r := newDiagRun(t)
	access := r.runner.Access.(site.RedfishAccess)
	read := &readCredentials{Credentials: access.Credentials}
	access.Credentials = read
	r.runner.Access = access
	other := *r.worker.HTTPSBoot
	other.Device = "default/another-server"
	r.worker.HTTPSBoot = &other
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || result.Reason != ReasonUnsupportedTarget || !strings.Contains(result.Message, "not configured for this Device") || read.count != 0 || r.bmc.effectCount() != 0 {
		t.Fatalf("%+v after %d credential reads and %d effects", result, read.count, r.bmc.effectCount())
	}
}

// readCredentials counts the credential lookups.
type readCredentials struct {
	site.Credentials
	count int
}

func (c *readCredentials) Lookup(ctx context.Context, device string) (bmcdiscovery.Credential, bool, error) {
	c.count++
	return c.Credentials.Lookup(ctx, device)
}

func TestHTTPSBootDiagnosticNamesARootDroppedAtTheBoot(t *testing.T) {
	for dropped, name := range map[bool]string{true: "dropped", false: "kept"} {
		t.Run(name, func(t *testing.T) {
			r := newDiagRun(t)
			r.worker.Now = fastClock()
			r.bmc.dropAtBoot = dropped
			result, evidence := r.run(t)
			if result.Phase != ops.PhaseSucceeded || len(evidence.Mismatches) != 1 ||
				strings.Contains(evidence.Mismatches[0], "the BMC dropped the boot root at this boot; enroll it and run the diagnostic again") != dropped {
				t.Fatalf("%+v %+v", result, evidence)
			}
		})
	}
}

func TestHTTPSBootDiagnosticRefusesWhileARemovalWaits(t *testing.T) {
	r := newDiagRun(t)
	r.worker.Now = fastClock()
	if err := r.runner.Store.PutRecord(device, 0, rootRemovalRecord, rootRemovalWaiting, rootRemoval{RootSHA256: r.worker.HTTPSBoot.RootSHA256}); err != nil {
		t.Fatal(err)
	}
	result, _ := r.run(t)
	if patches, resets := r.bmc.counts(); result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "Boot the server once") || patches != 0 || len(resets) != 0 {
		t.Fatalf("%+v after %d patches, resets %v", result, patches, resets)
	}
}

func TestHTTPSBootDiagnosticControlRun(t *testing.T) {
	r := newDiagRun(t)
	r.worker.Now = fastClock()
	r.worker.HTTPSBoot.Trust = TrustUnenrolledControl
	r.bmc.certificate = false
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.BurnIn.Result != ops.BurnInFailed || !evidence.BurnIn.HTTPSBoot.OverrideConsumed || evidence.BurnIn.HTTPSBoot.LoaderDeliveredAt != nil {
		t.Fatalf("%+v %+v", result, evidence)
	}
}

func TestHTTPSBootDiagnosticFailuresRestoreOnceAndNeverResend(t *testing.T) {
	for _, scenario := range []string{"arm-rejected", "restore-rejected", "evidence-lost", "boot-order-changed", "no-off"} {
		t.Run(scenario, func(t *testing.T) {
			r := newDiagRun(t)
			r.worker.Now = fastClock()
			wantPatches, wantResets, wantPhase := 2, []string{"GracefulShutdown", "On"}, ops.PhaseFailed
			wantMessage := map[string]string{
				"arm-rejected":       "the BMC rejected the HTTP boot override; nothing was applied",
				"restore-rejected":   "the boot settings restore is unverified: the BMC rejected the restore; the override may still be armed",
				"evidence-lost":      "the boot service lost its delivery records; the delivery is unknown",
				"boot-order-changed": "the boot settings restore is unverified: the boot settings after the restore differ from the record; BootOrder, BootNext or the override changed",
				"no-off":             "the graceful shutdown was sent and Off was not observed",
			}[scenario]
			switch scenario {
			case "arm-rejected":
				r.bmc.rejectArm = true
				wantPatches, wantResets, wantPhase = 1, nil, ops.PhaseFailed
			case "restore-rejected":
				r.bmc.rejectRestore = true
				r.bmc.firmware = r.deliver(mac, true)
				wantPatches = 3
			case "evidence-lost":
				r.bmc.firmware = func(*diagBMC) {
					r.evidence.mu.Lock()
					r.evidence.instance = "instance-b"
					r.evidence.mu.Unlock()
				}
			case "boot-order-changed":
				r.bmc.firmware = func(d *diagBMC) {
					d.mu.Lock()
					d.bootOrder = []string{"Boot0003", "Boot0000", "Boot0001", "Boot0002"}
					d.mu.Unlock()
					r.deliver(mac, true)(d)
				}
			case "no-off":
				r.bmc.noOff = true
				wantResets = []string{"GracefulShutdown"}
			}
			result, _ := r.run(t)
			patches, resets := r.bmc.counts()
			if result.Phase != wantPhase || patches != wantPatches || !slices.Equal(resets, wantResets) {
				t.Fatalf("%+v after %d patches, resets %v", result, patches, resets)
			}
			if result.Message != wantMessage {
				t.Fatalf("status message %q, want %q", result.Message, wantMessage)
			}
			if again, _ := r.run(t); again.Phase != result.Phase || again.Message != result.Message {
				t.Fatal("rerun changed the result")
			}
			if p, rs := r.bmc.counts(); p != patches || len(rs) != len(resets) {
				t.Fatal("rerun sent another effect")
			}
		})
	}
}

func TestHTTPSBootDiagnosticResumesWithoutSecondPowerOn(t *testing.T) {
	r := newDiagRun(t)
	ctx, cancel := context.WithCancel(context.Background())
	r.bmc.firmware = func(d *diagBMC) {
		cancel()
		r.deliver(mac, true)(d)
	}
	r.runner.Kinds["DeviceCommissioning"] = r.worker
	if _, err := r.runner.Run(ctx, r.work); err == nil {
		t.Fatal("a stopped worker stored a result")
	}
	if patches, resets := r.bmc.counts(); patches != 1 || !slices.Equal(resets, []string{"GracefulShutdown", "On"}) {
		t.Fatalf("before resume: %d patches, resets %v", patches, resets)
	}
	r.bmc.firmware = nil
	result, evidence := r.run(t)
	if result.Phase != ops.PhaseSucceeded || evidence.BurnIn.Result != ops.BurnInPassed || !evidence.BurnIn.HTTPSBoot.Restored {
		t.Fatalf("%+v %+v", result, evidence)
	}
	if patches, resets := r.bmc.counts(); patches != 2 || !slices.Equal(resets, []string{"GracefulShutdown", "On"}) {
		t.Fatalf("after resume: %d patches, resets %v", patches, resets)
	}
}

func TestTheFakeBMCDropsEveryCopyOfAStagedCertificateAtBoot(t *testing.T) {
	for name, test := range map[string]struct {
		delete      []string
		certificate bool
		left        []string
	}{
		"one earlier copy of two":       {[]string{"earlier-2"}, true, []string{"copy-1"}},
		"an earlier and the current":    {[]string{"earlier-1", "2"}, false, nil},
		"the current beside an earlier": {[]string{"2"}, false, []string{"earlier-1", "earlier-2"}},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDiagBMC(t)
			d.stageRemovals, d.earlierPEM, d.olderCopies = true, testRootPEM(t), []string{"earlier-1", "copy-1", "earlier-2"}
			send := func(method, path, body string) int {
				request := httptest.NewRequest(method, path, strings.NewReader(body))
				request.SetBasicAuth("operator", "synthetic-secret")
				recorder := httptest.NewRecorder()
				d.ServeHTTP(recorder, request)
				return recorder.Code
			}
			for _, id := range test.delete {
				if code := send(http.MethodDelete, "/redfish/v1/Systems/A/Boot/Certificates/"+id, ""); code != http.StatusAccepted {
					t.Fatalf("DELETE %s answered %d", id, code)
				}
			}
			d.mu.Lock()
			listedBefore := d.certificate && len(d.olderCopies) == 3
			d.mu.Unlock()
			if code := send(http.MethodPost, "/redfish/v1/Systems/A/Actions/ComputerSystem.Reset", `{"ResetType":"On"}`); code != http.StatusAccepted {
				t.Fatalf("reset answered %d", code)
			}
			d.mu.Lock()
			defer d.mu.Unlock()
			if !listedBefore || d.certificate != test.certificate || !slices.Equal(d.olderCopies, test.left) {
				t.Fatalf("before the boot all listed %v; after it enrolled %v, left %v", listedBefore, d.certificate, d.olderCopies)
			}
		})
	}
}
