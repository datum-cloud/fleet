package httpsboot

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log/slog"
	"math/big"
	"net/netip"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

var (
	contractEndpoint = netip.MustParseAddr("192.0.2.200")
	contractSource   = "192.0.2.22"
	contractOp       = "deviceinstallation.server-example-install-abcde.7"
	contractCap      = strings.Repeat("c", 64)
	contractToken    = strings.Repeat("a", 64)
	contractDigest   = "sha256:" + strings.Repeat("d", 64)
)

func contractRoot(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "synthetic install root"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func renderedConfig(t *testing.T) InstallConfig {
	t.Helper()
	key := WindowKey(contractOp)
	return InstallConfig{
		Version:    InstallConfigVersion,
		Operation:  key,
		SystemUUID: "0e1d2c3b-4a59-4687-9a8b-7c6d5e4f3021",
		TargetDisk: TargetDiskConfig{Serial: "S5XXNA0R123456", MinBytes: DefaultMinDiskBytes},
		Image:      ImageConfig{URL: "https://cloud.debian.org/images/cloud/bookworm/20260101-0000/debian-12-generic-amd64-20260101-0000.raw", Digest: contractDigest},
		Report:     ReportConfig{URL: ReportURL(contractEndpoint, key), Token: contractToken},
		TrustPEM:   contractRoot(t),
	}
}

func openRequest(t *testing.T) OpenRequest {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	return OpenRequest{Device: "default/server-example", Operation: contractOp, Fence: 7, MACs: []string{"02:00:00:00:00:01", "02:00:00:00:00:02"},
		LoaderDigest: loaderDigest, InstallerDigest: contractDigest, FetchExpires: now.Add(InstallFetchWindow), ReportExpires: now.Add(time.Hour), Config: renderedConfig(t)}
}

func TestWindowKeyMatchesTheSiteKey(t *testing.T) {
	key := WindowKey(contractOp)
	if !ValidWindowKey(key) || len(key) != 16 {
		t.Fatalf("key %q", key)
	}
	if WindowKey(contractOp) != key || WindowKey(contractOp+"x") == key {
		t.Fatal("the key is not a stable function of the operation")
	}
}

func TestRoutesRoundTrip(t *testing.T) {
	mac := "02:00:00:00:00:0a"
	if got, ok := ParseNextPath(NextPath(mac)); !ok || got != mac {
		t.Fatalf("next path %q round trip = %q %v", NextPath(mac), got, ok)
	}
	if NextPath(mac) != "/boot/v1/next/02-00-00-00-00-0a" {
		t.Fatalf("next path = %s", NextPath(mac))
	}
	for _, file := range []string{WindowKernel, WindowInitrd, WindowConfig, WindowStatusFile} {
		capability, got, ok := ParseWindowPath(WindowPath(contractCap, file))
		if !ok || capability != contractCap || got != file {
			t.Fatalf("window path %s round trip failed", file)
		}
	}
	if got, ok := ParseBootSecretPath(BootSecretPath(contractCap)); !ok || got != contractCap {
		t.Fatal("boot secret path round trip failed")
	}
	if BootSecretPath(contractCap) != "/boot/v1/b/"+contractCap+"/ipxe.efi" {
		t.Fatalf("boot secret path = %s", BootSecretPath(contractCap))
	}
	if strings.Contains(RedactedBootSecretPath, contractCap) || RedactedBootSecretPath != "/b/[redacted].efi" {
		t.Fatalf("redacted boot secret path = %s", RedactedBootSecretPath)
	}
	short, err := NewBootSecret()
	if err != nil || !validShortBootSecret(short) || ValidSecret(short) {
		t.Fatalf("short boot secret %q %v", short, err)
	}
	if got, ok := ParseBootSecretPath(BootSecretPath(short)); !ok || got != short || BootSecretPath(short) != "/b/"+short+".efi" {
		t.Fatalf("short boot secret path %s parsed as %q %v", BootSecretPath(short), got, ok)
	}
	for _, path := range []string{
		"/b/" + short, "/b/" + short + "/ipxe.efi", "/b/" + short + ".efi/x", "/b/" + strings.ToUpper(short) + ".efi", "/b/" + short[:25] + ".efi", "/b/" + short + "a.efi", "/b/.efi",
		"/b/" + contractCap + ".efi", "/boot/v1/b/" + short + "/ipxe.efi",
		BootSecretPrefix + contractCap, BootSecretPrefix + contractCap + "/", BootSecretPath(contractCap) + "/x", BootSecretPath(contractCap[:63]), BootSecretPath(contractCap + "0"),
		BootSecretPath(strings.ToUpper(contractCap)), BootSecretPrefix + contractCap + "/vmlinuz", BootSecretPrefix + "/ipxe.efi", RedactedBootSecretPath, LoaderPath, WindowPath(contractCap, WindowKernel),
	} {
		if _, ok := ParseBootSecretPath(path); ok {
			t.Errorf("%s parsed as a window loader route", path)
		}
	}
	key := WindowKey(contractOp)
	if got, ok := ParseReportPath(ReportPath(key)); !ok || got != key {
		t.Fatal("report path round trip failed")
	}
	if got, closing, ok := ParseEvidenceWindowPath(EvidenceWindowPath(key)); !ok || closing || got != key {
		t.Fatal("evidence window path round trip failed")
	}
	if got, closing, ok := ParseEvidenceWindowPath(EvidenceWindowClosePath(key)); !ok || !closing || got != key {
		t.Fatal("evidence close path round trip failed")
	}
	for _, path := range []string{
		"/boot/v1/next/02:00:00:00:00:0a", "/boot/v1/next/02-00-00-00-00-0A", "/boot/v1/next/",
		WindowPath(strings.Repeat("C", 64), WindowConfig), WindowPath(contractCap, "other"), WindowPath(contractCap[:63], WindowConfig), WindowPath(contractCap, WindowConfig) + "/x",
		ReportPath("short"), ReportPath(key + "/x"), EvidenceWindowPath(key) + "/open", EvidenceWindowPath(strings.ToUpper(key)), BootSecretPath(contractCap),
	} {
		_, okNext := ParseNextPath(path)
		_, _, okWindow := ParseWindowPath(path)
		_, okReport := ParseReportPath(path)
		_, _, okEvidence := ParseEvidenceWindowPath(path)
		if okNext || okWindow || okReport || okEvidence {
			t.Errorf("%s parsed as a route", path)
		}
	}
}

func TestNextScriptAndCmdline(t *testing.T) {
	mac := "02:00:00:00:00:0a"
	script := string(NextScript(contractEndpoint, contractCap, mac))
	kernelLine := "kernel --timeout 120000 https://192.0.2.200/boot/v1/w/" + contractCap + "/vmlinuz initrd=installer.cpio.gz fleet.config=https://192.0.2.200/boot/v1/w/" + contractCap + "/config.json fleet.mac=02:00:00:00:00:0a console=tty0 quiet loglevel=3 && goto kernel_loaded ||\n"
	initrdLine := "initrd --timeout 900000 https://192.0.2.200/boot/v1/w/" + contractCap + "/installer.cpio.gz && goto initrd_loaded ||\n"
	// A fetch that fails is tried again after 1, 2, 3 and 4 seconds and
	// then every 5 seconds, 40 attempts in all, and the script ends with an
	// error when the last attempt fails too.
	attempts := func(line string) string {
		text := line + "sleep 1 ||\n" + line + "sleep 2 ||\n" + line + "sleep 3 ||\n" + line + "sleep 4 ||\n"
		return text + strings.Repeat(line+"sleep 5 ||\n", 35) + line + "exit 1\n"
	}
	want := "#!ipxe\n" + attempts(kernelLine) + ":kernel_loaded\n" + attempts(initrdLine) + ":initrd_loaded\n" + "boot\n"
	if script != want {
		t.Fatalf("script:\n%s\nwant:\n%s", script, want)
	}
	checkScriptOnlyMovesForward(t, script)
	kernel := strings.Fields(strings.Split(script, "\n")[1])
	cmdline := strings.Join(kernel[4:len(kernel)-4], " ")
	config, gotMAC, err := ParseCmdline("BOOT_IMAGE=vmlinuz " + cmdline)
	if err != nil || gotMAC != mac || config != "https://192.0.2.200/boot/v1/w/"+contractCap+"/config.json" {
		t.Fatalf("cmdline parse = %q %q %v", config, gotMAC, err)
	}
	for _, bad := range []string{
		cmdline + " fleet.mac=02:00:00:00:00:0b",
		strings.Replace(cmdline, "fleet.mac=02:00:00:00:00:0a", "", 1),
		strings.Replace(cmdline, "config.json", "status", 1),
		strings.Replace(cmdline, "https://192.0.2.200", "http://192.0.2.200", 1),
		strings.Replace(cmdline, "https://192.0.2.200", "https://boot.example", 1),
		strings.Replace(cmdline, "fleet.mac=02:00:00:00:00:0a", "fleet.mac=nonsense", 1),
	} {
		if _, _, err := ParseCmdline(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestParseTargetDisk(t *testing.T) {
	if serial, err := ParseTargetDisk(TargetDisk("S5XXNA0R123456")); err != nil || serial != "S5XXNA0R123456" {
		t.Fatalf("serial = %q %v", serial, err)
	}
	for _, bad := range []string{"S5XXNA0R123456", "serial:", "Serial:ABC", "serial:has space", "serial:a/b", "disk-0", "serial:.", "serial:..", "serial:-", "serial:.hidden", "serial:-rf", "serial:" + strings.Repeat("A", 57)} {
		if _, err := ParseTargetDisk(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if len("serial:"+strings.Repeat("A", 56)) > 63 {
		t.Fatal("the longest serial does not fit a targetDisks entry")
	}
}

func TestParseOSImage(t *testing.T) {
	url, digest, err := ParseOSImage("https://cloud.debian.org/images/x.raw@sha256:" + strings.Repeat("e", 64))
	if err != nil || url != "https://cloud.debian.org/images/x.raw" || digest != "sha256:"+strings.Repeat("e", 64) {
		t.Fatalf("parse = %q %q %v", url, digest, err)
	}
	for _, bad := range []string{
		"https://cloud.debian.org/images/x.raw",
		"https://cloud.debian.org/images/x.raw@sha256:" + strings.Repeat("E", 64),
		"http://cloud.debian.org/images/x.raw@sha256:" + strings.Repeat("e", 64),
		"https://user@cloud.debian.org/images/x.raw@sha256:" + strings.Repeat("e", 64),
		"https://cloud.debian.org/images/x.raw?v=1@sha256:" + strings.Repeat("e", 64),
		"https://cloud.debian.org@sha256:" + strings.Repeat("e", 64),
		"ghcr.io/example/os@sha256:" + strings.Repeat("e", 64),
	} {
		if _, _, err := ParseOSImage(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestInstallConfigRoundTrip(t *testing.T) {
	rendered := renderedConfig(t)
	if err := rendered.ValidateRendered(); err != nil {
		t.Fatal(err)
	}
	if err := rendered.Validate(); err == nil {
		t.Fatal("a config without its status URL validated as served")
	}
	served := rendered.WithStatus(contractEndpoint, contractCap)
	if rendered.Status != nil {
		t.Fatal("WithStatus changed the worker's config")
	}
	if err := served.ValidateRendered(); err == nil {
		t.Fatal("the worker rendered a status URL")
	}
	data, err := json.Marshal(served)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeInstallConfig(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, served) {
		t.Fatalf("round trip = %+v, want %+v", decoded, served)
	}
	if served.Status.URL != "https://192.0.2.200/boot/v1/w/"+contractCap+"/status" {
		t.Fatalf("status URL = %s", served.Status.URL)
	}
}

func TestInstallConfigStrictDecode(t *testing.T) {
	served := renderedConfig(t).WithStatus(contractEndpoint, contractCap)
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
	for name, body := range map[string][]byte{
		"an unknown field":        mutate(func(m map[string]any) { m["extra"] = true }),
		"an unknown nested field": mutate(func(m map[string]any) { m["report"].(map[string]any)["extra"] = 1 }),
		"trailing data":           append(append([]byte{}, data...), []byte(` {}`)...),
		"another version":         mutate(func(m map[string]any) { m["version"] = "v0" }),
		"an upper-case UUID":      mutate(func(m map[string]any) { m["systemUUID"] = strings.ToUpper(served.SystemUUID) }),
		"a short token":           mutate(func(m map[string]any) { m["report"].(map[string]any)["token"] = "abc" }),
		"a report for another key": mutate(func(m map[string]any) {
			m["report"].(map[string]any)["url"] = ReportURL(contractEndpoint, "0000000000000000")
		}),
		"a status on another host": mutate(func(m map[string]any) {
			m["status"].(map[string]any)["url"] = StatusURL(netip.MustParseAddr("192.0.2.1"), contractCap)
		}),
		"an http image":  mutate(func(m map[string]any) { m["image"].(map[string]any)["url"] = "http://cloud.debian.org/x.raw" }),
		"no target size": mutate(func(m map[string]any) { m["targetDisk"].(map[string]any)["minBytes"] = 0 }),
		"two roots":      mutate(func(m map[string]any) { m["trustPEM"] = served.TrustPEM + served.TrustPEM }),
		"over 8 KiB":     mutate(func(m map[string]any) { m["image"].(map[string]any)["url"] = "https://x/" + strings.Repeat("a", 9000) }),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := DecodeInstallConfig(bytes.NewReader(body)); err == nil {
				t.Fatal("decoded")
			}
		})
	}
}

func TestOpenRequestValidate(t *testing.T) {
	key := WindowKey(contractOp)
	request := openRequest(t)
	data, _ := json.Marshal(request)
	decoded, err := DecodeOpenRequest(bytes.NewReader(data), key)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, request) {
		t.Fatalf("round trip = %+v", decoded)
	}
	if _, err := DecodeOpenRequest(bytes.NewReader(data), "0000000000000000"); err == nil {
		t.Fatal("a request validated under another key")
	}
	for name, change := range map[string]func(*OpenRequest){
		"no MACs":                    func(r *OpenRequest) { r.MACs = nil },
		"nine MACs":                  func(r *OpenRequest) { r.MACs = strings.Split(strings.Repeat("02:00:00:00:00:01,", 9), ",")[:9] },
		"a repeated MAC":             func(r *OpenRequest) { r.MACs = []string{"02:00:00:00:00:01", "02:00:00:00:00:01"} },
		"a hyphen MAC":               func(r *OpenRequest) { r.MACs = []string{"02-00-00-00-00-01"} },
		"no fence":                   func(r *OpenRequest) { r.Fence = 0 },
		"a device without namespace": func(r *OpenRequest) { r.Device = "server-example" },
		"fetch after report":         func(r *OpenRequest) { r.FetchExpires = r.ReportExpires.Add(time.Second) },
		"an unpinned installer":      func(r *OpenRequest) { r.InstallerDigest = "latest" },
		"no loader digest":           func(r *OpenRequest) { r.LoaderDigest = "" },
		"an unpinned loader":         func(r *OpenRequest) { r.LoaderDigest = "latest" },
		"a config for another key": func(r *OpenRequest) {
			r.Config.Operation = "0000000000000000"
		},
		"a status URL from the worker": func(r *OpenRequest) { r.Config = r.Config.WithStatus(contractEndpoint, contractCap) },
	} {
		t.Run(name, func(t *testing.T) {
			bad := openRequest(t)
			change(&bad)
			if err := bad.Validate(key); err == nil {
				t.Fatal("validated")
			}
		})
	}
	var withExtra map[string]any
	_ = json.Unmarshal(data, &withExtra)
	withExtra["tokenSHA256"] = strings.Repeat("0", 64)
	extra, _ := json.Marshal(withExtra)
	if _, err := DecodeOpenRequest(bytes.NewReader(extra), key); err == nil {
		t.Fatal("an unknown field decoded")
	}
}

func TestInstallerStatus(t *testing.T) {
	for body, ok := range map[string]bool{
		`{"state":"started"}`:                                         true,
		`{"state":"written","code":"ok"}`:                             true,
		`{"state":"failed","code":"fs-uuid-collision"}`:               true,
		`{"state":"failed"}`:                                          false,
		`{"state":"failed","code":"Bad_Code"}`:                        false,
		`{"state":"done"}`:                                            false,
		`{"state":"started","extra":1}`:                               false,
		`{"state":"failed","code":"` + strings.Repeat("a", 33) + `"}`: false,
	} {
		if _, err := DecodeInstallerStatus(strings.NewReader(body)); (err == nil) != ok {
			t.Errorf("%s: err %v, want ok %v", body, err, ok)
		}
	}
}

func TestInstallerStatusDiskConflict(t *testing.T) {
	conflict := func(fields string) string {
		return `{"state":"failed","code":"target-disk-member","conflict":{` + fields + `}}`
	}
	widest := `{"state":"failed","code":"target-disk-member","conflict":{"target":"` + strings.Repeat("t", 63) + `","device":"` + strings.Repeat("d", 63) +
		`","serial":"` + strings.Repeat("s", 64) + `","uuid":"` + strings.Repeat("f", 64) + `","type":"` + strings.Repeat("y", 32) + `","reason":"` + strings.Repeat("r", 32) + `"}}`
	if len(widest) > MaxInstallerStatusBytes {
		t.Fatalf("the widest failed status is %d bytes", len(widest))
	}
	for body, ok := range map[string]bool{
		widest: true,
		conflict(`"target":"nvme0n1p2","device":"nvme1n1p2","serial":"S5XXNA0R999999","uuid":"5e2f9a10-1111-4222-8333-944455556666","type":"btrfs"`):             true,
		conflict(`"target":"nvme0n1","device":"mapper/old-root","uuid":"ABCD-1234"`):                                                                             true,
		`{"state":"started","conflict":{"target":"nvme0n1","device":"nvme1n1","uuid":"ab"}}`:                                                                     false,
		`{"state":"failed","code":"write-failed","conflict":{"target":"nvme0n1","device":"nvme1n1","uuid":"ab"}}`:                                                false,
		conflict(`"target":"nvme0n1","device":"nvme1n1"`):                                                                                                        false,
		conflict(`"target":"nvme0n1","uuid":"ab"`):                                                                                                               false,
		conflict(`"target":"nvme0n1","device":"/dev/nvme1n1","uuid":"ab"`):                                                                                       false,
		conflict(`"target":"nvme0n1","device":"nvme1n1","uuid":"not hex"`):                                                                                       false,
		conflict(`"target":"nvme0n1","device":"nvme1n1","uuid":"ab","serial":"a\nb"`):                                                                            false,
		conflict(`"target":"nvme0n1","device":"nvme1n1","uuid":"ab","serial":"` + strings.Repeat("s", 65) + `"`):                                                 false,
		conflict(`"target":"nvme0n1","device":"nvme1n1","uuid":"ab","type":"bad type"`):                                                                          false,
		conflict(`"target":"nvme0n1","device":"nvme1n1","uuid":"ab","type":"` + strings.Repeat("y", 33) + `"`):                                                   false,
		conflict(`"target":"nvme0n1","device":"nvme1n1","uuid":"` + strings.Repeat("f", 65) + `"`):                                                               false,
		conflict(`"target":"nvme0n1p2","device":"nvme0n1p2","serial":"S5XXNA0R123456","uuid":"0a1b2c3d-1111-2222-3333-444455556666","type":"linux_raid_member"`): true,
		conflict(`"target":"nvme0n1p3","device":"nvme0n1p3","serial":"S5XXNA0R123456","uuid":"Ab3dEf-gH12-iJ34-kL56-mN78-oP90-qR12st","type":"LVM2_member"`):     true,
		conflict(`"target":"nvme0n1p2","device":"nvme0n1p2","type":"linux_raid_member"`):                                                                         true,
		conflict(`"target":"nvme0n1p2","device":"nvme0n1p2","type":"linux_raid_member","uuid":"a;b"`):                                                            false,
		`{"state":"failed","code":"fs-uuid-collision","conflict":{"target":"nvme0n1","device":"nvme1n1p15","uuid":"9FD7-B211","type":"vfat"}}`:                   true,
		`{"state":"failed","code":"fs-uuid-collision","conflict":{"target":"nvme0n1","device":"nvme0n1","uuid":"9FD7-B211"}}`:                                    false,
		`{"state":"failed","code":"part-uuid-collision","conflict":{"target":"nvme0n1p1","device":"nvme0n1p1","uuid":"0a1b2c3d-1111-2222-3333-444455556666"}}`:   false,
		`{"state":"failed","code":"part-uuid-collision","conflict":{"target":"nvme0n1","device":"nvme1n1"}}`:                                                     false,
		`{"state":"failed","code":"fs-uuid-collision","conflict":{"target":"nvme0n1","device":"nvme1n1p15","type":"vfat"}}`:                                      false,
		`{"state":"failed","code":"part-uuid-collision","conflict":{"target":"nvme0n1","device":"nvme1n1","uuid":"0a1b2c3d-1111-2222-3333-444455556666"}}`:       true,
		conflict(`"target":"nvme0n1p2","device":"vda","reason":"no-capacity"`):                                                                                   true,
		conflict(`"target":"nvme0n1p2","device":"vda","reason":"a reason this build lacks"`):                                                                     false,
		conflict(`"target":"nvme0n1p2","device":"vda","reason":"unheard-of"`):                                                                                    true,
		`{"state":"failed","code":"disk-probe-failed","conflict":{"target":"nvme0n1","device":"sdb","reason":"unreadable"}}`:                                     true,
		`{"state":"failed","code":"disk-probe-failed","conflict":{"target":"nvme0n1","device":"nvme0n1","reason":"unreadable"}}`:                                 true,
		`{"state":"failed","code":"disk-probe-failed","conflict":{"target":"nvme0n1","device":"sdb","uuid":"ab"}}`:                                               false,
		`{"state":"failed","code":"fs-uuid-collision","conflict":{"target":"nvme0n1","device":"nvme1n1","reason":"unreadable"}}`:                                 false,
		conflict(`"target":"nvme0n1","device":"nvme1n1","uuid":"ab","extra":1`):                                                                                  false,
	} {
		if _, err := DecodeInstallerStatus(strings.NewReader(body)); (err == nil) != ok {
			t.Errorf("%s: err %v, want ok %v", body, err, ok)
		}
	}
	if err := ValidateBurnInStatus(InstallerStatus{State: InstallerFailed, Code: "memory-failed", Conflict: DiskConflict{Target: "a", Device: "b", UUID: "c"}}); err == nil {
		t.Error("a burn-in status names a disk conflict")
	}
}

func TestInstallerStatusOverwrittenMembers(t *testing.T) {
	member := func(fields string) string { return `{` + fields + `}` }
	lvm := member(`"device":"nvme0n1p3","type":"LVM2_member","uuid":"Aa1Bb2-Cc3D-d4Ee-5Ff6-Gg7H-h8Ii-9Jj0Kk","volume":"vg0"`)
	md := member(`"device":"nvme0n1p4","type":"linux_raid_member","uuid":"6b1e2f3a-1111-4222-8333-944455556666"`)
	written := func(members ...string) string {
		return `{"state":"written","overwritten":[` + strings.Join(members, ",") + `]}`
	}
	widest := make([]string, MaxOverwrittenMembers)
	for i := range widest {
		widest[i] = member(`"device":"` + strings.Repeat(string(rune('a'+i)), 63) + `","type":"` + strings.Repeat("T", 32) + `","uuid":"` + strings.Repeat("u", 64) + `","volume":"` + strings.Repeat("v", 128) + `","partnerAbsent":true`)
	}
	if body := `{"state":"written","bootstrap":"sha256:` + strings.Repeat("0", 64) + `","overwritten":[` + strings.Join(widest, ",") + `]}`; len(body) > MaxInstallStatusBytes {
		t.Fatalf("the widest written status is %d bytes", len(body))
	}
	for body, ok := range map[string]bool{
		written(lvm, md):               true,
		written(widest...):             true,
		written(append(widest, md)...): false,
		written(md, md):                false,
		`{"state":"failed","code":"write-failed","overwritten":[` + md + `]}`:                  false,
		`{"state":"started","overwritten":[` + md + `]}`:                                       false,
		written(member(`"device":"/dev/nvme0n1p3","type":"LVM2_member","uuid":"a"`)):           false,
		written(member(`"device":"nvme0n1p3","type":"LVM2 member","uuid":"a"`)):                false,
		written(member(`"device":"nvme0n1p3","type":"LVM2_member","uuid":"a b"`)):              false,
		written(member(`"device":"nvme0n1p3","type":"LVM2_member"`)):                           false,
		written(member(`"device":"nvme0n1p3","type":"LVM2_member","uuid":"a","volume":"v g"`)): false,
		written(member(`"device":"nvme0n1p3","type":"LVM2_member","uuid":"a","extra":1`)):      false,
	} {
		if _, err := DecodeInstallerStatus(strings.NewReader(body)); (err == nil) != ok {
			t.Errorf("%s: err %v, want ok %v", body, err, ok)
		}
	}
	if _, err := DecodeWipeStatus(strings.NewReader(written(md))); err == nil {
		t.Error("a wipe status lists overwritten members")
	}
	if err := ValidateBurnInStatus(InstallerStatus{State: InstallerStarted, Overwritten: []OverwrittenMember{{Device: "a", Type: "b", UUID: "c"}}}); err == nil {
		t.Error("a burn-in status lists overwritten members")
	}
	status := InstallerStatus{State: InstallerWritten, Overwritten: []OverwrittenMember{{Device: "a", Type: "b", UUID: "c"}}}
	if status.Equal(InstallerStatus{State: InstallerWritten}) || !status.Equal(status) {
		t.Error("Equal ignores the overwritten members")
	}
}

func validReport() InstallReport {
	return InstallReport{Token: contractToken, SystemUUID: "0e1d2c3b-4a59-4687-9a8b-7c6d5e4f3021", RootDiskSerial: "S5XXNA0R123456", ImageDigest: contractDigest, BootMode: BootModeUEFI,
		BootID: "0b6f9a8e-3c1d-4f6e-9a7b-2d5c8e1f4a3b"}
}

func TestInstallReportRoundTrip(t *testing.T) {
	report := validReport()
	data, _ := json.Marshal(report)
	decoded, err := DecodeInstallReport(bytes.NewReader(data))
	if err != nil || decoded != report {
		t.Fatalf("round trip = %+v %v", decoded, err)
	}
	at := time.Date(2026, 12, 5, 13, 0, 0, 0, time.FixedZone("x", 3600))
	received := report.Received(netip.MustParseAddr(contractSource), at)
	if received.From != contractSource || !received.ReceivedAt.Equal(at) || received.ReceivedAt.Location() != time.UTC {
		t.Fatalf("received = %+v", received)
	}
	if encoded, _ := json.Marshal(received); strings.Contains(string(encoded), contractToken) || strings.Contains(string(encoded), "token") {
		t.Fatal("the received report keeps the token")
	}
	if !report.Repeats(received) {
		t.Fatal("the same report is not a repeat")
	}
	other := report
	other.BootID = "1b6f9a8e-3c1d-4f6e-9a7b-2d5c8e1f4a3b"
	if !other.Repeats(received) {
		t.Fatal("a retry after a reboot, with a new boot ID, is not a repeat")
	}
	for name, change := range map[string]func(*InstallReport){
		"another server": func(r *InstallReport) { r.SystemUUID = "00000000-0000-0000-0000-000000000000" },
		"another disk":   func(r *InstallReport) { r.RootDiskSerial = "DECOY" },
		"another image":  func(r *InstallReport) { r.ImageDigest = "sha256:" + strings.Repeat("0", 64) },
		"another mode":   func(r *InstallReport) { r.BootMode = "BIOS" },
	} {
		different := report
		change(&different)
		if different.Repeats(received) {
			t.Errorf("%s: counts as a repeat", name)
		}
	}
	for name, change := range map[string]func(*InstallReport){
		"no token":          func(r *InstallReport) { r.Token = "" },
		"an upper token":    func(r *InstallReport) { r.Token = strings.ToUpper(contractToken) },
		"no serial":         func(r *InstallReport) { r.RootDiskSerial = "" },
		"an unpinned image": func(r *InstallReport) { r.ImageDigest = "debian" },
		"another mode":      func(r *InstallReport) { r.BootMode = "Legacy" },
		"no boot ID":        func(r *InstallReport) { r.BootID = "" },
	} {
		bad := validReport()
		change(&bad)
		data, _ := json.Marshal(bad)
		if _, err := DecodeInstallReport(bytes.NewReader(data)); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
	if _, err := DecodeInstallReport(strings.NewReader(`{"token":"` + contractToken + `","pad":"` + strings.Repeat("x", MaxInstallReportBytes) + `"}`)); err == nil {
		t.Fatal("an oversized report decoded")
	}
}

func TestWindowStatusRoundTripAndVerify(t *testing.T) {
	report := validReport().Received(netip.MustParseAddr(contractSource), time.Date(2026, 12, 5, 13, 0, 0, 0, time.UTC))
	status := WindowStatus{Operation: contractOp, Fence: 7, BootSecretSHA256: SecretSHA256(contractCap), Source: contractSource, FetchOpen: false, ReportOpen: true, Served: Served{Script: true, Vmlinuz: true, Initrd: true, Config: true},
		Installer: InstallerStatus{State: InstallerWritten}, Report: &report}
	data, _ := json.Marshal(status)
	decoded, err := DecodeWindowStatus(bytes.NewReader(data))
	if err != nil || !reflect.DeepEqual(decoded, status) {
		t.Fatalf("round trip = %+v %v", decoded, err)
	}
	for _, field := range []string{`"operation"`, `"bootSecretSHA256"`, `"loader"`, `"source"`, `"fetchOpen"`, `"reportOpen"`, `"closed"`, `"served"`, `"script"`, `"vmlinuz"`, `"initrd"`, `"config"`, `"installer"`, `"report"`, `"duplicates"`, `"rejected"`} {
		if !strings.Contains(string(data), field) {
			t.Errorf("the status JSON has no %s", field)
		}
	}
	if _, err := DecodeWindowStatus(strings.NewReader(`{"operation":"b","capability":"x"}`)); err == nil {
		t.Fatal("a status with an unknown field decoded")
	}
	opened, _ := json.Marshal(OpenedWindow{WindowStatus: status, BootSecret: contractCap})
	if _, err := DecodeWindowStatus(bytes.NewReader(opened)); err == nil {
		t.Fatal("a status carrying a boot secret decoded: only the open's answer may carry one")
	}
	if got, err := DecodeOpenedWindow(bytes.NewReader(opened)); err != nil || got.BootSecret != contractCap || !reflect.DeepEqual(got.WindowStatus, status) {
		t.Fatalf("the open's answer round trip = %+v %v", got, err)
	}
	// A site from before boot secrets decodes the status strictly into a
	// struct without the digest, so it refuses this endpoint's answers.
	var legacy struct {
		Instance   string          `json:"instance"`
		Operation  string          `json:"operation"`
		Fence      int64           `json:"fence"`
		Source     string          `json:"source,omitempty"`
		FetchOpen  bool            `json:"fetchOpen"`
		ReportOpen bool            `json:"reportOpen"`
		Closed     bool            `json:"closed"`
		Served     json.RawMessage `json:"served"`
		Installer  InstallerStatus `json:"installer"`
		Report     *ReceivedReport `json:"report,omitempty"`
		Duplicates int             `json:"duplicates"`
		Rejected   int             `json:"rejected"`
	}
	for name, body := range map[string][]byte{"status": data, "open": opened} {
		if err := decodeStrict(bytes.NewReader(body), MaxWindowStatusBytes, &legacy); err == nil {
			t.Fatalf("a site without boot secrets would accept this endpoint's %s answer", name)
		}
	}
	want := ReportExpectation{SystemUUID: "0E1D2C3B-4A59-4687-9A8B-7C6D5E4F3021", RootDiskSerial: "S5XXNA0R123456", ImageDigest: contractDigest}
	if err := status.VerifyReport(want); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*WindowStatus, *ReportExpectation){
		"no report":      func(s *WindowStatus, _ *ReportExpectation) { s.Report = nil },
		"a duplicate":    func(s *WindowStatus, _ *ReportExpectation) { s.Duplicates = 1 },
		"another source": func(s *WindowStatus, _ *ReportExpectation) { s.Source = "192.0.2.23" },
		"no pin":         func(s *WindowStatus, _ *ReportExpectation) { s.Source = "" },
		"another server": func(_ *WindowStatus, w *ReportExpectation) {
			w.SystemUUID = "00000000-0000-0000-0000-000000000000"
		},
		"another disk": func(_ *WindowStatus, w *ReportExpectation) { w.RootDiskSerial = "DECOY" },
		"another image": func(_ *WindowStatus, w *ReportExpectation) {
			w.ImageDigest = "sha256:" + strings.Repeat("0", 64)
		},
		"BIOS": func(s *WindowStatus, _ *ReportExpectation) {
			copied := *s.Report
			copied.BootMode = "BIOS"
			s.Report = &copied
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, w := status, want
			change(&s, &w)
			if err := s.VerifyReport(w); err == nil {
				t.Fatal("verified")
			}
		})
	}
}

func TestSecrets(t *testing.T) {
	a, err := NewSecret()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := NewSecret()
	if !ValidSecret(a) || a == b {
		t.Fatalf("secrets %q %q", a, b)
	}
	if len(SecretSHA256(a)) != 64 || SecretSHA256(a) == a || !ValidSecret(SecretSHA256(a)) {
		t.Fatal("the digest is not a distinct 64-hex value")
	}
}

func TestCanonicalMAC(t *testing.T) {
	for in, want := range map[string]string{"02:00:00:00:00:0A": "02:00:00:00:00:0a", "02-00-00-00-00-0a": "02:00:00:00:00:0a"} {
		if got, err := CanonicalMAC(in); err != nil || got != want {
			t.Errorf("%s = %q %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "02:00:00:00:00", "0200.0000.000a", "02:00:00:00:00:0g"} {
		if _, err := CanonicalMAC(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestTightenedValidators(t *testing.T) {
	for _, bad := range []string{
		"HTTPS://cloud.debian.org/x.raw",
		"https://cloud.debian.org/x.raw#frag",
		"https://cloud.debian.org/x.raw?",
		"https://cloud.debian.org/x?y.raw",
		"https://cloud.debian.org/caf\u00e9.raw",
		"https://cloud.debian.org/x\x00.raw",
		"https://cloud.debian.org/x\x7f.raw",
		"https://cloud.debian.org/x\x0b.raw",
		"https://cloud.debian.org/x\x85.raw",
		"https://cloud.debian.org:0/x.raw",
		"https://cloud.debian.org:65536/x.raw",
		"https://cloud.debian.org:08443/x.raw",
		"https://cloud.debian.org:/x.raw",
	} {
		if _, _, err := ParseOSImage(bad + "@sha256:" + strings.Repeat("e", 64)); err == nil {
			t.Errorf("image %q accepted", bad)
		}
	}
	for _, good := range []string{
		"https://203.0.113.10/images/debian-13-generic-amd64.raw",
		"https://cloud.debian.org/images/cloud/trixie/20251117-2299/debian-13-generic-amd64-20251117-2299.raw",
		"https://192.168.77.1:8443/debian-13-generic-amd64.raw",
		"https://192.168.77.1:65535/debian-13-generic-amd64.raw",
		"https://192.168.77.1:1/debian-13-generic-amd64.raw",
	} {
		if _, _, err := ParseOSImage(good + "@sha256:" + strings.Repeat("e", 64)); err != nil {
			t.Errorf("image %q refused: %v", good, err)
		}
	}
	cmdline := func(config string) string { return "fleet.config=" + config + " fleet.mac=02:00:00:00:00:0a" }
	good := "https://192.0.2.200" + WindowPath(contractCap, WindowConfig)
	if _, _, err := ParseCmdline(cmdline(good)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		good + "?",
		good + "#",
		strings.Replace(good, "config.json", "config%2Ejson", 1),
		strings.Replace(good, "/boot/", "/%62oot/", 1),
		strings.Replace(good, "https://", "HTTPS://", 1),
		strings.Replace(good, "192.0.2.200", "255.255.255.255", 1),
		strings.Replace(good, "192.0.2.200", "224.0.0.1", 1),
		strings.Replace(good, "192.0.2.200", "192.0.2.200:443", 1),
		strings.Replace(good, "192.0.2.200", "192.0.2.200:0", 1),
		strings.Replace(good, "192.0.2.200", "192.0.2.200:", 1),
		good + "\u00e9",
		good + "\x7f",
	} {
		if _, _, err := ParseCmdline(cmdline(bad)); err == nil {
			t.Errorf("cmdline config %q accepted", bad)
		}
	}
	for name, change := range map[string]func(*InstallConfig){
		"a report with a query":    func(c *InstallConfig) { c.Report.URL += "?" },
		"a report with a fragment": func(c *InstallConfig) { c.Report.URL += "#x" },
		"a percent-encoded report": func(c *InstallConfig) { c.Report.URL = strings.Replace(c.Report.URL, "/boot/", "/%62oot/", 1) },
		"an upper-case scheme":     func(c *InstallConfig) { c.Report.URL = strings.Replace(c.Report.URL, "https://", "HTTPS://", 1) },
		"a report with a port":     func(c *InstallConfig) { c.Report.URL = strings.Replace(c.Report.URL, "/boot/", ":443/boot/", 1) },
		"a report with a control":  func(c *InstallConfig) { c.Report.URL += "\x01" },
		"a non-ASCII report":       func(c *InstallConfig) { c.Report.URL += "\u00e9" },
		"a status with a port":     func(c *InstallConfig) { c.Status.URL = strings.Replace(c.Status.URL, "/boot/", ":65536/boot/", 1) },
		"a non-ASCII image":        func(c *InstallConfig) { c.Image.URL += "\u00e9" },
		"an image on port zero":    func(c *InstallConfig) { c.Image.URL = strings.Replace(c.Image.URL, "/images/", ":0/images/", 1) },
		"a status with a query":    func(c *InstallConfig) { c.Status.URL += "?" },
		"a multicast endpoint":     func(c *InstallConfig) { *c = c.WithStatus(netip.MustParseAddr("224.0.0.1"), contractCap) },
		"a dot serial":             func(c *InstallConfig) { c.TargetDisk.Serial = ".." },
	} {
		t.Run(name, func(t *testing.T) {
			config := renderedConfig(t).WithStatus(contractEndpoint, contractCap)
			change(&config)
			if err := config.Validate(); err == nil {
				t.Fatal("validated")
			}
		})
	}
}

func TestSecretMatches(t *testing.T) {
	secret, _ := NewSecret()
	if !SecretMatches(secret, SecretSHA256(secret)) {
		t.Fatal("a secret does not match its own digest")
	}
	other, _ := NewSecret()
	for _, want := range []string{SecretSHA256(other), "", strings.ToUpper(SecretSHA256(secret)), secret} {
		if SecretMatches(secret, want) {
			t.Errorf("matched %q", want)
		}
	}
}

func TestTokenNeverPrinted(t *testing.T) {
	config := renderedConfig(t)
	request := openRequest(t)
	installReport := validReport()
	values := map[string]any{"report": config.Report, "config": config, "served": config.WithStatus(contractEndpoint, contractCap), "request": request,
		"report pointer": &config.Report, "config pointer": &config, "request pointer": &request,
		"install report": installReport, "install report pointer": &installReport}
	for name, value := range values {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
			if out := fmt.Sprintf(verb, value); strings.Contains(out, contractToken) {
				t.Errorf("%s under %s prints the token: %s", name, verb, out)
			}
		}
		var text, structured bytes.Buffer
		slog.New(slog.NewTextHandler(&text, nil)).Info("window", "value", value)
		slog.New(slog.NewJSONHandler(&structured, nil)).Info("window", "value", value)
		if strings.Contains(text.String(), contractToken) || strings.Contains(structured.String(), contractToken) {
			t.Errorf("%s logs the token: %s %s", name, text.String(), structured.String())
		}
	}
	bootSecret := strings.Repeat("b", 64)
	opened := OpenedWindow{WindowStatus: WindowStatus{Operation: contractOp, Fence: 7, BootSecretSHA256: SecretSHA256(bootSecret)}, BootSecret: bootSecret}
	for name, value := range map[string]any{"opened window": opened, "opened window pointer": &opened} {
		var text, structured bytes.Buffer
		slog.New(slog.NewTextHandler(&text, nil)).Info("window", "value", value)
		slog.New(slog.NewJSONHandler(&structured, nil)).Info("window", "value", value)
		printed := text.String() + structured.String()
		for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
			printed += fmt.Sprintf(verb, value)
		}
		if strings.Contains(printed, bootSecret) {
			t.Errorf("%s prints or logs the boot secret: %s", name, printed)
		}
	}
	if out := fmt.Sprintf("%+v", opened); !strings.Contains(out, contractOp) || !strings.Contains(out, "[redacted]") {
		t.Errorf("the redacted opened window lost its other fields: %s", out)
	}
	if data, _ := json.Marshal(opened); !strings.Contains(string(data), bootSecret) {
		t.Fatal("JSON marshaling dropped the boot secret from the open's answer")
	}
	if out := fmt.Sprintf("%+v", config); !strings.Contains(out, config.Report.URL) || !strings.Contains(out, "[redacted]") {
		t.Errorf("the redacted config lost its other fields: %s", out)
	}
	if out := fmt.Sprintf("%+v", installReport); !strings.Contains(out, installReport.SystemUUID) || !strings.Contains(out, "[redacted]") {
		t.Errorf("the redacted report lost its other fields: %s", out)
	}
	for _, value := range []any{request, installReport} {
		data, _ := json.Marshal(value)
		if !strings.Contains(string(data), contractToken) {
			t.Fatalf("JSON marshaling dropped the token from %T", value)
		}
	}
	var wrapped bytes.Buffer
	slog.New(slog.NewJSONHandler(&wrapped, nil)).Info("window", "value", []InstallReport{installReport})
	if !strings.Contains(wrapped.String(), contractToken) {
		t.Fatal("a slice of reports logged as JSON no longer carries the token; update the redaction doc comment")
	}
}

// checkScriptOnlyMovesForward runs the script's control flow for every
// combination of a fetch that fails some number of times: it must reach boot
// when a fetch succeeds within its attempts, end with an error otherwise,
// never jump backwards, and wait a bounded time in all.
func checkScriptOnlyMovesForward(t *testing.T, script string) {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(script, "\n"), "\n")
	labels := map[string]int{}
	for at, line := range lines {
		if name, ok := strings.CutPrefix(line, ":"); ok {
			labels[name] = at
		}
	}
	// run fails the first kernelFailures kernel fetches and the first
	// initrdFailures initrd fetches, and returns how the script ended and
	// how long it slept.
	run := func(kernelFailures, initrdFailures int) (ended string, slept int) {
		failures := map[string]int{"kernel": kernelFailures, "initrd": initrdFailures}
		for at := 1; at < len(lines); at++ {
			line := lines[at]
			command := strings.Fields(line)[0]
			switch {
			case strings.HasPrefix(line, ":"):
			case line == "boot":
				return "boot", slept
			case line == "exit 1":
				return "exit", slept
			case command == "sleep":
				seconds, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(line, "sleep "), " ||"))
				if err != nil {
					t.Fatalf("line %d: %q", at, line)
				}
				slept += seconds
			case command == "kernel" || command == "initrd":
				fetch, jump, found := strings.Cut(strings.TrimSuffix(line, " ||"), " && goto ")
				if !found || !strings.HasSuffix(line, " ||") || strings.ContainsAny(fetch, "&|;") {
					t.Fatalf("line %d does not go on after a failed fetch: %q", at, line)
				}
				if failures[command] > 0 {
					failures[command]--
					continue
				}
				to, ok := labels[jump]
				if !ok || to <= at {
					t.Fatalf("line %d jumps backwards or nowhere: %q", at, line)
				}
				at = to
			default:
				t.Fatalf("line %d is not a command the script may use: %q", at, line)
			}
		}
		return "fell off the end", slept
	}
	// The budget: 40 attempts at each file, with 185 seconds of pauses
	// between them. That is bounded, and it is longer than a rollout keeps
	// a process without the window's files in service.
	const attempts, budget = 40, 185
	for kernelFailures := 0; kernelFailures <= attempts; kernelFailures++ {
		for initrdFailures := 0; initrdFailures <= attempts; initrdFailures++ {
			ended, slept := run(kernelFailures, initrdFailures)
			want := "boot"
			if kernelFailures == attempts || initrdFailures == attempts {
				want = "exit"
			}
			if ended != want || slept > 2*budget {
				t.Fatalf("%d failed kernel and %d failed initrd fetches: the script ended at %s after sleeping %ds, want %s within %ds", kernelFailures, initrdFailures, ended, slept, want, 2*budget)
			}
		}
	}
	if _, slept := run(1, 0); slept != 1 {
		t.Fatalf("one failed fetch waited %ds, want a short first pause", slept)
	}
	// A file that every process refuses for the whole of a rollout's skew is
	// still being asked for when the skew ends, and the script then boots.
	for name, failures := range map[string][2]int{"the kernel": {attempts - 1, 0}, "the initrd": {0, attempts - 1}} {
		ended, slept := run(failures[0], failures[1])
		if ended != "boot" || slept != budget || time.Duration(slept)*time.Second <= RolloutSkew {
			t.Fatalf("%s refused %d times: the script ended at %s after %ds of pauses; it must outlast a rollout's %s and then boot", name, attempts-1, ended, slept, RolloutSkew)
		}
	}
	for at, pause := range ScriptRetryPauses() {
		if pause < 1 || pause > 5 || (at > 0 && pause < ScriptRetryPauses()[at-1]) {
			t.Fatalf("pause %d is %ds: the pauses grow from one second to five and no further", at, pause)
		}
	}
}

func TestAnEarlierSiteRefusesTheWidenedConflicts(t *testing.T) {
	device := regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9/_.:-]{0,62}$`)
	serial := regexp.MustCompile(`^[A-Za-z0-9._:+/ -]{1,64}$`)
	uuid := regexp.MustCompile(`^[0-9A-Fa-f-]{1,64}$`)
	kind := regexp.MustCompile(`^[a-z0-9_]{1,32}$`)
	earlier := func(c DiskConflict, code string) bool {
		return code == "target-disk-member" && device.MatchString(c.Target) && device.MatchString(c.Device) &&
			(c.Serial == "" || serial.MatchString(c.Serial)) && uuid.MatchString(c.UUID) && (c.Type == "" || kind.MatchString(c.Type))
	}
	shared := DiskConflict{Target: "nvme0n1p2", Device: "nvme1n1p2", Serial: "S5XXNA0R999999", UUID: "5e2f9a10-1111-4222-8333-944455556666", Type: "btrfs"}
	if !earlier(shared, "target-disk-member") || shared.ValidateFor("target-disk-member") != nil {
		t.Fatal("the earlier rule no longer matches what both builds take")
	}
	for name, test := range map[string]struct {
		code     string
		conflict DiskConflict
	}{
		"an md member with no UUID":   {"target-disk-member", DiskConflict{Target: "nvme0n1p2", Device: "nvme0n1p2", Type: "linux_raid_member"}},
		"an LVM physical volume":      {"target-disk-member", DiskConflict{Target: "nvme0n1p3", Device: "nvme0n1p3", UUID: "Ab3dEf-gH12-iJ34-kL56-mN78-oP90-qR12st", Type: "LVM2_member"}},
		"a filesystem UUID collision": {"fs-uuid-collision", DiskConflict{Target: "nvme0n1", Device: "nvme1n1p15", UUID: "9FD7-B211", Type: "vfat"}},
	} {
		if test.conflict.ValidateFor(test.code) != nil {
			t.Errorf("%s: this build refuses it", name)
		}
		if earlier(test.conflict, test.code) {
			t.Errorf("%s: an earlier site would read it, so the rollout order would not matter", name)
		}
	}
}
