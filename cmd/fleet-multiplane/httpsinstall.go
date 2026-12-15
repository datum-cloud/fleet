package main

import (
	"encoding/pem"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site/redfishwork"
)

// diagnosticOnlyEnv configures the Redfish-mode HTTPS boot diagnostic for
// one Device. A hardware site refuses it: its install names no Device or
// source address and always requires the root enrolled.
var diagnosticOnlyEnv = []string{"FLEET_HTTPS_BOOT_DEVICE", "FLEET_HTTPS_BOOT_SOURCE", "FLEET_HTTPS_BOOT_TRUST"}

// httpsInstallEnv is what a hardware site's HTTPS install needs from its
// environment. The site takes all of it or none of it.
var httpsInstallEnv = []string{"FLEET_HTTPS_BOOT_URL", "FLEET_HTTPS_BOOT_ROOT_FILE", "FLEET_HTTPS_BOOT_EVIDENCE_ORIGIN", "FLEET_HTTPS_BOOT_EVIDENCE_TOKEN_FILE"}

// httpsDigestEnv are optional. A site image published with its boot image
// carries the digests of the loader and the installer its own publish run
// built, and expects those. A setting here asserts one: the site runs no
// install while it names another digest than the build's. An image built
// without digests, as a release or a local build is, takes both from these
// settings, and without them the site starts and refuses every install and
// burn-in.
const (
	loaderDigestEnv    = "FLEET_HTTPS_BOOT_LOADER_DIGEST"
	installerDigestEnv = "FLEET_HTTPS_INSTALL_INSTALLER_DIGEST"
	earlierRootsEnv    = "FLEET_HTTPS_BOOT_EARLIER_ROOTS_FILE"
)

// buildDigests are the digests this binary was published with.
var buildDigests = httpsboot.Build

var sha256Digest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// hardwareHTTPSInstall is a hardware site's staff install worker, or nil
// when none of its environment is set. Every value is public except the
// evidence token, which stays in its file and is read per request.
func hardwareHTTPSInstall(getenv func(string) string) (*redfishwork.HTTPSInstall, error) {
	for _, key := range diagnosticOnlyEnv {
		if getenv(key) != "" {
			return nil, errors.New("a hardware site refuses " + key + ": it configures the Redfish site's HTTPS boot diagnostic, and the hardware site's install names no Device or source address")
		}
	}
	var missing []string
	for _, key := range httpsInstallEnv {
		if getenv(key) == "" {
			missing = append(missing, key)
		}
	}
	switch {
	case len(missing) == len(httpsInstallEnv) && getenv(loaderDigestEnv) == "" && getenv(installerDigestEnv) == "":
		return nil, nil
	case len(missing) != 0:
		return nil, errors.New("a hardware site's HTTPS install needs all of its settings; missing " + strings.Join(missing, ", "))
	}
	build := buildDigests()
	loader, loaderRefusal, err := expectedDigest(loaderDigestEnv, getenv(loaderDigestEnv), build.Loader)
	if err != nil {
		return nil, err
	}
	installer, installerRefusal, err := expectedDigest(installerDigestEnv, getenv(installerDigestEnv), build.Installer)
	if err != nil {
		return nil, err
	}
	bootURL, err := httpsboot.ParseBootURL(getenv("FLEET_HTTPS_BOOT_URL"))
	if err != nil {
		return nil, err
	}
	// The root and the token come from volumes the Deployment marks
	// optional. A file that is not there must not stop the site, which
	// also runs power operations: the site starts and refuses every
	// install and burn-in until a start finds the file. The worker it
	// returns holds nothing but the reason, so nothing can run without a
	// readable root and token.
	root, err := os.ReadFile(getenv("FLEET_HTTPS_BOOT_ROOT_FILE"))
	if err != nil {
		return &redfishwork.HTTPSInstall{Refuse: "this site's boot root is unreadable, so the site runs no HTTPS install and no burn-in: FLEET_HTTPS_BOOT_ROOT_FILE names a file that cannot be read; create key " + bootRootKey + " in ConfigMap " + bootRootConfigMap + " and restart the site"}, nil
	}
	fingerprint, err := httpsboot.RootFingerprint(root)
	if err != nil {
		return nil, err
	}
	earlier, earlierRefusal, err := earlierRoots(getenv(earlierRootsEnv), fingerprint)
	if err != nil {
		return nil, err
	}
	if err := checkEvidenceToken(getenv("FLEET_HTTPS_BOOT_EVIDENCE_TOKEN_FILE")); errors.Is(err, errTokenUnreadable) {
		return &redfishwork.HTTPSInstall{Refuse: "this site's evidence token is unreadable, so the site runs no HTTPS install and no burn-in: FLEET_HTTPS_BOOT_EVIDENCE_TOKEN_FILE names a file that cannot be read; create key " + evidenceTokenKey + " in Secret " + evidenceTokenSecret + " and restart the site"}, nil
	} else if err != nil {
		return nil, err
	}
	endpoint, err := newInstallEndpoint(getenv("FLEET_HTTPS_BOOT_EVIDENCE_ORIGIN"), bootURL.Addr, root, getenv("FLEET_HTTPS_BOOT_EVIDENCE_TOKEN_FILE"))
	if err != nil {
		return nil, err
	}
	var unknown []string
	if loader == "" {
		unknown = append(unknown, loaderDigestEnv)
	}
	if installer == "" {
		unknown = append(unknown, installerDigestEnv)
	}
	var noDigests string
	if len(unknown) != 0 {
		noDigests = "this site's image carries no boot digests and " + strings.Join(unknown, " and ") + map[bool]string{false: " is", true: " are"}[len(unknown) > 1] + " not set, so the site runs no HTTPS install and no burn-in; run a site image published together with its boot image, or set the digests of the build the boot endpoint serves"
	}
	return &redfishwork.HTTPSInstall{BootURL: bootURL, LoaderDigest: loader, InstallerDigest: installer, RootPEM: string(root), RootSHA256: fingerprint, EarlierRootsPEM: earlier, Endpoint: endpoint,
		Refuse: strings.Join(slices.DeleteFunc([]string{noDigests, loaderRefusal, installerRefusal, earlierRefusal}, func(refusal string) bool { return refusal == "" }), "; ")}, nil
}

