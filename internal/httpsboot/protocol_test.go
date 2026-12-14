package httpsboot

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.datum.net/fleet/internal/httpsboot/protocoltest"
)

// An endpoint serves the loaders, installers and burn-in images of earlier
// generations for as long as its image carries them. This pins what they
// depend on: the script an earlier loader is handed, and the answer to every
// request an installer, the first-boot report and a burn-in image send. The
// requests are read from the files those images' own tests pin, so the two
// sides cannot drift apart. Each request is sent twice: the images send a
// request again when they saw no answer.
func TestTheEndpointAnswersEarlierGenerationsAsBefore(t *testing.T) {
	var sections []protocoltest.Section
	named := func(text, capability, key string) string {
		return strings.ReplaceAll(strings.ReplaceAll(text, capability, "{capability}"), key, "{key}")
	}
	answer := func(got response) string {
		line := fmt.Sprint(got.code)
		if got.header.Get("Connection") == "close" {
			line += " and closes the connection"
		}
		if kind := got.header.Get("Content-Type"); kind == "application/json" {
			line += " " + kind + " " + protocoltest.Shape(t, []byte(got.body))
		}
		return line
	}

	// What firmware, the loader and the script fetch, and the script itself.
	install := newInstallFixture(t)
	installRequest := install.defaultRequest()
	burnIn := newBurnInFixture(t)
	burnInRequest := burnIn.defaultBurnIn()
	for _, window := range []struct {
		name    string
		f       *installFixture
		request OpenRequest
		initrd  string
	}{{"an install window", install, installRequest, WindowInitrd}, {"a burn-in window", burnIn.installFixture, burnInRequest, WindowBurnInInitrd}} {
		if opened := window.f.open(window.request); opened.code != http.StatusOK {
			t.Fatalf("open: %d %s", opened.code, opened.body)
		}
		key, mac := WindowKey(window.request.Operation), window.request.MACs[0]
		loaderURL := window.f.fetchLoader(window.request, installSource)
		script := call(window.f.boot, http.MethodGet, NextPath(mac), installSource, nil, false)
		capability := window.f.capability(installSource, mac)
		fetches := protocoltest.Section{Name: "the boot of " + window.name, Lines: []string{
			"GET /boot/v1/b/{boot secret}/ipxe.efi -> " + answer(loaderURL) + " " + loaderURL.header.Get("Content-Type"),
			"GET /boot/v1/next/{mac} -> " + answer(script) + " " + script.header.Get("Content-Type"),
		}}
		for _, file := range []string{WindowKernel, window.initrd} {
			got := call(window.f.boot, http.MethodGet, WindowPath(capability, file), installSource, nil, false)
			fetches.Lines = append(fetches.Lines, "GET "+protocoltest.Path(WindowPath(capability, file))+" -> "+answer(got)+" "+got.header.Get("Content-Type"))
		}
		sections = append(sections, fetches,
			protocoltest.Section{Name: "the next script of " + window.name, Lines: strings.Split(strings.TrimSuffix(strings.ReplaceAll(named(script.body, capability, key), mac, "{mac}"), "\n"), "\n")})
	}

	// A process that does not hold a window's image, while a rollout keeps
	// it in service: the loader and the script ask again on this answer.
	site := newGenerationSite(t)
	older, newer := generationOf(t, "older"), generationOf(t, "newer")
	holder := site.process(t, older)
	skewed := older.install(holder, contractOp, "default/server-example", installMACs[0])
	holder.open(skewed)
	holder.fetchLoader(skewed, installSource)
	capability := holder.capability(installSource, installMACs[0])
	other := site.process(t, newer)
	refusals := protocoltest.Section{Name: "a process that does not hold the window's image"}
	for _, path := range []string{NextPath(installMACs[0]), WindowPath(capability, WindowKernel), WindowPath(capability, WindowInitrd), WindowPath(capability, WindowConfig)} {
		got := call(other.boot, http.MethodGet, path, installSource, nil, false)
		refusals.Lines = append(refusals.Lines, "GET "+strings.ReplaceAll(protocoltest.Path(path), installMACs[0], "{mac}")+" -> "+answer(got))
	}
	sections = append(sections, refusals)

	// Every request the images send, from the files their own tests pin.
	bodies := func(operation string, burnIn bool) []string {
		if burnIn {
			fault := passed(operation)
			fault.Result, fault.Code = BurnInFailed, "memory-mismatch"
			return []string{`{"state":"started"}`, `{"state":"running"}`, `{"state":"failed","code":"cpu-affinity"}`, encoded(t, passed(operation)), encoded(t, fault)}
		}
		return []string{`{"state":"started"}`, `{"state":"written"}`, `{"state":"failed","code":"uuid-mismatch"}`,
			`{"state":"failed","code":"fs-uuid-collision","conflict":{"target":"nvme0n1","device":"nvme1n1p15","uuid":"9FD7-B211","type":"vfat"}}`, encoded(t, installReport(operation)),
			`{"state":"written","overwritten":[{"device":"nvme0n1p3","type":"LVM2_member","uuid":"Aa1Bb2-Cc3D-d4Ee-5Ff6-Gg7H-h8Ii-9Jj0Kk","volume":"vg0"}]}`}
	}
	for _, image := range []struct {
		file   string
		burnIn bool
	}{{filepath.Join("..", "osinstall", "testdata", "requests.golden"), false}, {filepath.Join("..", "burnin", "testdata", "requests.golden"), true}} {
		for _, section := range protocoltest.Read(t, image.file) {
			var f *installFixture
			var request OpenRequest
			if image.burnIn {
				fixture := newBurnInFixture(t)
				f, request = fixture.installFixture, fixture.defaultBurnIn()
			} else {
				f = newInstallFixture(t)
				request = f.defaultRequest()
			}
			if opened := f.open(request); opened.code != http.StatusOK {
				t.Fatalf("open: %d %s", opened.code, opened.body)
			}
			f.pin(request, installSource)
			key, capability := WindowKey(request.Operation), f.capability(installSource, request.MACs[0])
			answered := protocoltest.Section{Name: section.Name}
			for _, line := range section.Lines {
				fields := strings.SplitN(line, " ", 4)
				path := strings.ReplaceAll(strings.ReplaceAll(fields[1], "{capability}", capability), "{key}", key)
				var body []byte
				if len(fields) == 4 {
					for _, candidate := range bodies(request.Operation, image.burnIn) {
						if protocoltest.Shape(t, []byte(candidate)) == fields[3] {
							body = []byte(candidate)
						}
					}
					if body == nil || fields[2] != "application/json" {
						t.Fatalf("%s holds %q, a request this test has no body for.\n%s", image.file, line, protocoltest.Rule)
					}
				}
				if strings.HasPrefix(path, ReportPrefix) && image.burnIn {
					// A verdict is taken once the workload ran its duration.
					f.clock.Advance(time.Duration(request.BurnIn.DurationSeconds) * time.Second)
				}
				first := call(f.boot, fields[0], path, installSource, body, false)
				again := call(f.boot, fields[0], path, installSource, body, false)
				answered.Lines = append(answered.Lines, line, "  -> "+answer(first), "  sent again -> "+answer(again))
			}
			sections = append(sections, answered)
		}
	}
	protocoltest.Compare(t, filepath.Join("testdata", "protocol.golden"), protocoltest.Format(sections))
}

