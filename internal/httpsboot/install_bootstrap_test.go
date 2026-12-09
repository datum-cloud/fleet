package httpsboot

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"go.datum.net/fleet/internal/sealed"
)

const userDataMarker = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAISyntheticUserDataMarker ops@example"

var bootstrapSalt = bytes.Repeat([]byte{0x5a}, BootstrapSaltBytes)

// bootstrapData is an encoded sealed payload of exactly size bytes whose
// user-data holds userDataMarker.
func bootstrapData(t *testing.T, size int) []byte {
	t.Helper()
	prefix := `{"userData":"#cloud-config\nusers: [` + userDataMarker + `]\n`
	if size < len(prefix)+2 {
		t.Fatalf("a payload of %d bytes cannot hold the marker", size)
	}
	return []byte(prefix + strings.Repeat("x", size-len(prefix)-2) + `"}`)
}

func withBootstrap(t *testing.T, config InstallConfig, size int) InstallConfig {
	t.Helper()
	data := bootstrapData(t, size)
	config.Bootstrap = &BootstrapConfig{Digest: sealed.Digest(bootstrapSalt, data), Salt: bootstrapSalt, Data: data}
	return config
}

// padded is value's JSON followed by spaces to exactly size bytes.
func padded(t *testing.T, value any, size int) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > size {
		t.Fatalf("the body is %d bytes, over the %d to pad to", len(data), size)
	}
	return append(data, bytes.Repeat([]byte(" "), size-len(data))...)
}

func TestBootstrapLimitsMatchTheSealedStore(t *testing.T) {
	if MaxBootstrapDataBytes != sealed.MaxEncodedBytes {
		t.Fatalf("MaxBootstrapDataBytes = %d, sealed.MaxEncodedBytes = %d", MaxBootstrapDataBytes, sealed.MaxEncodedBytes)
	}
	if MaxBootstrapInstallConfigBytes != 192<<10 || MaxBootstrapOpenRequestBytes != 208<<10 || MaxInstallConfigBytes != 8<<10 || MaxOpenRequestBytes != 16<<10 {
		t.Fatal("the config and open request limits are not the design's")
	}
	config := withBootstrap(t, renderedConfig(t), MaxBootstrapDataBytes)
	config.Hostname = strings.Repeat(strings.Repeat("a", 63)+".", 3) + strings.Repeat("a", 61)
	config.Report.Expires = "2026-12-05T13:00:00Z"
	if err := config.ValidateRendered(); err != nil {
		t.Fatalf("a config with the largest bootstrap data does not fit: %v", err)
	}
	request := openRequest(t)
	request.Config = config
	if data, _ := json.Marshal(request); len(data) > MaxBootstrapOpenRequestBytes {
		t.Fatalf("an open request with the largest bootstrap data is %d bytes", len(data))
	}
}

func TestNewInstallConfigFieldsRoundTrip(t *testing.T) {
	for name, change := range map[string]func(*InstallConfig){
		"none":        func(*InstallConfig) {},
		"hostname":    func(c *InstallConfig) { c.Hostname = "server-example" },
		"dotted name": func(c *InstallConfig) { c.Hostname = "server-example.dfw.example" },
		"expiry":      func(c *InstallConfig) { c.Report.Expires = "2026-12-05T13:00:00Z" },
		"offset":      func(c *InstallConfig) { c.Report.Expires = "2026-12-05T07:00:00.5-06:00" },
		"bootstrap":   func(c *InstallConfig) { *c = withBootstrap(t, *c, 256) },
		"all of them": func(c *InstallConfig) {
			*c = withBootstrap(t, *c, 256)
			c.Hostname = "a"
			c.Report.Expires = "2026-12-05T13:00:00Z"
		},
		"largest data": func(c *InstallConfig) { *c = withBootstrap(t, *c, MaxBootstrapDataBytes) },
	} {
		t.Run(name, func(t *testing.T) {
			rendered := renderedConfig(t)
			change(&rendered)
			if err := rendered.ValidateRendered(); err != nil {
				t.Fatalf("rendered: %v", err)
			}
			served := rendered.WithStatus(contractEndpoint, contractCap)
			data, _ := json.Marshal(served)
			decoded, err := DecodeInstallConfig(bytes.NewReader(data))
			if err != nil {
				t.Fatalf("served: %v", err)
			}
			if !reflect.DeepEqual(decoded, served) {
				t.Fatal("the served config did not round trip")
			}
			request := openRequest(t)
			request.Config = rendered
			data, _ = json.Marshal(request)
			got, err := DecodeOpenRequest(bytes.NewReader(data), WindowKey(contractOp))
			if err != nil {
				t.Fatalf("open request: %v", err)
			}
			if !reflect.DeepEqual(got, request) {
				t.Fatal("the open request did not round trip")
			}
		})
	}
}