const maxEarlierRoots = 16

func earlierRoots(path, current string) (roots []string, refusal string, err error) {
	if path == "" {
		return nil, "", nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, "this site's earlier boot roots are unreadable, so the site runs no HTTPS install and no burn-in: " + earlierRootsEnv + " names a file that cannot be read; create key " + earlierRootsKey + " in ConfigMap " + bootRootConfigMap + " or remove the setting, and restart the site", nil
	}
	seen := map[string]bool{current: true}
	for rest := []byte(strings.TrimSpace(string(data))); len(rest) > 0; {
		block, after := pem.Decode(rest)
		if block == nil || block.Type != "CERTIFICATE" {
			return nil, "", errors.New(earlierRootsEnv + " must hold only PEM certificates")
		}
		certificate := string(pem.EncodeToMemory(block))
		fingerprint, err := redfish.BootCertificateSHA256(certificate)
		if err != nil {
			return nil, "", fmt.Errorf("%s: %w", earlierRootsEnv, err)
		}
		if !seen[fingerprint] {
			seen[fingerprint] = true
			roots = append(roots, certificate)
		}
		if len(roots) > maxEarlierRoots {
			return nil, "", fmt.Errorf("%s holds more than %d boot roots", earlierRootsEnv, maxEarlierRoots)
		}
		rest = []byte(strings.TrimSpace(string(after)))
	}
	return roots, "", nil
}

// expectedDigest is the digest the site expects the endpoint to serve: the
// one its build was published with, or the configured one when the build
// carries none, or empty when neither names one, which the caller turns
// into a refusal of every run. Both must be sha256:<hex>. When they differ the build's
// stands and refusal says why the site runs no install until the setting
// is removed: a setting left from an earlier build must not stop the site,
// and must not pass for the build's digest either.
func expectedDigest(key, configured, built string) (digest, refusal string, err error) {
	switch {
	case configured != "" && !sha256Digest.MatchString(configured):
		return "", "", errors.New(key + " must be sha256:<64 lowercase hex>")
	case built != "" && !sha256Digest.MatchString(built):
		return "", "", errors.New("this site image was built with a digest that is not sha256:<64 lowercase hex> where " + key + " is expected")
	case configured == "" && built == "":
		return "", "", nil
	case built == "":
		return configured, "", nil
	case configured != "" && configured != built:
		return built, "this site's " + key + " asserts " + configured + ", and its build was published with " + built + "; remove the setting, which a published site no longer needs", nil
	}
	return built, "", nil
}

// evidenceTokenSecret and evidenceTokenKey are the Secret and key the
// hardware site's Deployment mounts as the evidence token file, and
// bootRootConfigMap and bootRootKey the ConfigMap and key it mounts as the
// boot root.
const (
	bootRootConfigMap   = "fleet-site-https-boot-root"
	bootRootKey         = "root.pem"
	earlierRootsKey     = "earlier-roots.pem"
	evidenceTokenSecret = "fleet-site-https-boot-token"
	evidenceTokenKey    = "token"
	maxEvidenceToken    = 4096
)

var errTokenUnreadable = errors.New("the evidence token file is unreadable")

// checkEvidenceToken reads the evidence token once at startup. A file that
// cannot be read is errTokenUnreadable, which the caller turns into a
// refusal of every install. A token that is there and malformed stops the
// site, as any malformed setting does. The client reads the file again per
// request, so a rotated token takes effect without a restart.
func checkEvidenceToken(path string) error {
	token, err := os.ReadFile(path)
	if err != nil {
		return errTokenUnreadable
	}
	trimmed := strings.TrimSpace(string(token))
	if len(trimmed) < httpsboot.MinTokenLength || len(trimmed) > maxEvidenceToken || strings.ContainsAny(trimmed, " \t\r\n") {
		return fmt.Errorf("key %s of Secret %s must hold one evidence token of %d to %d non-space characters", evidenceTokenKey, evidenceTokenSecret, httpsboot.MinTokenLength, maxEvidenceToken)
	}
	return nil
}

// newInstallEndpoint builds the boot endpoint's evidence client, pinned to
// the boot root and the boot address and authenticated by the token file.
var newInstallEndpoint = func(origin string, identity netip.Addr, rootPEM []byte, tokenFile string) (redfishwork.InstallEndpoint, error) {
	client, err := httpsboot.NewEvidenceClient(origin, identity, rootPEM, tokenFile, 15*time.Second)
	if err != nil {
		return nil, err
	}
	return client, nil
}
