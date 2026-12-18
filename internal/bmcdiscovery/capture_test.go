package bmcdiscovery

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"go.datum.net/fleet/internal/bmccapture"
	"go.datum.net/fleet/internal/bmctest"
)

func TestCaptureWritesOneBMCAndNothingElse(t *testing.T) {
	bmc := bmctest.New(t, bmctest.SystemFails)
	d := device("example-device-01", bmc.URL)
	h := newHarness(t, d, secret("example-device-01", bmc.Pin), device("example-device-02", bmc.URL), secret("example-device-02", ""), device("example-device-03", bmc.URL))
	bmc.Serve("/redfish/v1/Managers/Self", `{"Id":"Self","Model":"Example SYNTHETIC-0001","Description":"operator synthetic-secret on example-device-01 for claim-example-device-01"}`)
	config := Config{Project: project, DeviceNamespaces: []string{deviceNS}, CredentialNamespace: credNS, RequestTimeout: metav1.Duration{Duration: 5 * time.Second}}

	for name, want := range map[string]string{
		"example-device-01":              "<namespace>/<name>",
		"elsewhere/example-device-01":    "<namespace>/<name>",
		deviceNS + "/no-such-device":     "does not exist",
		deviceNS + "/example-device-02":  "no operator has approved",
		deviceNS + "/example-device-03":  "no credential Secret",
		deviceNS + "/example-device-01/": "does not exist",
	} {
		var out bytes.Buffer
		if err := Capture(context.Background(), config, h.c, h.r.Secrets, name, &out); err == nil || !strings.Contains(err.Error(), want) || out.Len() != 0 {
			t.Errorf("%s: err = %v, want %q", name, err, want)
		}
	}
	if len(bmc.Requests()) != 0 {
		t.Fatalf("a refused capture contacted the BMC: %v", bmc.Requests())
	}

	var out bytes.Buffer
	if err := Capture(context.Background(), config, h.c, h.r.Secrets, deviceNS+"/example-device-01", &out); err != nil {
		t.Fatal(err)
	}
	var bundle bmccapture.Bundle
	if err := json.Unmarshal(out.Bytes(), &bundle); err != nil || bundle.SystemReads != 1 || bundle.Stopped != "" {
		t.Fatalf("bundle = %+v, %v", bundle, err)
	}
	for _, private := range []string{"SYNTHETIC-0001", "operator", "synthetic-secret", "example-device-01", "127.0.0.1", bmc.Pin, bmctest.SystemUUID} {
		if strings.Contains(out.String(), private) {
			t.Errorf("%q survived", private)
		}
	}
	for _, request := range bmc.Requests() {
		if !strings.HasPrefix(request, "GET ") {
			t.Errorf("sent %s", request)
		}
	}
	if len(h.writes) != 0 {
		t.Errorf("wrote %v to Milo", h.writes)
	}
}
