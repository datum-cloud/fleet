// Package runtimeproofv2 implements the experimental v3 boot identity contract.
// It is not connected to production custody or RuntimeAdapter.Prepare.
package runtimeproofv2

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"sort"
	"strings"

	"go.datum.net/fleet/internal/diskpreparation"
	"go.datum.net/fleet/internal/hostnetwork"
	"go.datum.net/fleet/internal/networkd"
	"golang.org/x/crypto/ssh"
)

const RendererVersion = networkd.Version

var noncePattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

type Config struct {
	DiskPreparation         *diskpreparation.Plan `json:"diskPreparation,omitempty"`
	EvidenceProfile         string                `json:"evidenceProfile"`
	Schema                  string                `json:"schema"`
	InstallationIncarnation string                `json:"installationIncarnation"`
	ImageDigest             string                `json:"imageDigest"`
	Disk                    string                `json:"disk"`
	Firmware                string                `json:"firmware"`
	BootPermanentMAC        string                `json:"bootPermanentMAC"`
	NetworkDigest           string                `json:"networkDigest"`
	Network                 hostnetwork.Resolved  `json:"network"`
	RendererVersion         string                `json:"rendererVersion"`
	RenderedFiles           map[string]string     `json:"renderedFiles"`
	ManagementPublicKeys    []string              `json:"managementPublicKeys"`
	ProofPublicKey          string                `json:"proofPublicKey"`
}

func publicKey(s string) bool {
	k, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(s))
	return err == nil && k.Type() == ssh.KeyAlgoED25519 && len(options) == 0 && len(bytes.TrimSpace(rest)) == 0 && s == strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k)))
}

// Canonical uses RFC8785 for this bounded JSON domain: ASCII field names,
// integers, strings, arrays. No floats or arbitrary numeric values are allowed.
// Array ordering is retained; builders must use the compiler's deterministic order.
func Canonical(value any) ([]byte, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var generic any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err = decoder.Decode(&generic); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err = encoder.Encode(generic); err != nil {
		return nil, err
	}
	raw = bytes.TrimSuffix(out.Bytes(), []byte("\n"))
	raw = bytes.ReplaceAll(raw, []byte(`\u2028`), []byte("\u2028"))
	raw = bytes.ReplaceAll(raw, []byte(`\u2029`), []byte("\u2029"))
	return raw, nil
}

func (c Config) Canonical() ([]byte, error) {
	if err := c.DiskPreparation.Validate(c.Disk); err != nil {
		return nil, err
	}
	if c.Schema != ConfigSchema || c.EvidenceProfile != EvidenceProfile || c.RendererVersion != RendererVersion || !digestPattern.MatchString(c.NetworkDigest) || !digestPattern.MatchString(c.ImageDigest) || !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`).MatchString(c.InstallationIncarnation) || !regexp.MustCompile(`^/dev/disk/by-id/[A-Za-z0-9_.:+-]+$`).MatchString(c.Disk) || partitionPattern.MatchString(c.Disk) || c.Firmware != "uefi" || !publicKey(c.ProofPublicKey) || len(c.ManagementPublicKeys) == 0 || len(c.ManagementPublicKeys) > 32 || !sort.StringsAreSorted(c.ManagementPublicKeys) {
		return nil, errors.New("invalid static installer configuration")
	}
	seen := map[string]bool{c.ProofPublicKey: true}
	for _, key := range c.ManagementPublicKeys {
		if !publicKey(key) || seen[key] {
			return nil, errors.New("management and proof keys must be distinct bare Ed25519 keys")
		}
		seen[key] = true
	}
	if c.Network.SchemaVersion != hostnetwork.SchemaVersion || len(c.Network.PhysicalLinks) == 0 || len(c.Network.Bindings) == 0 {
		return nil, errors.New("compiled network required")
	}
	boot := false
	for _, p := range c.Network.PhysicalLinks {
		boot = boot || p.PermanentMAC == c.BootPermanentMAC
	}
	files, err := networkd.Digests(c.Network)
	if err != nil {
		return nil, err
	}
	if !boot || len(files) != len(c.RenderedFiles) {
		return nil, errors.New("boot identity or rendered files mismatch")
	}
	for name, digest := range files {
		if c.RenderedFiles[name] != digest {
			return nil, errors.New("rendered file hash differs from pinned renderer")
		}
	}
	raw, err := Canonical(c)
	if len(raw) > MaxBytes {
		return nil, errors.New("config exceeds bound")
	}
	return raw, err
}

func (c Config) Validate(expected Expected) error {
	if err := expected.Validate(); err != nil {
		return err
	}
	raw, err := c.Canonical()
	if err != nil {
		return err
	}
	if PreparationEvidenceDigest(c.DiskPreparation.Completions()) != expected.PreparationEvidenceDigest {
		return errors.New("preparation evidence expectation differs from config")
	}
	if Hash(raw) != expected.ConfigDigest || c.InstallationIncarnation != expected.InstallationIncarnation || c.ImageDigest != expected.ImageDigest || c.Disk != expected.Disk || c.Firmware != expected.Firmware || c.BootPermanentMAC != expected.BootPermanentMAC {
		return errors.New("static config differs from admitted identity")
	}
	return nil
}

// CompileConfig retains the compiler output and its provenance digest. File
// hashes are derived by the pinned Go renderer; the installer independently
// regenerates and checks every hash before allowing any disk effects.
func CompileConfig(input hostnetwork.Input, c Config) (Config, error) {
	retained, err := hostnetwork.Compile(input)
	if err != nil {
		return Config{}, err
	}
	_, digest, err := hostnetwork.Canonical(retained)
	if err != nil {
		return Config{}, err
	}
	c.Schema = ConfigSchema
	c.Network = retained.Configuration
	c.NetworkDigest = digest
	c.RendererVersion = RendererVersion
	c.RenderedFiles, err = networkd.Digests(c.Network)
	if err != nil {
		return Config{}, err
	}
	c.ManagementPublicKeys = append([]string(nil), c.ManagementPublicKeys...)
	sort.Strings(c.ManagementPublicKeys)
	_, err = c.Canonical()
	return c, err
}

func NewNonce() (string, error) {
	raw := make([]byte, 32)
	_, err := rand.Read(raw)
	return hex.EncodeToString(raw), err
}

func uniqueJSON(raw []byte) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var walk func() error
	walk = func() error {
		t, e := d.Token()
		if e != nil {
			return e
		}
		if delim, ok := t.(json.Delim); ok {
			switch delim {
			case '{':
				seen := map[string]bool{}
				for d.More() {
					k, e := d.Token()
					if e != nil {
						return e
					}
					s, ok := k.(string)
					if !ok || seen[s] {
						return errors.New("duplicate JSON field")
					}
					seen[s] = true
					if e = walk(); e != nil {
						return e
					}
				}
			case '[':
				for d.More() {
					if e = walk(); e != nil {
						return e
					}
				}
			default:
				return errors.New("invalid JSON")
			}
			_, e = d.Token()
			return e
		}
		return nil
	}
	if err := walk(); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("trailing JSON")
	}
	return nil
}
