// Package hardware is a site of real servers. It holds no per-Device
// configuration: every server is reached on the target its admitted snapshot
// names, with the BMC credential the operator mounts as files. A cell
// reaches the site over its handoffs.
package hardware

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"k8s.io/apimachinery/pkg/util/validation"

	"go.datum.net/fleet/internal/bmcdiscovery"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
)

const maxSecretFileBytes = 16 << 10

// Runner builds the runner of the site named name. It runs no kind until
// the caller registers one, and each kind it runs takes its Redfish target
// from the admitted snapshot. proxy, when set, opens the connection to
// every BMC; it is the site's, never one Device's. The pin decides on
// either route. networks are the management networks the site's BMCs live
// in: the site refuses a snapshot endpoint outside them, and with none it
// refuses every assignment.
func Runner(name string, store *site.Store, results *site.Results, credentialDir string, proxy redfish.Dial, networks []netip.Prefix) *site.Runner {
	access := site.RedfishAccess{Credentials: &fileCredentials{Dir: credentialDir}, Snapshot: func(site.Assignment) bool { return true }, Networks: networks, RequireNetworks: true}
	access.Dial = func(endpoint, username, password, pin string) (*redfish.Client, error) {
		return redfish.NewPinnedClientDial(endpoint, username, password, pin, 30*time.Second, proxy)
	}
	return &site.Runner{Site: name, Store: store, Results: results, Access: access, Kinds: map[string]site.Kind{}, Payloads: site.StorePayloads{Store: store}}
}

// fileCredentials reads each Device's BMC credential from three files:
// "<prefix>.username", "<prefix>.password" and "<prefix>.tlsPublicKeySHA256",
// the key an operator approved. The prefix is "<namespace>_<name>", which
// names one Device, or else "<name>", which two Devices of one name in
// different namespaces would share. They are read on every use, so a mounted
// Secret's rotation needs no restart. The name-only prefix is deprecated: its
// use is logged, so an operator can move the files before it is removed.
type fileCredentials struct {
	Dir string
	// Logger gets the deprecation warnings; nil is slog.Default().
	Logger *slog.Logger
	// warned holds each Device already warned about. One operation reads the
	// credential many times.
	warned sync.Map
}

func (c *fileCredentials) Lookup(_ context.Context, device string) (bmcdiscovery.Credential, bool, error) {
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
		if present == len(credentialKeys) && err == nil {
			c.warnNameOnly(device, namespace+"_"+name)
		}
	}
	return credential, present == len(credentialKeys) && err == nil, err
}

// warnNameOnly logs, once per Device, that its credential came from files
// named for the name alone. It logs the prefix they need and no value.
func (c *fileCredentials) warnNameOnly(device, prefix string) {
	if _, warned := c.warned.LoadOrStore(device, true); warned {
		return
	}
	logger := c.Logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Warn("BMC credential files are named without the Device's namespace; a later release does not read them", "device", device, "neededPrefix", prefix)
}

var credentialKeys = []string{"username", "password", "tlsPublicKeySHA256"}

// read reads the credential files with one prefix and counts those that
// exist.
func (c *fileCredentials) read(prefix string) (bmcdiscovery.Credential, int, error) {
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
