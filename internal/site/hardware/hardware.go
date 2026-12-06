// Package hardware is a site of real servers: BMC credentials the operator
// mounts as files, an optional static enrollment of servers' BMC and SSH
// addresses with the site's SSH key, and the runner that commissions each
// enrolled running host. A server absent from the enrollment is installed
// and powered on the target its admitted snapshot names. A cell reaches the
// site over its handoffs.
package hardware

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
	"k8s.io/apimachinery/pkg/util/validation"

	"go.datum.net/fleet/internal/bmcdiscovery"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/redfishwork"
)

const maxSecretFileBytes = 16 << 10

// Config is the site's enrollment: the servers it commissions and how it
// reaches them. It holds no credential. A site that only installs and powers
// servers needs none.
type Config struct {
	// Site is this site's name, as the coordinator's routing names it.
	Site string `json:"site"`
	// Devices is keyed by "<namespace>/<name>" in the provider project.
	Devices map[string]server `json:"devices"`
	// Proxy, when set, opens the connection to every BMC that has no
	// gateway of its own. It is the site's, never one Device's.
	Proxy redfish.Dial `json:"-"`
}

// snapshotKinds are the kinds the site runs for a Device with no enrolled
// BMC, on the target its admitted snapshot names.
var snapshotKinds = []string{"DeviceInstallation", "DevicePowerOperation"}

type server struct {
	// BMC is the enrolled Redfish target. Absent, the target is the one
	// the admitted snapshot names.
	BMC bmc `json:"bmc,omitzero"`
	// SSH is the running host the site commissions. Absent, the site does
	// not commission the server.
	SSH sshHost `json:"ssh,omitzero"`
	// HTTPSInstall opts the server into staff OS installs over a one-time
	// UEFI HTTPS boot. Absent, the site never installs it.
	HTTPSInstall *httpsInstall `json:"httpsInstall,omitempty"`
}

// httpsInstall is the server's address as the central boot endpoint sees
// its firmware, its installer and its installed OS. The endpoint serves the
// install window to that address only and takes the first-boot report from
// it only.
type httpsInstall struct {
	Source string `json:"source"`
}

func (h httpsInstall) source() (netip.Addr, error) {
	address, err := netip.ParseAddr(h.Source)
	if err != nil || !address.Is4() || address.String() != h.Source || address.IsUnspecified() || address.IsLoopback() || address.IsMulticast() {
		return netip.Addr{}, errors.New("an httpsInstall source is one IPv4 address")
	}
	return address, nil
}

type bmc struct {
	Endpoint   string `json:"endpoint"`
	SystemID   string `json:"systemID"`
	SystemUUID string `json:"systemUUID"`
	// Gateway is the host:port of a TCP forwarder to this BMC, for a site
	// with no route of its own to the BMC network. It carries bytes only:
	// TLS runs end to end with the BMC at Endpoint, so the site still
	// accepts nothing but the approved key. Unset, the site connects to
	// Endpoint itself.
	Gateway string `json:"gateway,omitempty"`
}

// sshHost is a host's SSH address and the fingerprint of the one host key
// the site accepts from it.
type sshHost struct {
	Endpoint string `json:"endpoint"`
	HostKey  string `json:"hostKey"`
}

func (h sshHost) validate() error {
	host, port, err := net.SplitHostPort(h.Endpoint)
	if number, portErr := strconv.ParseUint(port, 10, 16); err != nil || host == "" || portErr != nil || number == 0 {
		return errors.New("an SSH endpoint is host:port")
	}
	raw, ok := strings.CutPrefix(h.HostKey, "SHA256:")
	if digest, err := base64.RawStdEncoding.Strict().DecodeString(raw); !ok || err != nil || len(digest) != sha256.Size {
		return errors.New("an SSH host key is a SHA256 fingerprint")
	}
	return nil
}

// NoEnrollment is the enrollment of a site with no enrollment file: it
// enrolls no Device.
func NoEnrollment(site string) *Config { return &Config{Site: site} }

// CommissionsHosts reports whether the enrollment has a running host, which
// the site reaches with its SSH key.
func (config *Config) CommissionsHosts() bool {
	for _, entry := range config.Devices {
		if entry.SSH != (sshHost{}) {
			return true
		}
	}
	return false
}

