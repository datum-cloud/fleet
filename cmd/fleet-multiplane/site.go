package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/crypto/ssh"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.datum.net/fleet/internal/coordination"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/fixture"
	"go.datum.net/fleet/internal/site/powerwork"
	"go.datum.net/fleet/internal/site/redfishwork"
	"go.datum.net/fleet/internal/site/vmwork"
)

func memberBootReader(config *rest.Config, entry *site.MemberEnrollment) (func(context.Context) (*coordination.CommissioningBoot, error), error) {
	target, binding := entry.Target, entry.Binding
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	reader, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		return nil, err
	}
	credentials := site.SecretCredentials{Approved: entry, Reader: reader, Namespace: entry.CredentialNamespace, Project: binding.Project}
	if credentials.Namespace == "" {
		return nil, errors.New("credential namespace required")
	}
	return func(ctx context.Context) (*coordination.CommissioningBoot, error) {
		cred, found, err := credentials.Lookup(ctx, binding.Device)
		if err != nil || !found {
			return nil, errors.New("device credential unavailable")
		}
		pin, err := redfish.ParsePin(cred.Pin)
		if err != nil {
			return nil, err
		}
		bmc, err := redfish.NewPinnedClientVia(target.Endpoint, cred.Username, cred.Password, pin, 5*time.Second, entry.TCPGateway)
		if err != nil {
			return nil, err
		}
		at := time.Now().UTC()
		system, err := bmc.Identify(ctx, target)
		if err != nil {
			return nil, err
		}
		if !system.ExplicitPXEOnce() {
			return nil, errors.New("no explicit Pxe/Once capability")
		}
		return &coordination.CommissioningBoot{Target: "Pxe", Enabled: "Once", SystemUUID: system.UUID, Pin: pin, ObservedAt: at}, nil
	}, nil
}

// The site's retained volume: the site store, the local VM disks, and the
// installer artifacts baked into the site image.
const (
	defaultStore = "/var/lib/fleet-local/site"
	vmDisks      = "/var/lib/fleet-local/vm"
	artifacts    = "/opt/fleet-local/artifacts"
	// libvirtSocketDir is where a local VM site mounts the hypervisor. A
	// Redfish site must not have it.
	libvirtSocketDir = "/run/fleet-libvirt"
)

// openStore opens the site store, creating its owner-only root once. A
// read-only role, such as the boot server, finds it existing.
func openStore() (*site.Store, error) {
	root := os.Getenv("FLEET_SITE_STATE")
	if root == "" {
		root = defaultStore
	}
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return nil, errors.New("FLEET_SITE_STATE must be a clean absolute path")
	}
	if _, err := os.Stat(root); os.IsNotExist(err) {
		if err := os.MkdirAll(root, 0o700); err != nil {
			return nil, err
		}
	}
	return site.OpenStore(root, nil)
}

func siteImage() (string, error) { return redfish.VerifyArtifacts(artifacts) }

func bootRoot() (string, error) {
	root := os.Getenv("FLEET_BOOT_EVIDENCE")
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return "", errors.New("FLEET_BOOT_EVIDENCE must be a clean absolute path")
	}
	return root, nil
}

// vmBootConfig is what the local VM boot server needs: the artifacts it
// serves, the image they are, and where it records deliveries.
func vmBootConfig() (vmwork.Config, error) {
	if os.Getenv("FLEET_LOCAL_VM") != "disposable-container" {
		return vmwork.Config{}, errors.New("the local VM site requires its disposable container")
	}
	image, err := siteImage()
	if err != nil {
		return vmwork.Config{}, err
	}
	origin, err := redfish.ParseBootOrigin(os.Getenv("FLEET_BOOT_ORIGIN"))
	if err != nil {
		return vmwork.Config{}, err
	}
	boot, err := bootRoot()
	if err != nil {
		return vmwork.Config{}, err
	}
	return vmwork.Config{Artifacts: artifacts, Image: image, Disks: vmDisks, BootRoot: boot, BootOrigin: origin, PXE: true}, nil
}

