package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.datum.net/fleet/internal/site"
)

const (
	hostKey    = "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	systemUUID = "00000000-0000-4000-8000-000000000031"
	enrolled   = `{"bmc":{"endpoint":"https://192.0.2.31:443","systemID":"Self","systemUUID":"` + systemUUID + `"},"ssh":{"endpoint":"198.51.100.31:22","hostKey":"` + hostKey + `"}}`
)

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadConfig(t *testing.T) {
	dir := t.TempDir()
	relay := `"relay":{"endpoint":"198.51.100.40:22","hostKey":"` + hostKey + `"}`
	config, err := readConfig(writeFile(t, dir, "valid.json", `{"site":"example",`+relay+`,"devices":{"default/server-example-031":`+enrolled+`}}`))
	if err != nil || config.Site != "example" || config.Relay == nil || len(config.Devices) != 1 {
		t.Fatalf("valid enrollment = %+v, %v", config, err)
	}
	second := strings.NewReplacer("192.0.2.31", "192.0.2.32", "198.51.100.31", "198.51.100.32", systemUUID, "00000000-0000-4000-8000-000000000032").Replace(enrolled)
	for name, body := range map[string]string{
		"no-site":         `{"devices":{"default/a":` + enrolled + `}}`,
		"no-devices":      `{"site":"example","devices":{}}`,
		"no-namespace":    `{"site":"example","devices":{"a":` + enrolled + `}}`,
		"unknown-field":   `{"site":"example","password":"x","devices":{"default/a":` + enrolled + `}}`,
		"trailing":        `{"site":"example","devices":{"default/a":` + enrolled + `}} {}`,
		"http-bmc":        `{"site":"example","devices":{"default/a":` + strings.Replace(enrolled, "https://", "http://", 1) + `}}`,
		"loose-endpoint":  `{"site":"example","devices":{"default/a":` + strings.Replace(enrolled, ":443", ":443/", 1) + `}}`,
		"no-system-id":    `{"site":"example","devices":{"default/a":` + strings.Replace(enrolled, `"Self"`, `""`, 1) + `}}`,
		"uppercase-uuid":  `{"site":"example","devices":{"default/a":` + strings.Replace(enrolled, systemUUID, "00000000-0000-4000-8000-0000000000AB", 1) + `}}`,
		"no-ssh-port":     `{"site":"example","devices":{"default/a":` + strings.Replace(enrolled, "198.51.100.31:22", "198.51.100.31", 1) + `}}`,
		"md5-host-key":    `{"site":"example","devices":{"default/a":` + strings.Replace(enrolled, hostKey, "MD5:00:11", 1) + `}}`,
		"same-server":     `{"site":"example","devices":{"default/a":` + enrolled + `,"default/b":` + enrolled + `}}`,
		"same-ssh":        `{"site":"example","devices":{"default/a":` + enrolled + `,"default/b":` + strings.Replace(second, "198.51.100.32", "198.51.100.31", 1) + `}}`,
		"relay-is-target": `{"site":"example","relay":{"endpoint":"198.51.100.31:22","hostKey":"` + hostKey + `"},"devices":{"default/a":` + enrolled + `}}`,
		"relay-no-key":    `{"site":"example","relay":{"endpoint":"198.51.100.40:22"},"devices":{"default/a":` + enrolled + `}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := readConfig(writeFile(t, dir, name+".json", body)); err == nil {
				t.Fatal("want the enrollment refused")
			}
		})
	}
	if _, err := readConfig(writeFile(t, dir, "two.json", `{"site":"example","devices":{"default/a":`+enrolled+`,"default/b":`+second+`}}`)); err != nil {
		t.Fatalf("two distinct servers: %v", err)
	}
	if _, err := readConfig(""); err == nil {
		t.Fatal("want a missing path refused")
	}
}

func TestFileCredentials(t *testing.T) {
	dir := t.TempDir()
	pin := strings.Repeat("ab", 32)
	credentials := fileCredentials{Dir: dir}
	ctx := context.Background()
	if _, found, err := credentials.Lookup(ctx, "default/server-example-031"); found || err != nil {
		t.Fatalf("absent credential = %v, %v", found, err)
	}
	writeFile(t, dir, "server-example-031.username", "operator\n")
	writeFile(t, dir, "server-example-031.password", "synthetic-password\n")
	if _, found, err := credentials.Lookup(ctx, "default/server-example-031"); found || err != nil {
		t.Fatalf("partial credential = %v, %v", found, err)
	}
	writeFile(t, dir, "server-example-031.tlsPublicKeySHA256", strings.ToUpper(pin)+"\n")
	first, found, err := credentials.Lookup(ctx, "default/server-example-031")
	if err != nil || !found || first.Username != "operator" || first.Password != "synthetic-password" || first.Pin != pin || first.Version == "" {
		t.Fatalf("credential = %+v, %v, %v", first, found, err)
	}
	// A rotated file is read on the next use, as a new version.
	writeFile(t, dir, "server-example-031.password", "rotated-password\n")
	second, _, err := credentials.Lookup(ctx, "default/server-example-031")
	if err != nil || second.Password != "rotated-password" || second.Version == first.Version {
		t.Fatalf("rotated credential = %+v, %v", second, err)
	}
	writeFile(t, dir, "server-example-031.tlsPublicKeySHA256", "not-a-pin\n")
	if _, _, err := credentials.Lookup(ctx, "default/server-example-031"); err == nil {
		t.Fatal("want an invalid pin refused")
	}
	for _, device := range []string{"server-example-031", "default/../escape", "default/"} {
		if _, found, err := credentials.Lookup(ctx, device); found || err == nil {
			t.Fatalf("%q read a credential", device)
		}
	}
}

func TestRunnerBindsEachServer(t *testing.T) {
	dir := t.TempDir()
	config, err := readConfig(writeFile(t, dir, "site.json", `{"site":"example","relay":{"endpoint":"198.51.100.40:22","hostKey":"`+hostKey+`"},"devices":{"default/server-example-031":`+enrolled+`}}`))
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "store")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := site.OpenStore(state, nil)
	if err != nil {
		t.Fatal(err)
	}
	runner := config.runner(store, site.NewResults(store), dir, filepath.Join(dir, "key"))
	kinds, ok := runner.Kinds["DeviceCommissioning"].(hostKinds)
	if !ok || len(runner.Kinds) != 1 || runner.Site != "example" {
		t.Fatalf("runner serves %v", runner.Kinds)
	}
	worker := kinds["default/server-example-031"]
	if host := worker.RunningHost; host == nil || host.Device != "default/server-example-031" || host.SystemUUID != systemUUID || host.UID != "" || host.CallbackOrigin != "" || host.Endpoint != "198.51.100.31:22" || host.HostKey != hostKey {
		t.Fatalf("bound host = %+v", worker.RunningHost)
	}
	access := runner.Access.(site.RedfishAccess)
	if target, ok := access.Targets.Target("default/server-example-031"); !ok || target.SystemID != "Self" || target.SystemUUID != systemUUID || access.Dial == nil {
		t.Fatalf("access = %+v", access)
	}
	// A Device the site does not enroll is refused before any worker runs.
	other := &site.Work{Assignment: site.Assignment{Device: "default/server-example-099"}}
	if refusal := kinds.Check(context.Background(), other); refusal == nil || refusal.Reason != site.ReasonNotEnrolled {
		t.Fatalf("unenrolled Device check = %+v", refusal)
	}
	if _, err := kinds.Run(context.Background(), other); err == nil {
		t.Fatal("an unenrolled Device ran")
	}
}