func TestNewInstallConfigFieldsRefused(t *testing.T) {
	for name, test := range map[string]struct {
		change  func(*InstallConfig)
		message string
	}{
		"an upper-case hostname": {func(c *InstallConfig) { c.Hostname = "Server" }, "hostname"},
		"an underscore":          {func(c *InstallConfig) { c.Hostname = "server_example" }, "hostname"},
		"a leading hyphen":       {func(c *InstallConfig) { c.Hostname = "-server" }, "hostname"},
		"a trailing hyphen":      {func(c *InstallConfig) { c.Hostname = "server-.example" }, "hostname"},
		"an empty label":         {func(c *InstallConfig) { c.Hostname = "server..example" }, "hostname"},
		"a trailing dot":         {func(c *InstallConfig) { c.Hostname = "server." }, "hostname"},
		"a 64-character label":   {func(c *InstallConfig) { c.Hostname = strings.Repeat("a", 64) }, "hostname"},
		"a 254-character name": {func(c *InstallConfig) {
			c.Hostname = strings.Repeat(strings.Repeat("a", 63)+".", 3) + strings.Repeat("a", 62)
		}, "hostname"},
		"a quote":                       {func(c *InstallConfig) { c.Hostname = `a"b` }, "hostname"},
		"a newline":                     {func(c *InstallConfig) { c.Hostname = "a\nb" }, "hostname"},
		"a date without a time":         {func(c *InstallConfig) { c.Report.Expires = "2026-12-05" }, "report expiry is not an RFC 3339 time"},
		"a time without a zone":         {func(c *InstallConfig) { c.Report.Expires = "2026-12-05T13:00:00" }, "report expiry is not an RFC 3339 time"},
		"seconds since the epoch":       {func(c *InstallConfig) { c.Report.Expires = "1796475600" }, "report expiry is not an RFC 3339 time"},
		"a space for T":                 {func(c *InstallConfig) { c.Report.Expires = "2026-12-05 13:00:00Z" }, "report expiry is not an RFC 3339 time"},
		"an unpinned bootstrap digest":  {func(c *InstallConfig) { c.Bootstrap.Digest = "latest" }, "bootstrap digest is not sha256:<hex>"},
		"an upper-case bootstrap hex":   {func(c *InstallConfig) { c.Bootstrap.Digest = strings.ToUpper(c.Bootstrap.Digest) }, "bootstrap digest is not sha256:<hex>"},
		"no salt":                       {func(c *InstallConfig) { c.Bootstrap.Salt = nil }, "bootstrap salt is not 32 bytes"},
		"a short salt":                  {func(c *InstallConfig) { c.Bootstrap.Salt = c.Bootstrap.Salt[:31] }, "bootstrap salt is not 32 bytes"},
		"a long salt":                   {func(c *InstallConfig) { c.Bootstrap.Salt = append(c.Bootstrap.Salt, 0) }, "bootstrap salt is not 32 bytes"},
		"no data":                       {func(c *InstallConfig) { c.Bootstrap.Data = nil }, "bootstrap data is empty"},
		"data one byte over the bound":  {func(c *InstallConfig) { c.Bootstrap.Data = bootstrapData(t, MaxBootstrapDataBytes+1) }, "bootstrap data is over 98304 bytes"},
		"an empty bootstrap":            {func(c *InstallConfig) { c.Bootstrap = &BootstrapConfig{} }, "bootstrap digest"},
		"data far over the bound":       {func(c *InstallConfig) { c.Bootstrap.Data = bootstrapData(t, 4*MaxBootstrapDataBytes) }, "bootstrap data is over"},
		"a hostname with another field": {func(c *InstallConfig) { c.Hostname = "a b" }, "hostname"},
	} {
		t.Run(name, func(t *testing.T) {
			config := withBootstrap(t, renderedConfig(t), 256)
			test.change(&config)
			for form, err := range map[string]error{"rendered": config.ValidateRendered(), "served": config.WithStatus(contractEndpoint, contractCap).Validate()} {
				if err == nil || !strings.Contains(err.Error(), test.message) {
					t.Errorf("%s: err %v, want one naming %q", form, err, test.message)
				}
				if err != nil && strings.Contains(err.Error(), userDataMarker) {
					t.Errorf("%s: the refusal quotes the user-data: %v", form, err)
				}
			}
		})
	}
}