// vmConfig is the local VM worker's configuration from its environment:
// the boot configuration, the hypervisor, and the site's enrollment.
func vmConfig() (vmwork.Config, fixture.Enrollment, error) {
	config, err := vmBootConfig()
	if err != nil {
		return vmwork.Config{}, nil, err
	}
	accelerator := os.Getenv("FLEET_LOCAL_VM_ACCEL")
	switch accelerator {
	case "":
		accelerator = "kvm"
	case "kvm", "tcg":
	default:
		return vmwork.Config{}, nil, errors.New("FLEET_LOCAL_VM_ACCEL must be kvm or tcg")
	}
	uri := os.Getenv("FLEET_LIBVIRT_URI")
	if !strings.HasPrefix(uri, "qemu:///system?socket="+libvirtSocketDir+"/") {
		return vmwork.Config{}, nil, errors.New("FLEET_LIBVIRT_URI must name the site's libvirt socket")
	}
	// The worker starts no hypervisor itself: the runtime behind the socket
	// does, and it checks its own device. A worker runs only against a
	// runtime that published the same accelerator.
	if err := runtimeAccelerator(libvirtSocketDir, accelerator); err != nil {
		return vmwork.Config{}, nil, err
	}
	var enrollment fixture.Enrollment
	decoder := json.NewDecoder(strings.NewReader(os.Getenv("FLEET_SITE_ENROLLMENT")))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&enrollment); err != nil || len(enrollment) == 0 {
		return vmwork.Config{}, nil, errors.New("FLEET_SITE_ENROLLMENT must enroll the site's Devices")
	}
	config.Accelerator, config.URI = accelerator, uri
	return config, enrollment, nil
}

// runtimeAccelerator checks that the VM runtime sharing dir published
// accelerator.
func runtimeAccelerator(dir, accelerator string) error {
	data, err := os.ReadFile(filepath.Join(dir, "accelerator"))
	if err != nil {
		return errors.New("the site's VM runtime has not published its accelerator")
	}
	if published := strings.TrimSpace(string(data)); published != accelerator {
		return fmt.Errorf("the site's VM runtime runs %s guests, not %s", published, accelerator)
	}
	return nil
}

// redfishBootServer is what the Redfish boot server needs: the artifacts it
// serves, the image they are, the listener firmware reaches, and where it
// records deliveries. It reads no enrollment or credential.
func redfishBootServer(store *site.Store) (redfishwork.BootServer, error) {
	boot, err := bootRoot()
	if err != nil {
		return redfishwork.BootServer{}, err
	}
	origin, err := redfish.ParseBootOrigin(os.Getenv("FLEET_BOOT_ORIGIN"))
	if err != nil {
		return redfishwork.BootServer{}, err
	}
	image, err := siteImage()
	if err != nil {
		return redfishwork.BootServer{}, err
	}
	return redfishwork.BootServer{Store: store, Origin: origin, Artifacts: artifacts, Image: image, BootRoot: boot}, nil
}