func encoded(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The site worker reads a burn-in window from the evidence port and decides
// the operation from it, and during a rollout it reads from an endpoint one
// build older or newer than itself. This pins the shape of that answer at
// each step of a burn-in, so a field that is renamed, dropped or changes its
// type fails here.
// It pins names and types, and of the values only the state: a
// verdict that changed its result's wording would not fail here.
func TestTheEvidencePortServesABurnInWindowAsBefore(t *testing.T) {
	var sections []protocoltest.Section
	for _, run := range []struct {
		name  string
		steps []string
	}{
		{"a burn-in that passes", []string{"started", "running", "passed"}},
		{"a burn-in that finds a fault", []string{"started", "running", "faulted"}},
		{"a burn-in that refuses to run", []string{"started", "refused"}},
	} {
		f := newBurnInFixture(t)
		request := f.defaultBurnIn()
		key := WindowKey(request.Operation)
		section := protocoltest.Section{Name: run.name}
		read := func(after string) {
			got := call(f.evidence, http.MethodGet, EvidenceWindowPath(key), workerSource, nil, true)
			if got.code != http.StatusOK || got.header.Get("Content-Type") != "application/json" {
				t.Fatalf("%s, %s: the window was not served: %d %s", run.name, after, got.code, got.body)
			}
			section.Lines = append(section.Lines, "GET /evidence/v1/windows/{key} "+after, "  -> 200 application/json "+protocoltest.Shape(t, []byte(got.body)))
		}
		sent := func(what string, got response, want int) {
			if got.code != want {
				t.Fatalf("%s, %s: %d %s", run.name, what, got.code, got.body)
			}
		}
		sent("open", f.open(request), http.StatusOK)
		read("after the open")
		f.pin(request, installSource)
		capability := f.capability(installSource, request.MACs[0])
		sent("config", call(f.boot, http.MethodGet, WindowPath(capability, WindowConfig), installSource, nil, false), http.StatusOK)
		read("after the image fetched its config")
		for _, step := range run.steps {
			switch step {
			case "started":
				sent(step, f.post(capability, installSource, `{"state":"started"}`), http.StatusNoContent)
				read("after the image started")
			case "running":
				sent(step, f.post(capability, installSource, `{"state":"running"}`), http.StatusNoContent)
				read("after the workload began")
			case "refused":
				sent(step, f.post(capability, installSource, `{"state":"failed","code":"cpu-affinity"}`), http.StatusNoContent)
				read("after the image refused to run")
			case "passed", "faulted":
				// A verdict is taken once the workload ran its duration.
				f.clock.Advance(time.Duration(request.BurnIn.DurationSeconds) * time.Second)
				report := passed(request.Operation)
				if step == "faulted" {
					report.Result, report.Code = BurnInFailed, "memory-mismatch"
				}
				sent(step, f.verdict(key, installSource, report), http.StatusOK)
				read("after the verdict")
			}
		}
		sections = append(sections, section)
	}
	protocoltest.Compare(t, filepath.Join("testdata", "burnin_status.golden"), protocoltest.Format(sections))
}