func TestNewInstallConfigFieldsStrictDecode(t *testing.T) {
	served := withBootstrap(t, renderedConfig(t), 256).WithStatus(contractEndpoint, contractCap)
	data, _ := json.Marshal(served)
	var fields map[string]any
	_ = json.Unmarshal(data, &fields)
	mutate := func(change func(map[string]any)) []byte {
		copied := map[string]any{}
		raw, _ := json.Marshal(fields)
		_ = json.Unmarshal(raw, &copied)
		change(copied)
		out, _ := json.Marshal(copied)
		return out
	}
	bootstrap := func(m map[string]any) map[string]any { return m["bootstrap"].(map[string]any) }
	for name, body := range map[string][]byte{
		"an unknown bootstrap field":  mutate(func(m map[string]any) { bootstrap(m)["userData"] = "x" }),
		"data that is not base64":     mutate(func(m map[string]any) { bootstrap(m)["data"] = userDataMarker }),
		"a salt that is not base64":   mutate(func(m map[string]any) { bootstrap(m)["salt"] = "!" }),
		"a redacted bootstrap":        mutate(func(m map[string]any) { m["bootstrap"] = redactedToken }),
		"a numeric expiry":            mutate(func(m map[string]any) { m["report"].(map[string]any)["expires"] = 1796475600 }),
		"a malformed expiry":          mutate(func(m map[string]any) { m["report"].(map[string]any)["expires"] = "tomorrow" }),
		"a hostname that is a number": mutate(func(m map[string]any) { m["hostname"] = 1 }),
		"a bad hostname":              mutate(func(m map[string]any) { m["hostname"] = "Server" }),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := DecodeInstallConfig(bytes.NewReader(body))
			if err == nil {
				t.Fatal("decoded")
			}
			if strings.Contains(err.Error(), userDataMarker) || strings.Contains(err.Error(), base64.StdEncoding.EncodeToString(served.Bootstrap.Data)[:40]) {
				t.Fatalf("the refusal quotes the user-data: %v", err)
			}
		})
	}
}

func TestBootstrapBodyLimits(t *testing.T) {
	key := WindowKey(contractOp)
	plain := renderedConfig(t).WithStatus(contractEndpoint, contractCap)
	carrying := withBootstrap(t, renderedConfig(t), 256).WithStatus(contractEndpoint, contractCap)
	plainRequest := openRequest(t)
	carryingRequest := openRequest(t)
	carryingRequest.Config = withBootstrap(t, carryingRequest.Config, 256)
	decodeConfig := func(body []byte) error { _, err := DecodeInstallConfig(bytes.NewReader(body)); return err }
	decodeRequest := func(body []byte) error { _, err := DecodeOpenRequest(bytes.NewReader(body), key); return err }
	for name, test := range map[string]struct {
		value  any
		limit  int
		decode func([]byte) error
	}{
		"a config without bootstrap data":        {plain, MaxInstallConfigBytes, decodeConfig},
		"a config with bootstrap data":           {carrying, MaxBootstrapInstallConfigBytes, decodeConfig},
		"an open request without bootstrap data": {plainRequest, MaxOpenRequestBytes, decodeRequest},
		"an open request with bootstrap data":    {carryingRequest, MaxBootstrapOpenRequestBytes, decodeRequest},
	} {
		t.Run(name, func(t *testing.T) {
			if err := test.decode(padded(t, test.value, test.limit)); err != nil {
				t.Fatalf("a body of exactly %d bytes was refused: %v", test.limit, err)
			}
			want := fmt.Sprintf("the body is over %d bytes", test.limit)
			if err := test.decode(padded(t, test.value, test.limit+1)); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("a body of %d bytes: err %v, want %q", test.limit+1, err, want)
			}
		})
	}
}