// redfishConfig is the Redfish worker's configuration from its environment.
// A Redfish site has no hypervisor fallback.
func redfishConfig(entry *site.MemberEnrollment) (redfishwork.Config, redfish.Enrollment, error) {
	if os.Getenv("FLEET_LIBVIRT_URI") != "" {
		return redfishwork.Config{}, redfish.Enrollment{}, errors.New("a Redfish site refuses a libvirt URI")
	}
	if _, err := os.Stat(libvirtSocketDir); err == nil {
		return redfishwork.Config{}, redfish.Enrollment{}, errors.New("a Redfish site refuses a mounted libvirt socket")
	}
	enrollment, err := redfish.ParseEnrollment([]byte(os.Getenv("FLEET_REDFISH_ENROLLMENT")))
	if memberProfile == "commissioning" {
		if entry == nil || len(enrollment.Targets) != 0 {
			return redfishwork.Config{}, redfish.Enrollment{}, errors.New("commissioning needs owner enrollment and target-free site DHCP configuration")
		}
		enrollment.Targets = []redfish.Target{entry.Target}
	}
	if err != nil {
		return redfishwork.Config{}, redfish.Enrollment{}, err
	}
	console := os.Getenv("FLEET_REDFISH_CONSOLE")
	if memberProfile != "commissioning" && !filepath.IsAbs(console) {
		return redfishwork.Config{}, redfish.Enrollment{}, errors.New("FLEET_REDFISH_CONSOLE must be an absolute path")
	}
	var boot string
	if memberProfile != "commissioning" || os.Getenv("FLEET_BURNIN_METHOD") != "RunningHostSSH" {
		boot, err = bootRoot()
		if err != nil {
			return redfishwork.Config{}, redfish.Enrollment{}, err
		}
	}
	work := redfishwork.Config{ConsoleRoot: console, BootRoot: boot, Synced: enrollment.DHCP == redfish.DHCPSynced, DHCPInstances: enrollment.DHCPInstances, Artifacts: artifacts}
	// The site's trust for the central media service: its certificate in
	// PEM, base64 encoded. A site without it cannot use virtual media.
	if value := os.Getenv("FLEET_MEDIA_CA"); value != "" {
		ca, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return redfishwork.Config{}, redfish.Enrollment{}, errors.New("FLEET_MEDIA_CA must be a base64 PEM certificate")
		}
		work.MediaCA = ca
	}
	// Where the media service sees this site's installed servers report
	// from: IPv4 or IPv6 prefixes, comma separated.
	for _, value := range strings.Split(os.Getenv("FLEET_MEDIA_REPORT_FROM"), ",") {
		if value = strings.TrimSpace(value); value == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(value)
		if err != nil {
			return redfishwork.Config{}, redfish.Enrollment{}, errors.New("FLEET_MEDIA_REPORT_FROM must list address prefixes")
		}
		work.ReportFrom = append(work.ReportFrom, prefix.Masked())
	}
	// How this site's installed servers reach the media service, when not
	// at its recorded endpoint.
	if value := os.Getenv("FLEET_MEDIA_REPORT_ORIGIN"); value != "" {
		origin, err := redfish.ParseEndpoint(value)
		if err != nil || !strings.HasPrefix(origin, "https://") {
			return redfishwork.Config{}, redfish.Enrollment{}, errors.New("FLEET_MEDIA_REPORT_ORIGIN must be https://IP:port")
		}
		work.ReportOrigin = origin
	}
	return work, enrollment, nil
}

