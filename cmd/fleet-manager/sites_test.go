package main

import (
	"os"
	"path/filepath"
	"testing"

	"go.datum.net/fleet/internal/delivery"
)

func TestSiteAPIConfig(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	valid := `{"sites":[{"name":"example","url":"http://site.example.svc:8091","tokenFile":"/var/run/site/token","devices":["server-example-031","server-example-032"]}]}`
	configured, err := readAPISites(write("valid.json", valid))
	if err != nil || len(configured) != 1 || configured[0].Name != "example" || len(configured[0].Devices) != 2 {
		t.Fatalf("valid configuration = %+v, %v", configured, err)
	}
	for name, body := range map[string]string{
		"empty":          `{"sites":[]}`,
		"no-name":        `{"sites":[{"url":"http://site","tokenFile":"/token","devices":["a"]}]}`,
		"relative-token": `{"sites":[{"name":"example","url":"http://site","tokenFile":"token","devices":["a"]}]}`,
		"no-devices":     `{"sites":[{"name":"example","url":"http://site","tokenFile":"/token","devices":[]}]}`,
		"namespaced":     `{"sites":[{"name":"example","url":"http://site","tokenFile":"/token","devices":["default/a"]}]}`,
		"unknown-field":  `{"sites":[{"name":"example","url":"http://site","tokenFile":"/token","token":"inline","devices":["a"]}]}`,
		"trailing":       valid + `{}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := readAPISites(write(name+".json", body)); err == nil {
				t.Fatal("want the configuration refused")
			}
		})
	}
	if _, err := readAPISites(filepath.Join(dir, "absent.json")); err == nil {
		t.Fatal("want an absent file refused")
	}

	routing := func() *delivery.Sites {
		sites := delivery.NewSites()
		if err := sites.Attach(syntheticSite, nil, "central-metal-01"); err != nil {
			t.Fatal(err)
		}
		return sites
	}
	sites := routing()
	if err := attachAPISites(sites, configured); err != nil {
		t.Fatal(err)
	}
	if len(sites.Sites) != 2 || sites.Devices["server-example-031"] != "example" || sites.Devices["server-example-032"] != "example" || sites.Devices["central-metal-01"] != syntheticSite {
		t.Fatalf("routing = %v", sites.Devices)
	}
	// One site serves each Device, and a site name is used once.
	if err := attachAPISites(sites, configured); err == nil {
		t.Fatal("a site attached twice")
	}
	if err := attachAPISites(routing(), []apiSite{{Name: "example", URL: "http://site", TokenFile: "/token", Devices: []string{"central-metal-01"}}}); err == nil {
		t.Fatal("a Device gained a second site")
	}
	if err := attachAPISites(routing(), []apiSite{{Name: "example", URL: "ftp://site", TokenFile: "/token", Devices: []string{"a"}}}); err == nil {
		t.Fatal("a site URL outside http and https attached")
	}
}

func TestSiteAPIConfigNeedsSyntheticStaging(t *testing.T) {
	flags := &managerFlags{configPath: "/config", leaderElectionNamespace: "fleet-system", siteAPIConfig: "/sites.json"}
	if err := flags.validate(); err == nil {
		t.Fatal("--site-api-config was accepted without --synthetic-staging")
	}
}