func TestEndpointCarriesBootstrapConfigsAtTheLimit(t *testing.T) {
	f := newInstallFixture(t)
	request := f.defaultRequest()
	request.Config = withBootstrap(t, request.Config, MaxBootstrapDataBytes)
	request.Config.Hostname = "server-example"
	request.Config.Report.Expires = "2026-12-05T13:00:00Z"
	key := WindowKey(request.Operation)
	if got := call(f.evidence, http.MethodPut, EvidenceWindowPath(key), workerSource, padded(t, request, MaxBootstrapOpenRequestBytes+1), true); got.code != http.StatusBadRequest {
		t.Fatalf("an open one byte over %d bytes: %d", MaxBootstrapOpenRequestBytes, got.code)
	}
	if got := call(f.evidence, http.MethodPut, EvidenceWindowPath(key), workerSource, padded(t, request, MaxBootstrapOpenRequestBytes), true); got.code != http.StatusOK {
		t.Fatalf("an open of exactly %d bytes: %d %s", MaxBootstrapOpenRequestBytes, got.code, got.body)
	}
	f.secrets[key] = f.secretOf(key)
	f.pin(request, installSource)
	capability := f.capability(installSource, installMACs[0])
	config := call(f.boot, http.MethodGet, WindowPath(capability, WindowConfig), installSource, nil, false)
	if config.code != http.StatusOK {
		t.Fatalf("config: %d", config.code)
	}
	served, err := DecodeInstallConfig(strings.NewReader(config.body))
	if err != nil {
		t.Fatalf("the installer refused the served config: %v", err)
	}
	if !reflect.DeepEqual(served, request.Config.WithStatus(installBoot, capability)) {
		t.Fatal("the endpoint did not serve the config it was given")
	}
	if strings.Contains(f.events.String()+f.logs.String(), userDataMarker) {
		t.Fatal("the endpoint's events or delivery records hold the user-data")
	}

	plain := f.request(contractOp+"-plain", "default/server-other", "02:00:00:00:00:09")
	plainKey := WindowKey(plain.Operation)
	if got := call(f.evidence, http.MethodPut, EvidenceWindowPath(plainKey), workerSource, padded(t, plain, MaxOpenRequestBytes+1), true); got.code != http.StatusBadRequest {
		t.Fatalf("an open with no bootstrap data one byte over %d bytes: %d", MaxOpenRequestBytes, got.code)
	}
	if got := call(f.evidence, http.MethodPut, EvidenceWindowPath(plainKey), workerSource, padded(t, plain, MaxOpenRequestBytes), true); got.code != http.StatusOK {
		t.Fatalf("an open with no bootstrap data of exactly %d bytes: %d %s", MaxOpenRequestBytes, got.code, got.body)
	}
}

func TestInstallerStatusBootstrapDigest(t *testing.T) {
	digest := "sha256:" + strings.Repeat("e", 64)
	widest := `{"state":"written","code":"` + strings.Repeat("a", 32) + `","bootstrap":"` + digest + `"}`
	if len(widest) > MaxInstallerStatusBytes {
		t.Fatalf("the widest written status is %d bytes", len(widest))
	}
	for body, ok := range map[string]bool{
		`{"state":"written","bootstrap":"` + digest + `"}`: true,
		widest:                true,
		`{"state":"written"}`: true,
		`{"state":"started","bootstrap":"` + digest + `"}`:                         false,
		`{"state":"failed","code":"seed-failed","bootstrap":"` + digest + `"}`:     false,
		`{"state":"written","bootstrap":"` + strings.ToUpper(digest) + `"}`:        false,
		`{"state":"written","bootstrap":"` + strings.Repeat("e", 64) + `"}`:        false,
		`{"state":"written","bootstrap":"sha256:` + strings.Repeat("e", 63) + `"}`: false,
	} {
		if _, err := DecodeInstallerStatus(strings.NewReader(body)); (err == nil) != ok {
			t.Errorf("%s: err %v, want ok %v", body, err, ok)
		}
	}
	status := WindowStatus{Instance: "instance-a", Operation: contractOp, Fence: 7, BootSecretSHA256: strings.Repeat("b", 64),
		Installer: InstallerStatus{State: InstallerWritten, Bootstrap: digest}}
	data, _ := json.Marshal(status)
	if decoded, err := DecodeWindowStatus(bytes.NewReader(data)); err != nil || decoded != status {
		t.Fatalf("the worker cannot read a window status with the installer's digest: %v", err)
	}
}

func burnInConfig(t *testing.T) BurnInConfig {
	t.Helper()
	key := WindowKey(contractOp)
	return BurnInConfig{Version: BurnInConfigVersion, Operation: key, SystemUUID: burnInUUID, DurationSeconds: MinBurnInSeconds,
		Report: ReportConfig{URL: ReportURL(contractEndpoint, key), Token: contractToken}, TrustPEM: contractRoot(t)}
}