// siteRunner is the site runner for this cell's mode. A Redfish worker reads
// each Device's own BMC credential Secret, never a shared credential.
func siteRunner(config *rest.Config, cell *coordination.Cell, store *site.Store) (*site.Runner, error) {
	entry := cell.Enrollment
	runner := &site.Runner{Site: cell.Name, Store: store, Results: site.NewResults(store)}
	if !redfishMode() {
		vm, enrollment, err := vmConfig()
		if err != nil {
			return nil, err
		}
		runner.Access = fixture.Access{Enrollment: enrollment}
		runner.Kinds = map[string]site.Kind{"DeviceInstallation": vmwork.Installation{Config: vm}, "DeviceWipe": vmwork.Wipe{Config: vm}, "DeviceCommissioning": vmwork.Commissioning{Config: vm}}
		return runner, nil
	}
	work, enrollment, err := redfishConfig(entry)
	if err != nil {
		return nil, err
	}
	if memberProfile == "commissioning" {
		target, found := enrollment.Target(entry.Binding.Device)
		if !found || len(enrollment.Targets) != 1 || !strings.HasPrefix(target.Endpoint, "https://") {
			return nil, errors.New("physical commissioning requires one enrolled HTTPS target")
		}
		if method := os.Getenv("FLEET_BURNIN_METHOD"); method != "RunningHostSSH" {
			if method != "" {
				return nil, errors.New("unknown commissioning method")
			}
			work.BurnInReceipt, err = redfishwork.OpenReceiptReader(os.Getenv("FLEET_RECEIPT_ORIGIN"), os.Getenv("FLEET_RECEIPT_PKI"))
			if err != nil {
				return nil, err
			}
		}
	}
	namespace, project := os.Getenv("FLEET_SITE_CREDENTIALS_NAMESPACE"), os.Getenv("FLEET_SITE_PROJECT")
	if entry != nil {
		namespace, project = entry.CredentialNamespace, entry.Binding.Project
	}
	if namespace == "" || project == "" {
		return nil, errors.New("FLEET_SITE_CREDENTIALS_NAMESPACE and FLEET_SITE_PROJECT name the per-Device credential Secrets")
	}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	reader, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		return nil, err
	}
	targets := site.StaticTargets{}
	for _, target := range enrollment.Targets {
		targets[target.Device] = target
	}
	access := site.RedfishAccess{Credentials: site.SecretCredentials{Approved: entry, Reader: reader, Namespace: namespace, Project: project}, Targets: targets}
	if memberProfile == "commissioning" {
		access.CommissioningDevice = entry.Binding.Device
		access.Dial = func(endpoint, username, password, pin string) (*redfish.Client, error) {
			return redfish.NewPinnedClientVia(endpoint, username, password, pin, 30*time.Second, entry.TCPGateway)
		}
	}
	// The site worker's media service identity is its own Secret, read under
	// a grant of its own, never part of a Device's BMC credential.
	if identity := os.Getenv("FLEET_SITE_WORKER_IDENTITY_NAMESPACE"); identity != "" {
		access.MediaIdentity = site.SecretWorkerIdentity{Reader: reader, Namespace: identity}
	}
	runner.Access = access
	if memberProfile == "commissioning" && os.Getenv("FLEET_BURNIN_METHOD") == "RunningHostSSH" {
		host := &redfishwork.RunningHost{Device: entry.Binding.Device, UID: entry.Binding.UID, Endpoint: entry.SSH.Endpoint, HostKey: entry.SSH.HostFingerprint, Signer: func(ctx context.Context) (ssh.Signer, error) {
			return entry.SSHSigner(ctx, reader, func(ctx context.Context) error { return cell.CheckWorkerSSH(ctx, *entry) })
		}, Listen: os.Getenv("FLEET_CALLBACK_LISTEN"), CallbackOrigin: os.Getenv("FLEET_CALLBACK_ORIGIN"), CertFile: os.Getenv("FLEET_CALLBACK_CERT_FILE"), TLSKeyFile: os.Getenv("FLEET_CALLBACK_KEY_FILE"), CAFile: os.Getenv("FLEET_CALLBACK_CA_FILE")}
		httpsBoot, err := httpsBootConfig(os.Getenv)
		if err != nil {
			return nil, err
		}
		if entry.SSH == (site.SSHEnrollment{}) || entry.JournalUID == "" || cell.LaunchAccount == "" || (host.Listen == "" && httpsBoot == nil) {
			return nil, errors.New("running-host configuration must select this member and callback listener")
		}
		runner.Kinds = map[string]site.Kind{"DeviceCommissioning": redfishwork.Commissioning{Config: work, RunningHost: host, HTTPSBoot: httpsBoot}}
		return runner, nil
	}
	// The site serves one boot image, which also burns in.
	image, err := siteImage()
	if err != nil {
		return nil, err
	}
	_, burnIn, _ := strings.Cut(image, "@")
	runner.Kinds = redfishKinds(work, burnIn)
	if memberProfile == "commissioning" {
		runner.Kinds = map[string]site.Kind{"DeviceCommissioning": runner.Kinds["DeviceCommissioning"]}
	}
	return runner, nil
}