// ReadConfig reads and checks the enrollment file. An enrollment may hold no
// Device.
func ReadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var config Config
	if err := decoder.Decode(&config); err != nil {
		return nil, err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("the enrollment is one JSON object")
	}
	if len(validation.IsDNS1123Label(config.Site)) != 0 {
		return nil, errors.New("the site needs a DNS label name")
	}
	seen := map[string]bool{}
	// A gateway forwards to one BMC, and one BMC is reached one way:
	// fronts is each gateway's BMC endpoint, routes each endpoint's gateway.
	fronts, routes := map[string]string{}, map[string]string{}
	for device, entry := range config.Devices {
		namespace, name, ok := strings.Cut(device, "/")
		if !ok || len(validation.IsDNS1123Label(namespace)) != 0 || len(validation.IsDNS1123Subdomain(name)) != 0 {
			return nil, fmt.Errorf("%s is not a namespace/name Device", device)
		}
		// An enrolled Device's credential files may be named for its name
		// alone, so enrolled names are distinct across namespaces.
		keys := []string{"n" + name}
		if entry.SSH != (sshHost{}) {
			if err := entry.SSH.validate(); err != nil {
				return nil, fmt.Errorf("%s: %w", device, err)
			}
			if entry.BMC == (bmc{}) {
				return nil, fmt.Errorf("%s: a commissioned host needs its enrolled BMC", device)
			}
			keys = append(keys, "s"+entry.SSH.Endpoint)
		}
		if entry.BMC != (bmc{}) {
			// The endpoint is compared with the admitted snapshot, so it is
			// kept in the one form discovery records.
			endpoint, err := redfish.ParseEndpoint(entry.BMC.Endpoint)
			system, uuidErr := uuid.Parse(entry.BMC.SystemUUID)
			if err != nil || endpoint != entry.BMC.Endpoint || !strings.HasPrefix(endpoint, "https://") || entry.BMC.SystemID == "" || uuidErr != nil || system == uuid.Nil || system.String() != entry.BMC.SystemUUID {
				return nil, fmt.Errorf("%s: the BMC needs a canonical https endpoint, a System ID and a lowercase system UUID", device)
			}
			if gateway := entry.BMC.Gateway; gateway != "" {
				if err := redfish.ValidateTCPGateway(gateway); err != nil {
					return nil, fmt.Errorf("%s: a BMC gateway is host:port", device)
				}
				if other, taken := fronts[gateway]; taken && other != endpoint {
					return nil, fmt.Errorf("%s: a BMC gateway forwards to one BMC", device)
				}
				fronts[gateway] = endpoint
			}
			if route, known := routes[endpoint]; known && route != entry.BMC.Gateway {
				return nil, fmt.Errorf("%s: one BMC is reached through one gateway", device)
			}
			routes[endpoint] = entry.BMC.Gateway
			// A Redfish System ID is unique only within its BMC.
			keys = append(keys, "b"+endpoint+" "+entry.BMC.SystemID, "u"+entry.BMC.SystemUUID)
		}
		if entry.HTTPSInstall != nil {
			source, err := entry.HTTPSInstall.source()
			if err != nil {
				return nil, fmt.Errorf("%s: %w", device, err)
			}
			// The endpoint keeps one window per source, so two servers
			// never share one.
			if seen["i"+source.String()] {
				return nil, fmt.Errorf("%s: two servers share an httpsInstall source", device)
			}
			seen["i"+source.String()] = true
		}
		for _, key := range keys {
			if seen[key] {
				return nil, fmt.Errorf("%s: a server is enrolled twice", device)
			}
			seen[key] = true
		}
	}
	return &config, nil
}

// HTTPSInstallSources is each Device the enrollment opts into staff OS
// installs over HTTPS boot, with its source address.
func (config *Config) HTTPSInstallSources() map[string]netip.Addr {
	sources := map[string]netip.Addr{}
	for device, entry := range config.Devices {
		if entry.HTTPSInstall == nil {
			continue
		}
		if source, err := entry.HTTPSInstall.source(); err == nil {
			sources[device] = source
		}
	}
	return sources
}

// Runner builds the site runner: Redfish access to each enrolled BMC, and to
// the BMC an admitted snapshot names for a Device with none enrolled, and a
// running-host commissioning worker bound to each enrolled host.
func (config *Config) Runner(store *site.Store, results *site.Results, credentialDir, keyPath string) *site.Runner {
	signer := func(context.Context) (ssh.Signer, error) { return readSigner(keyPath) }
	targets, hosts, gateways := site.StaticTargets{}, hostKinds{}, map[string]string{}
	for device, entry := range config.Devices {
		if entry.BMC == (bmc{}) {
			continue
		}
		targets[device] = redfish.Target{Device: device, Endpoint: entry.BMC.Endpoint, SystemID: entry.BMC.SystemID, SystemUUID: entry.BMC.SystemUUID}
		gateways[entry.BMC.Endpoint] = entry.BMC.Gateway
		if entry.SSH == (sshHost{}) {
			continue
		}
		hosts[device] = redfishwork.Commissioning{RunningHost: &redfishwork.RunningHost{
			Device: device, SystemUUID: entry.BMC.SystemUUID, Endpoint: entry.SSH.Endpoint, HostKey: entry.SSH.HostKey, Signer: signer,
		}}
	}
	access := site.RedfishAccess{Credentials: fileCredentials{Dir: credentialDir}, Targets: targets, SnapshotKinds: snapshotKinds}
	// A BMC with a gateway is dialed there and nowhere else. One without is
	// dialed through the site's proxy, or at its own endpoint when the site
	// has none. The pin decides on every route.
	access.Dial = func(endpoint, username, password, pin string) (*redfish.Client, error) {
		if gateway := gateways[endpoint]; gateway != "" || config.Proxy == nil {
			return redfish.NewPinnedClientVia(endpoint, username, password, pin, 30*time.Second, gateway)
		}
		return redfish.NewPinnedClientDial(endpoint, username, password, pin, 30*time.Second, config.Proxy)
	}
	return &site.Runner{Site: config.Site, Store: store, Results: results, Access: access, Kinds: map[string]site.Kind{"DeviceCommissioning": hosts}, Payloads: site.StorePayloads{Store: store}}
}

