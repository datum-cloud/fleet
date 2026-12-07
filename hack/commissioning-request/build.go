package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
)

// The labels a published site image carries: the digests of the boot
// artifacts its publish run built, which a site running that image expects
// its boot endpoint to serve. build/site-runtime.Dockerfile sets them.
const (
	loaderLabel    = "net.datum.fleet.https-boot.loader-digest"
	installerLabel = "net.datum.fleet.https-boot.installer-digest"
	burnInLabel    = "net.datum.fleet.https-boot.burnin-digest"
)

// buildDigests are the boot artifacts of one published build.
type buildDigests struct {
	Loader    string `json:"loader"`
	Installer string `json:"installer"`
	BurnIn    string `json:"burnIn"`
}

// siteImageConfig reads a site image's config from its registry, without
// pulling the image. It runs crane, which uses the caller's registry login.
var siteImageConfig = func(reference string) ([]byte, error) {
	out, err := exec.Command("crane", "config", reference).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil, fmt.Errorf("crane config %s: %s", reference, exit.Stderr)
		}
		return nil, fmt.Errorf("crane config %s: %w; install crane and log in to the registry", reference, err)
	}
	return out, nil
}

// siteImageDigests are the digests a published site image was built with.
// An image published without a boot image, or built locally, carries none
// and is refused: a plan written from it would pin nothing a site expects.
func siteImageDigests(reference string) (buildDigests, error) {
	if reference == "" {
		return buildDigests{}, errors.New("--site-image names the published site image, such as ghcr.io/datum-cloud/fleet-site-runtime:<bundle tag>")
	}
	data, err := siteImageConfig(reference)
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
	digests := buildDigests{Loader: labels[loaderLabel], Installer: labels[installerLabel], BurnIn: labels[burnInLabel]}
	for label, digest := range map[string]string{loaderLabel: digests.Loader, installerLabel: digests.Installer, burnInLabel: digests.BurnIn} {
		if !imageDigest.MatchString(digest) {
			return buildDigests{}, fmt.Errorf("%s carries no %s: it was published without a boot image, so it names no build's digests", reference, label)
		}
	}
	return digests, nil
}