// redfishKinds are the workers a Redfish site runs. Power runs only over
// Redfish: the local VM site has no BMC, so it refuses a power operation as
// an unsupported kind with nothing sent.
func redfishKinds(work redfishwork.Config, burnIn string) map[string]site.Kind {
	return map[string]site.Kind{"DeviceInstallation": redfishwork.Installation{Config: work}, "DeviceWipe": redfishwork.Wipe{Config: work},
		"DeviceCommissioning":  redfishwork.Commissioning{Config: work, BurnInDigest: burnIn},
		"DevicePowerOperation": powerwork.Power{}}
}

// boot serves network boots, the DHCP reservation feed, or probes that
// every closed admission is denied.
func boot(command, origin, extraMAC, syncToken, tlsCert, tlsKey, deliveryFile string) error {
	store, err := openStore()
	if err != nil {
		return err
	}
	if command == "boot-denials" {
		// The probe needs only the store's admissions and the listener it
		// probes, given explicitly; it reads no boot server configuration.
		origin, err := redfish.ParseBootOrigin(origin)
		if err != nil {
			return err
		}
		var summary string
		if redfishMode() {
			var extra []string
			if extraMAC != "" {
				extra = append(extra, extraMAC)
			}
			summary, err = redfishwork.BootServer{Store: store}.CheckClosedBoot(origin, extra)
		} else {
			summary, err = vmwork.Config{}.CheckClosedBoot(store, origin)
		}
		if err != nil {
			return err
		}
		fmt.Println(summary)
		return nil
	}
	if redfishMode() && command == "dhcp-feed" {
		// Reservations come from the admitted operations in the store, and
		// reports go beside the boot evidence. The feed serves no boot
		// artifacts, so it needs no boot origin or installer image. It reads
		// the workers' enrollment for one thing: the expected DHCP instances,
		// the only ones it serves and takes reports from.
		root, err := bootRoot()
		if err != nil {
			return err
		}
		declaration, err := os.ReadFile(deliveryFile)
		if err != nil {
			return fmt.Errorf("the site enrollment's delivery declaration: %w", err)
		}
		enrollment, err := feedEnrollment([]byte(os.Getenv("FLEET_REDFISH_ENROLLMENT")), declaration)
		if err != nil {
			return err
		}
		token, err := os.ReadFile(syncToken)
		if err != nil {
			return fmt.Errorf("DHCP synchronizer token: %w", err)
		}
		return redfishwork.BootServer{Store: store, BootRoot: root, DHCPInstances: enrollment.DHCPInstances}.ServeDHCP(strings.TrimSpace(string(token)), tlsCert, tlsKey)
	}
	if redfishMode() {
		server, err := redfishBootServer(store)
		if err != nil {
			return err
		}
		return serveBoot(server.Handler(), vmwork.DefaultBootWindow*2)
	}
	if command == "dhcp-feed" {
		return errors.New("the DHCP reservation feed serves only a Redfish site")
	}
	vm, err := vmBootConfig()
	if err != nil {
		return err
	}
	// Emulated firmware takes minutes to fetch the installer.
	return serveBoot(vm.BootHandler(store), vmwork.DefaultBootWindow)
}

// feedEnrollment is the enrollment the DHCP reservation feed serves. Only a
// site whose enrollment has synced DHCP and declares network boot has a
// feed. The defaults, static DHCP and no declaration, leave DHCP to the site
// and start no feed, and a site that declares only virtual media never
// network-boots, so it starts none either.
func feedEnrollment(raw, declaration []byte) (redfish.Enrollment, error) {
	enrollment, err := redfish.ParseEnrollment(raw)
	if err != nil {
		return redfish.Enrollment{}, err
	}
	if enrollment.DHCP != redfish.DHCPSynced {
		return redfish.Enrollment{}, errors.New("the DHCP reservation feed serves only a site whose enrollment has synced DHCP")
	}
	offered, err := custody.ParseOffered(declaration)
	if err != nil {
		return redfish.Enrollment{}, fmt.Errorf("the site enrollment's delivery declaration: %w", err)
	}
	if !custody.NetworkBootOffered(offered) {
		return redfish.Enrollment{}, errors.New("the DHCP reservation feed serves only a site whose enrollment declares network boot")
	}
	return enrollment, nil
}

