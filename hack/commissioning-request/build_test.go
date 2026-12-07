package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// A plan written with --site-image pins the burn-in image the site image's
// publish run built, and boot-digests prints that build's three digests.
func TestThePlanPinsTheSiteImagesBuild(t *testing.T) {
	const image = "registry.example/fleet-site-runtime:v0.0.0-example"
	digest := func(of string) string { return "sha256:" + strings.Repeat(of, 64) }
	labels := map[string]string{loaderLabel: digest("1"), installerLabel: digest("2"), burnInLabel: digest("3")}
	var asked string
	original, originalDigest, originalNotice := siteImageConfig, siteImageDigest, notice
	t.Cleanup(func() { siteImageConfig, siteImageDigest, notice = original, originalDigest, originalNotice })
	var said bytes.Buffer
	notice = &said
	// The tag is resolved once, and the labels are read by that digest.
	const pinned = "registry.example/fleet-site-runtime@sha256:" + "5555555555555555555555555555555555555555555555555555555555555555"
	resolve := func(reference string) ([]byte, error) {
		if reference != image {
			return nil, errors.New("resolved " + reference)
		}
		return []byte(strings.TrimPrefix(pinned, "registry.example/fleet-site-runtime@") + "\n"), nil
	}
	siteImageDigest = resolve
	registry := func(reference string) ([]byte, error) {
		asked = reference
		return json.Marshal(map[string]any{"architecture": "amd64", "config": map[string]any{"Labels": labels}})
	}
	siteImageConfig = registry
	plan := func(extra ...string) []string {
		return append([]string{"burnin-plan", "--name", "burnin-plan", "--namespace", "default", "--username", "plan-author@example.com", "--select", "fleet.datumapis.com/hardware-model=example",
			"--duration", "10m", "--cores", "64", "--memory", "512Gi", "--disks", "2", "--min-disk", "400Gi", "--interfaces", "2"}, extra...)
	}
	var out bytes.Buffer
	if err := run(plan("--site-image", image), &out); err != nil {
		t.Fatal(err)
	}
	var burnIn ops.DeviceCommissioningPlan
	if err := json.Unmarshal(out.Bytes(), &burnIn); err != nil || burnIn.Spec.Content.BurnIn.Image.Digest != digest("3") || asked != pinned || !strings.Contains(said.String(), pinned) {
		t.Fatalf("the plan pins %q, read from %q: %v", burnIn.Spec.Content.BurnIn.Image.Digest, asked, err)
	}
	out.Reset()
	if err := run([]string{"boot-digests", "--site-image", image}, &out); err != nil {
		t.Fatal(err)
	}
	var printed buildDigests
	if err := json.Unmarshal(out.Bytes(), &printed); err != nil || printed != (buildDigests{SiteImage: pinned, Loader: digest("1"), Installer: digest("2"), BurnIn: digest("3")}) {
		t.Fatalf("boot-digests printed %s: %v", out.String(), err)
	}
	for name, scenario := range map[string]struct {
		args   []string
		change func()
		want   string
	}{
		"both sources":            {plan("--site-image", image, "--image-digest", digest("3")), func() {}, "not both"},
		"neither source":          {plan(), func() {}, "the burn-in image digest must be sha256"},
		"no image named":          {[]string{"boot-digests"}, func() {}, "--site-image names the published site image"},
		"an image with no digest": {plan("--site-image", image), func() { labels[burnInLabel] = "" }, "published without a boot image"},
		"an unlabelled image":     {[]string{"boot-digests", "--site-image", image}, func() { labels = nil }, "published without a boot image"},
		"an unreadable registry": {plan("--site-image", image), func() {
			siteImageConfig = func(string) ([]byte, error) { return nil, errors.New("crane config: unauthorized") }
		}, "unauthorized"},
		"a tag that resolves to no digest": {plan("--site-image", image), func() {
			siteImageDigest = func(string) ([]byte, error) { return []byte("latest\n"), nil }
		}, "did not resolve to a digest"},
		"a tag the registry does not have": {plan("--site-image", image), func() {
			siteImageDigest = func(string) ([]byte, error) { return nil, errors.New("crane digest: MANIFEST_UNKNOWN") }
		}, "MANIFEST_UNKNOWN"},
	} {
		scenario.change()
		out.Reset()
		if err := run(scenario.args, &out); err == nil || !strings.Contains(err.Error(), scenario.want) || out.Len() != 0 {
			t.Errorf("%s: %v, printed %q", name, err, out.String())
		}
		labels, siteImageConfig, siteImageDigest = map[string]string{loaderLabel: digest("1"), installerLabel: digest("2"), burnInLabel: digest("3")}, registry, resolve
	}
}
