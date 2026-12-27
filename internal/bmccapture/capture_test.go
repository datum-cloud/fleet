package bmccapture

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.datum.net/fleet/internal/bmctest"
	"go.datum.net/fleet/internal/redfish"
)

func pinned(t *testing.T, bmc *bmctest.Server, pin string, timeout time.Duration) *redfish.Client {
	t.Helper()
	client, err := redfish.NewPinnedClient(bmc.URL, bmctest.Username, bmctest.Password, pin, timeout)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func capture(t *testing.T, bmc Reader, known ...string) (Bundle, string) {
	t.Helper()
	bundle, err := Capture(context.Background(), bmc, known)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(bundle); err != nil {
		t.Fatal(err)
	}
	return bundle, out.String()
}

func answer(t *testing.T, bundle Bundle, path string) Response {
	t.Helper()
	index := slices.IndexFunc(bundle.Responses, func(r Response) bool { return r.Path == path && !r.Anonymous })
	if index < 0 {
		t.Fatalf("no response for %s", path)
	}
	return bundle.Responses[index]
}

func TestACaptureReadsEachPageOnceWithGETs(t *testing.T) {
	bmc := bmctest.New(t, bmctest.Fault{})
	bundle, _ := capture(t, pinned(t, bmc, bmc.Pin, 5*time.Second))
	if bundle.Format != Format || bundle.Stopped != "" || bundle.SystemReads != 1 || bundle.Requests != len(bmc.Requests()) {
		t.Fatalf("bundle = %+v", bundle)
	}
	requests := bmc.Requests()
	if requests[0] != "GET /redfish/v1" {
		t.Errorf("the first request is %q, want an anonymous root", requests[0])
	}
	seen := map[string]bool{}
	for _, request := range requests {
		if !strings.HasPrefix(request, "GET ") || seen[request] {
			t.Errorf("sent %q twice or not as a GET", request)
		}
		seen[request] = true
	}
	for _, path := range []string{bmctest.SystemPath, "/redfish/v1/Managers/Self", "/redfish/v1/Managers/Self/ResetActionInfo", "/redfish/v1/TaskService/Tasks"} {
		if !seen["GET "+path+" authenticated"] {
			t.Errorf("did not read %s", path)
		}
	}
	for request := range seen {
		if strings.Contains(request, "LogServices") || strings.Contains(request, "Certificates") {
			t.Errorf("read a page Fleet does not use: %s", request)
		}
	}
}

func TestACaptureOfEachFault(t *testing.T) {
	t.Run("the System fails and the rest answers", func(t *testing.T) {
		bmc := bmctest.New(t, bmctest.SystemFails)
		bundle, _ := capture(t, pinned(t, bmc, bmc.Pin, 5*time.Second))
		system := answer(t, bundle, bmctest.SystemPath)
		if system.Status != http.StatusInternalServerError || system.ContentType != "text/html" || !strings.HasPrefix(system.Text, "<pre>[web.lua] Error in RequestHandler, thread: redacted-") || !strings.HasSuffix(system.Text, " is dead. </pre>") {
			t.Errorf("System = %+v", system)
		}
		if manager := answer(t, bundle, "/redfish/v1/Managers/Self"); manager.Document.(map[string]any)["FirmwareVersion"] != "1.46.20260616" {
			t.Errorf("Manager = %+v", manager)
		}
		if bundle.SystemReads != 1 || bundle.Stopped != "" {
			t.Errorf("bundle = %+v", bundle)
		}
	})
	t.Run("Redfish refuses everyone", func(t *testing.T) {
		for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
			bmc := bmctest.New(t, bmctest.Fault{RefuseStatus: status})
			bundle, _ := capture(t, pinned(t, bmc, bmc.Pin, 5*time.Second))
			if want := []string{"GET /redfish/v1", "GET /redfish/v1 authenticated"}; !slices.Equal(bmc.Requests(), want) {
				t.Errorf("requests = %v, want the credential sent once", bmc.Requests())
			}
			if bundle.Stopped != refused || bundle.Responses[0].Status != status || bundle.Responses[1].Status != status {
				t.Errorf("bundle = %+v", bundle)
			}
		}
	})
	t.Run("Redfish never replies", func(t *testing.T) {
		bmc := bmctest.New(t, bmctest.NeverReplies)
		// Long enough for the TLS handshake on a busy runner: a request that
		// ends in the handshake is another failure than no reply.
		bundle, _ := capture(t, pinned(t, bmc, bmc.Pin, 2*time.Second))
		if bundle.Stopped != unanswered || bundle.Requests != maxUnanswered || bundle.Responses[0].Failure != failedNoReply {
			t.Errorf("bundle = %+v", bundle)
		}
	})
	t.Run("another key", func(t *testing.T) {
		bmc := bmctest.New(t, bmctest.Fault{})
		_, err := Capture(context.Background(), pinned(t, bmc, strings.Repeat("0", 64), 5*time.Second), nil)
		if !errors.Is(err, redfish.ErrPinMismatch) || len(bmc.Requests()) != 0 {
			t.Errorf("err = %v after %v", err, bmc.Requests())
		}
	})
}

