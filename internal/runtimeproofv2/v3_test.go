package runtimeproofv2

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestV3RejectsOldConfigAndUnpinnedProfile(t *testing.T) {
	for name, mutate := range map[string]func(*Config){
		"v2":              func(config *Config) { config.Schema = "fleet-runtime-config/v2" },
		"missing profile": func(config *Config) { config.EvidenceProfile = "" },
		"other profile":   func(config *Config) { config.EvidenceProfile += "-other" },
		"bios":            func(config *Config) { config.Firmware = "bios" },
	} {
		t.Run(name, func(t *testing.T) {
			config, expected, _ := fixture(t)
			mutate(&config)
			if config.Validate(expected) == nil {
				t.Fatal("invalid v3 config accepted")
			}
		})
	}
	config, _, _ := fixture(t)
	before, _ := Canonical(config)
	config.EvidenceProfile += "-other"
	after, _ := Canonical(config)
	if Hash(before) == Hash(after) {
		t.Fatal("evidence profile is not digest-bound")
	}
}

func TestV3ReceiptRejectsOldAndMixedEvidence(t *testing.T) {
	_, expected, raw := fixture(t)
	for name, changed := range map[string][]byte{
		"old schema": bytes.ReplaceAll(raw, []byte(ReceiptSchema), []byte("fleet-installer-receipt/v2")),
		"old field":  bytes.ReplaceAll(raw, []byte(`"installation":"flushed-unmounted"`), []byte(`"readback":"verified"`)),
		"old value":  bytes.ReplaceAll(raw, []byte("flushed-unmounted"), []byte("verified")),
		"mixed":      bytes.ReplaceAll(raw, []byte(`"installation":`), []byte(`"readback":"verified","installation":`)),
		"missing":    bytes.ReplaceAll(raw, []byte(`"installation":"flushed-unmounted",`), nil),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseReceipt(expected, changed); err == nil {
				t.Fatal("invalid installation assertion accepted")
			}
		})
	}
}

func TestV3ProofRejectsOldMixedAndMissingEvidence(t *testing.T) {
	config, expected, receipt := fixture(t)
	accepted := accept(t, store(t), expected, receipt)
	nonce := strings.Repeat("a", 64)
	address := strings.Split(config.Network.Bindings[0].Addresses[0], "/")[0]
	raw := proofBytes(t, config, accepted, nonce, address)
	for name, mutate := range map[string]func(map[string]any){
		"v2":                 func(proof map[string]any) { proof["schema"] = "fleet-runtime-proof/v2" },
		"network":            func(proof map[string]any) { proof["network"] = config.Network },
		"rendered files":     func(proof map[string]any) { proof["renderedFiles"] = config.RenderedFiles },
		"network claimed":    func(proof map[string]any) { proof["networkQualified"] = true },
		"network absent":     func(proof map[string]any) { delete(proof, "networkQualified") },
		"network null":       func(proof map[string]any) { proof["networkQualified"] = nil },
		"wrong OS":           func(proof map[string]any) { proof["osID"] = "ubuntu" },
		"wrong version":      func(proof map[string]any) { proof["osVersionID"] = "13" },
		"missing OS":         func(proof map[string]any) { delete(proof, "osID") },
		"wrong architecture": func(proof map[string]any) { proof["architecture"] = "aarch64" },
		"oversize OS":        func(proof map[string]any) { proof["osID"] = strings.Repeat("a", MaxBytes) },
		"wrong profile":      func(proof map[string]any) { proof["evidenceProfile"] = "unknown" },
		"BIOS":               func(proof map[string]any) { proof["firmware"] = "bios" },
		"nonce":              func(proof map[string]any) { proof["nonce"] = strings.Repeat("b", 64) },
		"boot ID":            func(proof map[string]any) { proof["bootID"] = "unknown" },
		"image":              func(proof map[string]any) { proof["imageDigest"] = Hash(nil) },
		"config":             func(proof map[string]any) { proof["configDigest"] = Hash(nil) },
		"incarnation":        func(proof map[string]any) { proof["installationIncarnation"] = "other" },
		"target":             func(proof map[string]any) { proof["localConnectionAddress"] = "192.0.2.254" },
		"disk":               func(proof map[string]any) { proof["installedDisk"] = "/dev/sda" },
		"readonly":           func(proof map[string]any) { proof["root"].(map[string]any)["options"] = "rw,ro" },
		"root source":        func(proof map[string]any) { proof["root"].(map[string]any)["source"] = "/dev/../root" },
		"root UUID":          func(proof map[string]any) { proof["root"].(map[string]any)["uuid"] = "other" },
		"root FS":            func(proof map[string]any) { proof["root"].(map[string]any)["fstype"] = "tmpfs" },
	} {
		t.Run(name, func(t *testing.T) {
			var proof map[string]any
			if err := json.Unmarshal(raw, &proof); err != nil {
				t.Fatal(err)
			}
			mutate(proof)
			changed, err := json.Marshal(proof)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ValidateProof(accepted, config, address, nonce, append(changed, '\n')); err == nil {
				t.Fatal("invalid boot evidence accepted")
			}
		})
	}
}
