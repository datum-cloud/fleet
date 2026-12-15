package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

// The labels a published site image carries: the digests of the boot
// artifacts its publish run built, which a site running that image expects
// its boot endpoint to serve. build/site-runtime.Dockerfile sets them.
const (
	loaderLabel    = "net.datum.fleet.https-boot.loader-digest"
	installerLabel = "net.datum.fleet.https-boot.installer-digest"
	burnInLabel    = "net.datum.fleet.https-boot.burnin-digest"
)

// buildDigests are the boot artifacts of one published build, and the site
// image they were read from, by digest.
type buildDigests struct {
	SiteImage string `json:"siteImage"`
	Loader    string `json:"loader"`
	Installer string `json:"installer"`
	BurnIn    string `json:"burnIn"`
}

// crane runs one crane subcommand against a registry, without pulling an
// image. crane uses the caller's registry login.
func crane(subcommand, reference string) ([]byte, error) {
	out, err := exec.Command("crane", subcommand, reference).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil, fmt.Errorf("crane %s %s: %s", subcommand, reference, exit.Stderr)
		}
		return nil, fmt.Errorf("crane %s %s: %w; install crane and log in to the registry", subcommand, reference, err)
	}
	return out, nil
}

// siteImageDigest resolves a site image reference to its digest, and
// siteImageConfig reads the config of a reference.
var (
	siteImageDigest = func(reference string) ([]byte, error) { return crane("digest", reference) }
	siteImageConfig = func(reference string) ([]byte, error) { return crane("config", reference) }
)

// notice is where the tool says which image it read, apart from the
// object it prints.
var notice io.Writer = os.Stderr

// repository is a reference without its tag or digest.
func repository(reference string) string {
	name, _, _ := strings.Cut(reference, "@")
	if colon := strings.LastIndex(name, ":"); colon > strings.LastIndex(name, "/") {
		name = name[:colon]
	}
	return name
}

// siteImageDigests are the digests a published site image was built with.
// An image published without a boot image, or built locally, carries none
// and is refused: a plan written from it would pin nothing a site expects.
// A tag can move, so the reference is resolved to a digest once, the labels
// are read by that digest, and the digest is reported.
func siteImageDigests(reference string) (buildDigests, error) {
	if reference == "" {
		return buildDigests{}, errors.New("--site-image names the published site image, such as ghcr.io/datum-cloud/fleet-site-runtime:<bundle tag>")
	}
	resolved, err := siteImageDigest(reference)
	if err != nil {
		return buildDigests{}, err
	}
	digest := strings.TrimSpace(string(resolved))
	if !imageDigest.MatchString(digest) {
		return buildDigests{}, fmt.Errorf("%s did not resolve to a digest", reference)
	}
	pinned := repository(reference) + "@" + digest
	data, err := siteImageConfig(pinned)
	if err != nil {
		return buildDigests{}, err
	}
	var config struct {
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"config"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return buildDigests{}, fmt.Errorf("the config of %s does not parse", reference)
	}
	labels := config.Config.Labels
	digests := buildDigests{SiteImage: pinned, Loader: labels[loaderLabel], Installer: labels[installerLabel], BurnIn: labels[burnInLabel]}
	for label, digest := range map[string]string{loaderLabel: digests.Loader, installerLabel: digests.Installer, burnInLabel: digests.BurnIn} {
		if !imageDigest.MatchString(digest) {
			return buildDigests{}, fmt.Errorf("%s carries no %s: it was published without a boot image, so it names no build's digests", reference, label)
		}
	}
	fmt.Fprintf(notice, "read the boot digests of %s, which %s names now\n", pinned, reference)
	return digests, nil
}
