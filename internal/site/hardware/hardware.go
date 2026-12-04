// Package hardware is a site of real servers: a static enrollment of each
// server's BMC and SSH address, BMC credentials and an SSH key the operator
// mounts as files, and the runner that commissions each enrolled running
// host. The hardware site reaches it over the site API and a cell over its
// handoffs.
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
// reaches them. It holds no credential.
type Config struct {
	// Site is this site's name, as the coordinator's routing names it.
	Site string `json:"site"`
	// Relay is the SSH host the site's BMC connections leave from, for a
	// site with no route of its own to the BMC network. It must not be a
	// server this site commissions: a commissioning ends by powering its
	// server off and then reads the BMC once more. A site with a relay
	// enrolls no BMC gateway.
	Relay *sshHost `json:"relay,omitempty"`
	// Devices is keyed by "<namespace>/<name>" in the provider project.
	Devices map[string]server `json:"devices"`
}

type server struct {
	BMC bmc     `json:"bmc"`
	SSH sshHost `json:"ssh"`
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

// ReadConfig reads and checks the enrollment file.
func ReadConfig(path string) (*Config, error) {
	if path == "" {
		return nil, errors.New("an enrollment file is required")
	}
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
	if config.Relay != nil {
		if err := config.Relay.validate(); err != nil {
			return nil, fmt.Errorf("relay: %w", err)
		}
	}
	if len(config.Devices) == 0 {
		return nil, errors.New("the site enrolls no Device")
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
		if err := entry.SSH.validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", device, err)
		}
		if config.Relay != nil && config.Relay.Endpoint == entry.SSH.Endpoint {
			return nil, fmt.Errorf("%s: the relay must not be a server this site commissions", device)
		}
		// The endpoint is compared with the admitted snapshot, so it is kept
		// in the one form discovery records.
		endpoint, err := redfish.ParseEndpoint(entry.BMC.Endpoint)
		system, uuidErr := uuid.Parse(entry.BMC.SystemUUID)
		if err != nil || endpoint != entry.BMC.Endpoint || !strings.HasPrefix(endpoint, "https://") || entry.BMC.SystemID == "" || uuidErr != nil || system == uuid.Nil || system.String() != entry.BMC.SystemUUID {
			return nil, fmt.Errorf("%s: the BMC needs a canonical https endpoint, a System ID and a lowercase system UUID", device)
		}
		if gateway := entry.BMC.Gateway; gateway != "" {
			if config.Relay != nil {
				return nil, fmt.Errorf("%s: a site with a relay enrolls no BMC gateway", device)
			}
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
		// Credential files are named for the Device name alone.
		for _, key := range []string{"b" + endpoint + " " + entry.BMC.SystemID, "u" + entry.BMC.SystemUUID, "s" + entry.SSH.Endpoint, "n" + name} {
			if seen[key] {
				return nil, fmt.Errorf("%s: a server is enrolled twice", device)
			}
			seen[key] = true
		}
	}
	return &config, nil
}

// Runner builds the site runner: Redfish access to each enrolled BMC and a
// running-host commissioning worker bound to each enrolled server.
func (config *Config) Runner(store *site.Store, results *site.Results, credentialDir, keyPath string) *site.Runner {
	signer := func(context.Context) (ssh.Signer, error) { return readSigner(keyPath) }
	targets, hosts, gateways := site.StaticTargets{}, hostKinds{}, map[string]string{}
	for device, entry := range config.Devices {
		targets[device] = redfish.Target{Device: device, Endpoint: entry.BMC.Endpoint, SystemID: entry.BMC.SystemID, SystemUUID: entry.BMC.SystemUUID}
		gateways[entry.BMC.Endpoint] = entry.BMC.Gateway
		hosts[device] = redfishwork.Commissioning{RunningHost: &redfishwork.RunningHost{
			Device: device, SystemUUID: entry.BMC.SystemUUID, Endpoint: entry.SSH.Endpoint, HostKey: entry.SSH.HostKey, Signer: signer,
		}}
	}
	access := site.RedfishAccess{Credentials: fileCredentials{Dir: credentialDir}, Targets: targets}
	// A BMC with a gateway is dialed there and nowhere else; one without is
	// dialed at its own endpoint.
	access.Dial = func(endpoint, username, password, pin string) (*redfish.Client, error) {
		return redfish.NewPinnedClientVia(endpoint, username, password, pin, 30*time.Second, gateways[endpoint])
	}
	if relay := config.Relay; relay != nil {
		via := &site.SSHRelay{Endpoint: relay.Endpoint, HostKey: relay.HostKey, User: "root", Signer: signer}
		access.Dial = func(endpoint, username, password, pin string) (*redfish.Client, error) {
			return redfish.NewPinnedClientDial(endpoint, username, password, pin, 30*time.Second, via.Dial)
		}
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

// fileCredentials reads each Device's BMC credential from three files named
// for the Device: "<name>.username", "<name>.password" and
// "<name>.tlsPublicKeySHA256", the key an operator approved. They are read
// on every use, so a mounted Secret's rotation needs no restart.
type fileCredentials struct{ Dir string }

func (c fileCredentials) Lookup(_ context.Context, device string) (bmcdiscovery.Credential, bool, error) {
	_, name, ok := strings.Cut(device, "/")
	if !ok || len(validation.IsDNS1123Subdomain(name)) != 0 {
		return bmcdiscovery.Credential{}, false, errors.New("a Device is namespace/name")
	}
	var values [3]string
	sum := sha256.New()
	for index, key := range []string{"username", "password", "tlsPublicKeySHA256"} {
		value, err := ReadSecret(filepath.Join(c.Dir, name+"."+key))
		if errors.Is(err, os.ErrNotExist) {
			return bmcdiscovery.Credential{}, false, nil
		}
		if err != nil {
			return bmcdiscovery.Credential{}, false, err
		}
		values[index] = value
		fmt.Fprintf(sum, "%d:%s", len(value), value)
	}
	pin, err := redfish.ParsePin(values[2])
	if err != nil {
		return bmcdiscovery.Credential{}, false, err
	}
	return bmcdiscovery.Credential{Username: values[0], Password: values[1], Pin: pin, Version: hex.EncodeToString(sum.Sum(nil))}, true, nil
}

// ReadSecret reads one bounded, single-line secret file.
func ReadSecret(path string) (string, error) {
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