// mediaStale probes the site store for a delayed worker: below the Device's
// stored fence it can neither open a media window nor journal a media step.
// Both attempts are refused, so the probe writes nothing.
func mediaStale(device string) error {
	store, err := openStore()
	if err != nil {
		return err
	}
	fence, _, err := store.Peek(device)
	if err != nil {
		return err
	}
	if fence < 2 {
		return fmt.Errorf("media-stale: the Device has no fence above the first")
	}
	stale := fence - 1
	if err := store.PutRecord(device, stale, "media", "stale-probe", map[string]any{"operation": "stale-probe", "fence": stale}); !errors.Is(err, site.ErrStaleFence) {
		return fmt.Errorf("media-stale: a media window at fence %d was not refused: %v", stale, err)
	}
	if _, _, err := store.IntendWithPayload(device, stale, "stale-probe", "media-insert-boot", nil); !errors.Is(err, site.ErrStaleFence) {
		return fmt.Errorf("media-stale: a media step at fence %d was not refused: %v", stale, err)
	}
	fmt.Printf("PASS at stored fence %d, a worker at fence %d was refused a media window and the media-insert-boot step\n", fence, stale)
	return nil
}

// httpsBootConfig is the member's HTTPS boot diagnostic endpoint, or nil when
// FLEET_HTTPS_BOOT_URL is unset. Every value is public except the evidence
// token, which stays in its file and is read per request.
func httpsBootConfig(getenv func(string) string) (*redfishwork.HTTPSBoot, error) {
	raw := getenv("FLEET_HTTPS_BOOT_URL")
	if raw == "" {
		return nil, nil
	}
	bootURL, err := httpsboot.ParseBootURL(raw)
	if err != nil {
		return nil, err
	}
	digest := getenv("FLEET_HTTPS_BOOT_LOADER_DIGEST")
	if len(digest) != len("sha256:")+64 || !strings.HasPrefix(digest, "sha256:") || strings.Trim(digest[len("sha256:"):], "0123456789abcdef") != "" {
		return nil, errors.New("FLEET_HTTPS_BOOT_LOADER_DIGEST must be sha256:<64 lowercase hex>")
	}
	root, err := os.ReadFile(getenv("FLEET_HTTPS_BOOT_ROOT_FILE"))
	if err != nil {
		return nil, errors.New("FLEET_HTTPS_BOOT_ROOT_FILE must name the loader's PEM root")
	}
	fingerprint, err := httpsboot.RootFingerprint(root)
	if err != nil {
		return nil, err
	}
	source, err := netip.ParseAddr(getenv("FLEET_HTTPS_BOOT_SOURCE"))
	if err != nil || !source.Is4() {
		return nil, errors.New("FLEET_HTTPS_BOOT_SOURCE must be the Device's IPv4 boot address")
	}
	trust := redfishwork.FirmwareTrust(getenv("FLEET_HTTPS_BOOT_TRUST"))
	if trust != redfishwork.TrustEnrolled && trust != redfishwork.TrustUnenrolledControl {
		return nil, errors.New("FLEET_HTTPS_BOOT_TRUST must be Enrolled or UnenrolledControl")
	}
	evidence, err := httpsboot.NewEvidenceClient(getenv("FLEET_HTTPS_BOOT_EVIDENCE_ORIGIN"), bootURL.Addr, root, getenv("FLEET_HTTPS_BOOT_EVIDENCE_TOKEN_FILE"), 15*time.Second)
	if err != nil {
		return nil, err
	}
	return &redfishwork.HTTPSBoot{BootURL: bootURL, LoaderDigest: digest, RootSHA256: fingerprint, Trust: trust, Source: source, Evidence: evidence}, nil
}