func TestARedactedCaptureReadsLikeTheOriginal(t *testing.T) {
	original := bmctest.New(t, bmctest.Fault{})
	bundle, _ := capture(t, pinned(t, original, original.Pin, 5*time.Second), bmctest.SystemUUID)
	replay := bmctest.New(t, bmctest.Fault{})
	for _, response := range bundle.Responses {
		if response.Status != http.StatusOK {
			continue
		}
		document, err := json.Marshal(response.Document)
		if err != nil {
			t.Fatal(err)
		}
		replay.Serve(strings.TrimSuffix(response.Path, "/"), string(document))
	}
	read := func(bmc *bmctest.Server) redfish.Inventory {
		inventory, err := pinned(t, bmc, bmc.Pin, 5*time.Second).Inventory(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return inventory
	}
	want, got := read(original), read(replay)
	if got.Systems[0].UUID == want.Systems[0].UUID || got.Systems[0].UUID == "" {
		t.Errorf("UUID = %q", got.Systems[0].UUID)
	}
	got.Systems[0].UUID = want.Systems[0].UUID
	if !reflect.DeepEqual(got, want) {
		t.Errorf("replayed\n%+v\nwant\n%+v", got, want)
	}
}

type pages map[string]redfish.Response

func (p pages) Read(_ context.Context, path string, _ bool) (redfish.Response, error) {
	if path != root+"/" && strings.HasSuffix(path, "/") {
		return redfish.Response{}, fmt.Errorf("unexpected path %s", path)
	}
	page, ok := p[strings.TrimSuffix(path, "/")]
	if !ok {
		page.Status = http.StatusNotFound
	}
	return page, nil
}

func (p pages) json(path, body string) {
	p[path] = redfish.Response{Status: http.StatusOK, ContentType: "application/json; charset=hunter2", Body: []byte(body)}
}

const (
	plantedSerial   = "EXAMPLE7SERIAL"
	plantedMAC      = "00:00:5E:00:53:AB"
	plantedUUID     = "deadbeef-0000-4000-8000-00000000c0de"
	plantedAddress  = "198.51.100.77"
	plantedIPv6     = "2001:db8::beef"
	plantedPassword = "hunter2-Enabled"
	plantedUser     = "fleetop"
	plantedHost     = "bmc-rack9.example.com"
	plantedAsset    = "ASSET-4471"
	plantedToken    = "eyJhbGciOiJub25lIn0"
)

func planted() pages {
	p := pages{}
	p.json("/redfish/v1", `{"RedfishVersion":"1.15.0","UUID":"`+plantedUUID+`","Name":"Root Service of `+plantedHost+`","Systems":{"@odata.id":"/redfish/v1/Systems"},"Managers":{"@odata.id":"/redfish/v1/Managers"}}`)
	p.json("/redfish/v1/Systems", `{"Members":[{"@odata.id":"/redfish/v1/Systems/`+plantedSerial+`"}]}`)
	p.json("/redfish/v1/Systems/"+plantedSerial, `{
		"Id":"`+plantedSerial+`","UUID":"`+strings.ToUpper(plantedUUID)+`","SerialNumber":"`+plantedSerial+`","AssetTag":"`+plantedAsset+`","HostName":"`+plantedHost+`",
		"Manufacturer":"Example Vendor","Model":"Example 1U S/N `+plantedSerial+`","BiosVersion":"`+plantedAddress+`","PowerState":"On","SKU":"On",
		"Description":"Server at `+plantedHost+` (`+plantedAddress+`)",
		"Status":{"State":"`+plantedPassword+`","Health":"OK"},
		"EthernetInterfaces":{"@odata.id":"/redfish/v1/Systems/`+plantedSerial+`/EthernetInterfaces"},
		"Boot":{"HttpBootUri":"https://`+plantedUser+`:`+plantedPassword+`@`+plantedAddress+`/`+plantedToken+`","BootOrder":["Boot0001"],"BootSourceOverrideTarget":"UefiHttp"},
		"Oem":{"`+plantedHost+`":{"`+plantedMAC+`":4471447144714471,"Count":`+"447144714471"+`},"Session":"`+plantedToken+`","CapacityBytes":960197124096,"Hidden":["`+plantedPassword+`",["`+plantedIPv6+`"]],
			"Systems.`+plantedAddress+`":true,"Power":"Power.`+plantedAddress+`"},
		"Attributes":{"IPv4HTTPSupport":"Enabled","AdminPassword":"`+plantedPassword+`"}}`)
	p.json("/redfish/v1/Systems/"+plantedSerial+"/EthernetInterfaces", `{"Members":[{"@odata.id":"/redfish/v1/Systems/`+plantedSerial+`/EthernetInterfaces/00005E0053AB"}]}`)
	p.json("/redfish/v1/Systems/"+plantedSerial+"/EthernetInterfaces/00005E0053AB", `{"Id":"00005E0053AB","MACAddress":"`+plantedMAC+`","LinkStatus":"LinkUp","SpeedMbps":25000,"IPv4Addresses":[{"Address":"`+plantedAddress+`"}]}`)
	p.json("/redfish/v1/Managers", `{"Members":[{"@odata.id":"/redfish/v1/Managers/1"},{"@odata.id":"/redfish/v1/Managers/2"}]}`)
	p["/redfish/v1/Managers/1"] = redfish.Response{Status: http.StatusInternalServerError, ContentType: "text/html", Body: []byte(
		`<html><h1>Internal Server Error</h1> login ` + plantedUser + `:` + plantedPassword + ` from ` + plantedAddress + ` [` + plantedIPv6 + `] on ` + plantedHost +
			` serial=` + plantedSerial + ` mac ` + plantedMAC + ` Authorization: Basic ` + plantedToken + `== asset "` + plantedAsset + `"</html>`)}
	p["/redfish/v1/Managers/2"] = redfish.Response{Status: http.StatusBadRequest, ContentType: "application/json", Body: []byte(
		`{"error":{"code":"Base.1.10.GeneralError","message":"See ExtendedInfo.","@Message.ExtendedInfo":[{"MessageId":"Base.1.10.PropertyValueNotInList",
			"Message":"The value '` + plantedPassword + `' for the property BootSourceOverrideTarget is not a format that ` + plantedHost + ` can accept.","MessageArgs":["` + plantedToken + `","BootOrder"]}]}}`)}
	return p
}

func TestPlantedIdentifiersDoNotSurvive(t *testing.T) {
	bundle, out := capture(t, planted(), plantedUser, plantedPassword)
	for _, secret := range []string{plantedSerial, plantedMAC, plantedUUID, plantedAddress, plantedIPv6, plantedPassword, plantedUser, plantedHost, plantedAsset, plantedToken,
		"hunter2", "rack9", "example.com", "198", "beef", "4471", "00005E0053AB", "AdminPassword", "Authorization"} {
		if strings.Contains(strings.ToLower(out), strings.ToLower(secret)) || strings.Contains(canonical(out), canonical(secret)) {
			t.Errorf("%q survived", secret)
		}
	}
	if t.Failed() {
		t.Log(out)
	}
	for _, kept := range []string{`"BootSourceOverrideTarget":"UefiHttp"`, `"PowerState":"On"`, `"Manufacturer":"Example Vendor"`, `"IPv4HTTPSupport":"Enabled"`, `"SpeedMbps":25000`,
		`"CapacityBytes":960197124096`, `"BootOrder":["Boot0001"]`, `"MessageId":"Base.1.10.PropertyValueNotInList"`, "Internal Server Error", "for the property BootSourceOverrideTarget is not a format that"} {
		if !strings.Contains(out, kept) {
			t.Errorf("lost %s", kept)
		}
	}
	if bundle.SystemReads != 1 {
		t.Errorf("System reads = %d", bundle.SystemReads)
	}
}

func TestReplacedIdentifiersStillLineUp(t *testing.T) {
	bundle, _ := capture(t, planted(), plantedUser, plantedPassword)
	document := func(path string) map[string]any { return answer(t, bundle, path).Document.(map[string]any) }
	link := func(value any) string { return value.(map[string]any)["@odata.id"].(string) }
	member := func(path string) string { return link(document(path)["Members"].([]any)[0]) }
	system := document(member("/redfish/v1/Systems"))
	if system["Id"] != system["SerialNumber"] || !strings.HasSuffix(member("/redfish/v1/Systems"), "/"+system["Id"].(string)) {
		t.Errorf("Id %v and serial %v do not match %s", system["Id"], system["SerialNumber"], member("/redfish/v1/Systems"))
	}
	if service := document("/redfish/v1/"); service["UUID"] != system["UUID"] {
		t.Errorf("UUIDs %v and %v do not match", service["UUID"], system["UUID"])
	}
	nic := document(member(link(system["EthernetInterfaces"])))
	if address := nic["MACAddress"].(string); nic["Id"] != strings.ReplaceAll(address, ":", "") || !strings.HasPrefix(address, "02:00:00:00:") {
		t.Errorf("NIC Id %v does not match %v", nic["Id"], address)
	}
}

func TestACaptureCannotBeLedAstray(t *testing.T) {
	p := pages{}
	p.json("/redfish/v1", `{"Systems":{"@odata.id":"/redfish/v1/Systems"},"Managers":{"@odata.id":"https://198.51.100.9/redfish/v1/Managers"},"Chassis":{"@odata.id":"/etc/passwd"}}`)
	p.json("/redfish/v1/Systems", `{"Members":[{"@odata.id":"/redfish/v1/Systems/1"},{"@odata.id":"/redfish/v1/systems/1/"},{"@odata.id":"/redfish/v1/Systems//1"},
		{"@odata.id":"/redfish/v1/Systems/%31"},{"@odata.id":"/redfish/v1/Systems/1?again"},{"@odata.id":"/redfish/v1/Systems/1#/Boot"}],"Members@odata.nextLink":"/redfish/v1/Systems?$skip=1"}`)
	p.json("/redfish/v1/Systems?$skip=1", `{"Members":[],"Members@odata.nextLink":"/redfish/v1/Systems/1?$skip=2"}`)
	p.json("/redfish/v1/Systems/1", `{"Members":[],"Members@odata.nextLink":"/redfish/v1/Systems/1?page=2","Storage":{"@odata.id":"/redfish/v1/Systems/1"}}`)
	bundle, _ := capture(t, p)
	var paths []string
	for _, response := range bundle.Responses {
		paths = append(paths, response.Path)
	}
	if want := []string{"/redfish/v1/", "/redfish/v1/", "/redfish/v1/Systems", "/redfish/v1/Systems?redacted", "/redfish/v1/Systems/1"}; !slices.Equal(paths, want) || bundle.SystemReads != 1 {
		t.Errorf("read %v, %d System reads, want %v", paths, bundle.SystemReads, want)
	}
}

func TestACaptureIsBounded(t *testing.T) {
	p := pages{}
	p.json("/redfish/v1", `{"Chassis":{"@odata.id":"/redfish/v1/Chassis"}}`)
	var members []string
	for i := range 2 * maxRequests {
		members = append(members, fmt.Sprintf(`{"@odata.id":"/redfish/v1/Chassis/%d"}`, i))
	}
	p.json("/redfish/v1/Chassis", `{"Members":[`+strings.Join(members, ",")+`]}`)
	if bundle, _ := capture(t, p); bundle.Stopped != outOfRequests || bundle.Requests != maxRequests {
		t.Errorf("stopped %q after %d requests", bundle.Stopped, bundle.Requests)
	}
	large := redfish.Response{Status: http.StatusOK, ContentType: "text/plain", Body: bytes.Repeat([]byte("x"), 1<<20)}
	for i := range 2 * maxRequests {
		p[fmt.Sprintf("/redfish/v1/Chassis/%d", i)] = large
	}
	if bundle, out := capture(t, p); bundle.Stopped != outOfBytes || bundle.Requests > 20 || len(out) > 1<<16 {
		t.Errorf("stopped %q after %d requests with %d bytes", bundle.Stopped, bundle.Requests, len(out))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if bundle, err := Capture(ctx, p, nil); err != nil || bundle.Stopped != outOfTime {
		t.Errorf("bundle = %+v, %v", bundle, err)
	}
}
