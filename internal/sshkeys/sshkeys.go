// Package sshkeys checks the SSH public keys a customer gives an Installation
// and renders them as the cloud-init user-data that puts them on the
// installed OS.
package sshkeys

import (
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
	"golang.org/x/crypto/ssh"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

const (
	// MaxKeys is the most keys one Installation carries.
	MaxKeys = 5
	// MaxKeyLength is the most characters one entry has, its comment
	// included. The largest key Fleet accepts takes under 2800.
	MaxKeyLength = 4096
	// MaxUserData is the most characters a DeviceInstallation's
	// spec.publicUserData holds.
	MaxUserData = 8192

	minRSABits = 2048
	// OpenSSH refuses a larger RSA key, so its owner could not log in.
	maxRSABits = 16384
)

// ReasonInvalid is why an Installation whose keys UserData refuses fails.
const ReasonInvalid = "SSHKeyInvalid"

// keyTypes are the key types Fleet accepts. OpenSSH accepts all of them.
var keyTypes = []string{ssh.KeyAlgoED25519, ssh.KeyAlgoSKED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521, ssh.KeyAlgoSKECDSA256, ssh.KeyAlgoRSA}

const certificateSuffix = "-cert-v01@openssh.com"

// ForInstallation is UserData for the keys an Installation sets. It also
// refuses keys without the fixed bootstrapConfigRef that keeps older managers
// from running the request, and that name without keys. The CRD refuses both
// too. An API server that does not know the key field drops the keys and leaves
// the name, so the manager must not install then.
func ForInstallation(spec *fleetv1.InstallationSpec) (string, error) {
	named := spec.BootstrapConfigRef != nil && spec.BootstrapConfigRef.Name == fleetv1.SSHKeysBootstrapName
	switch {
	case named && len(spec.SSHAuthorizedKeys) == 0:
		return "", errors.New("spec.bootstrapConfigRef.name is " + fleetv1.SSHKeysBootstrapName + ", but spec.sshAuthorizedKeys has no keys. Nothing was installed. Create a new Installation with at least one SSH public key, or without spec.bootstrapConfigRef.")
	case !named && len(spec.SSHAuthorizedKeys) > 0:
		return "", errors.New("spec.sshAuthorizedKeys needs spec.bootstrapConfigRef.name to be " + fleetv1.SSHKeysBootstrapName + ". Nothing was installed. Create a new Installation with both.")
	}
	return UserData(spec.SSHAuthorizedKeys)
}

// UserData returns the cloud-config that lets the keys' owners log in as the
// image's default user, or "" for no keys. The same keys always give the same
// text: a retry compares it with the operation that exists. A customer reads
// the error, which names an entry by its position and never quotes it: people
// paste private keys by mistake.
func UserData(entries []string) (string, error) {
	if len(entries) == 0 {
		return "", nil
	}
	if len(entries) > MaxKeys {
		return "", fmt.Errorf("spec.sshAuthorizedKeys has %d entries, and Fleet takes at most %d. Nothing was installed.", len(entries), MaxKeys)
	}
	config := struct {
		SSHAuthorizedKeys []string `yaml:"ssh_authorized_keys"`
	}{}
	for index, entry := range entries {
		if length := utf8.RuneCountInString(entry); length > MaxKeyLength {
			return "", fmt.Errorf("Entry %d of spec.sshAuthorizedKeys has %d characters, and Fleet takes at most %d. Nothing was installed.", index+1, length, MaxKeyLength)
		}
		key, err := canonical(entry)
		if err != nil {
			return "", fmt.Errorf("Entry %d of spec.sshAuthorizedKeys %w. Nothing was installed.", index+1, err)
		}
		config.SSHAuthorizedKeys = append(config.SSHAuthorizedKeys, key)
	}
	encoded, err := yaml.Marshal(config)
	if err != nil {
		return "", errors.New("Fleet could not write the keys in spec.sshAuthorizedKeys. Nothing was installed.")
	}
	// cloud-init reads the first line to learn the format.
	text := "#cloud-config\n" + string(encoded)
	if len(text) > MaxUserData {
		return "", fmt.Errorf("The keys in spec.sshAuthorizedKeys are too long together: they come to %d characters, and Fleet takes at most %d. Nothing was installed.", len(text), MaxUserData)
	}
	return text, nil
}

// canonical returns the one key an entry holds, written again from what was
// parsed, so nothing else in the entry reaches the server.
func canonical(entry string) (string, error) {
	// The CRD refuses this too, wherever it stands in the entry.
	if strings.Contains(entry, "PRIVATE KEY") {
		return "", errors.New("holds a private key: give the public key instead, and replace the private key")
	}
	if strings.ContainsAny(entry, "\r\n") {
		return "", errors.New("holds a line break: give one key, on one line")
	}
	fields := strings.Fields(entry)
	if len(fields) == 0 {
		return "", errors.New("is empty")
	}
	kind := fields[0]
	switch {
	case strings.HasSuffix(kind, certificateSuffix):
		return "", errors.New("is an SSH certificate: give the public key itself")
	case kind == ssh.InsecureKeyAlgoDSA:
		return "", errors.New("is a DSA key, which OpenSSH no longer accepts")
	case !slices.Contains(keyTypes, kind):
		return "", errors.New("does not start with a key type Fleet accepts: give one OpenSSH public key, with no options before it")
	case len(fields) < 2:
		return "", errors.New("is not a complete OpenSSH public key")
	}
	malformed := errors.New("is not a valid OpenSSH public key")
	blob, err := base64.StdEncoding.Strict().DecodeString(fields[1])
	if err != nil {
		return "", malformed
	}
	// It refuses data after the key in the blob.
	key, err := ssh.ParsePublicKey(blob)
	if err != nil || key.Type() != kind {
		return "", malformed
	}
	// The rest is a comment, which is dropped. A second key there would be
	// lost without a word.
	for _, field := range fields[2:] {
		if slices.Contains(keyTypes, field) || field == ssh.InsecureKeyAlgoDSA || strings.HasSuffix(field, certificateSuffix) {
			return "", errors.New("holds more than one key: give each key its own entry")
		}
	}
	if kind == ssh.KeyAlgoRSA {
		wrapped, ok := key.(ssh.CryptoPublicKey)
		if !ok {
			return "", malformed
		}
		public, ok := wrapped.CryptoPublicKey().(*rsa.PublicKey)
		if !ok {
			return "", malformed
		}
		if bits := public.N.BitLen(); bits < minRSABits || bits > maxRSABits {
			return "", fmt.Errorf("is an RSA key of %d bits, and OpenSSH and Fleet take %d to %d", bits, minRSABits, maxRSABits)
		}
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))), nil
}