// hostKinds runs each Device's commissioning with the worker bound to that
// Device's enrolled host.
type hostKinds map[string]redfishwork.Commissioning

var _ site.Kind = hostKinds{}

func (k hostKinds) Check(ctx context.Context, work *site.Work) *custody.Refusal {
	worker, ok := k[work.Device]
	if !ok {
		return &custody.Refusal{Reason: site.ReasonNotEnrolled, Message: "this site does not serve the Device"}
	}
	return worker.Check(ctx, work)
}

func (k hostKinds) Run(ctx context.Context, work *site.Work) (any, error) {
	worker, ok := k[work.Device]
	if !ok {
		return nil, &custody.Refusal{Reason: site.ReasonNotEnrolled, Message: "this site does not serve the Device"}
	}
	return worker.Run(ctx, work)
}

// fileCredentials reads each Device's BMC credential from three files:
// "<prefix>.username", "<prefix>.password" and "<prefix>.tlsPublicKeySHA256",
// the key an operator approved. The prefix is "<namespace>_<name>", which
// names one Device, or else "<name>", which two Devices of one name in
// different namespaces would share. They are read on every use, so a mounted
// Secret's rotation needs no restart.
type fileCredentials struct{ Dir string }

func (c fileCredentials) Lookup(_ context.Context, device string) (bmcdiscovery.Credential, bool, error) {
	namespace, name, ok := strings.Cut(device, "/")
	if !ok || len(validation.IsDNS1123Label(namespace)) != 0 || len(validation.IsDNS1123Subdomain(name)) != 0 {
		return bmcdiscovery.Credential{}, false, errors.New("a Device is namespace/name")
	}
	// An underscore is in no Device name, so the namespaced prefix is never
	// another Device's name. Any namespaced file makes it the Device's
	// entry: an incomplete one is not completed from the shared name.
	credential, present, err := c.read(namespace + "_" + name)
	if present == 0 && err == nil {
		credential, present, err = c.read(name)
	}
	return credential, present == len(credentialKeys) && err == nil, err
}

var credentialKeys = []string{"username", "password", "tlsPublicKeySHA256"}

// read reads the credential files with one prefix and counts those that
// exist.
func (c fileCredentials) read(prefix string) (bmcdiscovery.Credential, int, error) {
	var values [3]string
	present := 0
	sum := sha256.New()
	for index, key := range credentialKeys {
		value, err := readSecret(filepath.Join(c.Dir, prefix+"."+key))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		present++
		if err != nil {
			return bmcdiscovery.Credential{}, present, err
		}
		values[index] = value
		fmt.Fprintf(sum, "%d:%s", len(value), value)
	}
	if present != len(credentialKeys) {
		return bmcdiscovery.Credential{}, present, nil
	}
	pin, err := redfish.ParsePin(values[2])
	if err != nil {
		return bmcdiscovery.Credential{}, present, err
	}
	return bmcdiscovery.Credential{Username: values[0], Password: values[1], Pin: pin, Version: hex.EncodeToString(sum.Sum(nil))}, present, nil
}

// readSecret reads one bounded, single-line secret file.
func readSecret(path string) (string, error) {
	data, err := readBounded(path)
	if err != nil {
		return "", err
	}
	value := strings.TrimSpace(string(data))
	if value == "" || strings.ContainsFunc(value, unicode.IsControl) {
		return "", errors.New("a secret file holds one nonempty line")
	}
	return value, nil
}

func readSigner(path string) (ssh.Signer, error) {
	data, err := readBounded(path)
	if err != nil {
		return nil, err
	}
	return ssh.ParsePrivateKey(data)
}

func readBounded(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("a secret path must be a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxSecretFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSecretFileBytes {
		return nil, errors.New("a secret file is too large")
	}
	return data, nil
}