func TestBurnInRefusesInstallBootstrapFields(t *testing.T) {
	if _, err := DecodeBurnInStatus(strings.NewReader(`{"state":"started","bootstrap":"sha256:` + strings.Repeat("e", 64) + `"}`)); err == nil {
		t.Fatal("a burn-in status carried a bootstrap digest")
	}
	config := burnInConfig(t)
	if err := config.ValidateRendered(); err != nil {
		t.Fatal(err)
	}
	config.Report.Expires = "2026-12-05T13:00:00Z"
	if err := config.ValidateRendered(); err == nil || !strings.Contains(err.Error(), "carries no expiry") {
		t.Fatalf("a burn-in config carried a report expiry: %v", err)
	}
	request := openRequest(t)
	request.Kind, request.InstallerDigest, request.ImageDigest = WindowKindBurnIn, "", contractDigest
	burnIn := burnInConfig(t)
	request.BurnIn = &burnIn
	request.Config = InstallConfig{Bootstrap: &BootstrapConfig{}}
	if err := request.Validate(WindowKey(contractOp)); err == nil {
		t.Fatal("a burn-in window carried install bootstrap data")
	}
}

func TestBootstrapNeverPrinted(t *testing.T) {
	config := withBootstrap(t, renderedConfig(t), 4096)
	served := config.WithStatus(contractEndpoint, contractCap)
	request := openRequest(t)
	request.Config = config
	bootstrap := *config.Bootstrap
	encodedData := base64.StdEncoding.EncodeToString(config.Bootstrap.Data)
	encodedSalt := base64.StdEncoding.EncodeToString(bootstrapSalt)
	secrets := []string{userDataMarker, encodedData[:64], encodedSalt, string(bootstrapSalt), strings.Trim(fmt.Sprintf("%d", bootstrapSalt[:8]), "[]")}
	values := map[string]any{"config": config, "config pointer": &config, "served": served, "request": request, "request pointer": &request,
		"bootstrap": bootstrap, "bootstrap pointer": &bootstrap}
	for name, value := range values {
		printed := ""
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
			printed += fmt.Sprintf(verb, value) + "\n"
		}
		var text, structured bytes.Buffer
		slog.New(slog.NewTextHandler(&text, nil)).Info("window", "value", value)
		slog.New(slog.NewJSONHandler(&structured, nil)).Info("window", "value", value)
		printed += text.String() + structured.String()
		t.Logf("%s: %d bytes printed and logged", name, len(printed))
		for _, secret := range secrets {
			if strings.Contains(printed, secret) {
				t.Errorf("%s prints or logs bootstrap bytes %q: %s", name, secret, printed)
			}
		}
		if !strings.Contains(printed, redactedToken) {
			t.Errorf("%s does not say the bootstrap data is redacted: %s", name, printed)
		}
	}
	if out := fmt.Sprintf("%+v", config); !strings.Contains(out, config.Report.URL) || !strings.Contains(out, "Bootstrap:[redacted]") {
		t.Errorf("the redacted config lost its other fields or its bootstrap marker: %s", out)
	}
	var structured bytes.Buffer
	slog.New(slog.NewJSONHandler(&structured, nil)).Info("window", "config", config)
	if !strings.Contains(structured.String(), `"bootstrap":"[redacted]"`) {
		t.Errorf("the JSON log does not show the bootstrap as [redacted]: %s", structured.String())
	}
	for _, value := range []any{config, request} {
		data, _ := json.Marshal(value)
		if !strings.Contains(string(data), encodedData) || !strings.Contains(string(data), encodedSalt) {
			t.Fatalf("JSON marshaling dropped the bootstrap bytes from %T", value)
		}
	}
	if config.Bootstrap.hidden || len(config.Bootstrap.Data) == 0 {
		t.Fatal("printing the config changed its bootstrap data")
	}
}

func TestValidateKeepsTheSmallLimitWithoutBootstrap(t *testing.T) {
	for _, size := range []int{MaxInstallConfigBytes, 64 << 10, MaxBootstrapInstallConfigBytes - 1024} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			config := renderedConfig(t)
			config.Image.URL = "https://cloud.debian.org/" + strings.Repeat("a", size)
			want := fmt.Sprintf("the install config is over %d bytes", MaxInstallConfigBytes)
			if err := config.validate(false); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("rendered: err %v, want %q", err, want)
			}
			if err := config.WithStatus(contractEndpoint, contractCap).Validate(); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("served: err %v, want %q", err, want)
			}
			if err := withBootstrap(t, config, 256).WithStatus(contractEndpoint, contractCap).Validate(); size < MaxBootstrapInstallConfigBytes-2048 && err != nil {
				t.Errorf("the same config with bootstrap data was refused: %v", err)
			}
		})
	}
}
