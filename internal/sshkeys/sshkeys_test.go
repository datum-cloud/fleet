package sshkeys

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"math/big"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	"sigs.k8s.io/yaml"
)

func line(t *testing.T, public any) string {
	t.Helper()
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}

func newKey(t *testing.T) string {
	t.Helper()
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return line(t, public)
}

// rsaKey is a public key of exactly this size. Nothing needs its private half.
func rsaKey(t *testing.T, bits uint) string {
	t.Helper()
	n := new(big.Int).Lsh(big.NewInt(1), bits-1)
	return line(t, &rsa.PublicKey{N: n.SetBit(n, 0, 1), E: 65537})
}

func keysIn(t *testing.T, text string) []string {
	t.Helper()
	if !strings.HasPrefix(text, "#cloud-config\n") {
		t.Fatalf("no cloud-config header: %q", text)
	}
	config := map[string][]string{}
	if err := yaml.UnmarshalStrict([]byte(text), &config); err != nil || len(config) != 1 {
		t.Fatalf("config = %v, %v", config, err)
	}
	return config["ssh_authorized_keys"]
}

func TestUserDataHoldsOnlyTheKeys(t *testing.T) {
	if text, err := UserData(nil); err != nil || text != "" {
		t.Fatalf("no keys: %q, %v", text, err)
	}
	ecdsaKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{newKey(t), rsaKey(t, 2048), line(t, &ecdsaKey.PublicKey), newKey(t), rsaKey(t, 4096)}
	entries := []string{want[0] + ` alice@example.com: "x" #cloud-config`, "  " + want[1], want[2] + "\t", want[3], want[4]}
	text, err := UserData(entries)
	if err != nil {
		t.Fatal(err)
	}
	if got := keysIn(t, text); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("keys = %q", got)
	}
	if strings.Contains(text, "alice") {
		t.Fatal("the comment was kept")
	}
	if again, err := UserData(entries); err != nil || again != text {
		t.Fatalf("a second rendering differs: %v", err)
	}
}

func TestUserDataRefusesAnythingButOneKeyAnEntry(t *testing.T) {
	good := newKey(t)
	body := strings.Fields(good)[1]
	blob, _ := base64.StdEncoding.DecodeString(body)
	trailing := base64.StdEncoding.EncodeToString(append(bytes.Clone(blob), "secret"...))
	for name, entry := range map[string]string{
		"empty":                  "",
		"a line feed":            good + "\nruncmd: [secret]",
		"a carriage return":      good + "\rsecret",
		"a trailing line feed":   good + "\n",
		"options":                `command="secret" ` + good,
		"one option for a type":  "restrict " + body,
		"no blob":                "ssh-ed25519",
		"another type's name":    "ssh-rsa " + body,
		"data after the key":     "ssh-ed25519 " + trailing,
		"not base64":             "ssh-ed25519 secret!",
		"a private key's header": "-----BEGIN OPENSSH PRIVATE KEY----- secret",
		"a certificate":          "ssh-ed25519-cert-v01@openssh.com " + body,
		"a DSA key":              "ssh-dss " + body,
		"two keys":               good + " " + good,
		"a small RSA key":        rsaKey(t, 2047),
		"a huge RSA key":         rsaKey(t, 16385),
	} {
		text, err := UserData([]string{good, entry})
		if err == nil || text != "" {
			t.Errorf("%s was accepted", name)
			continue
		}
		if message := err.Error(); !strings.HasPrefix(message, "Entry 2 of ") || strings.Contains(message, "secret") || strings.Contains(message, body) {
			t.Errorf("%s: %q", name, message)
		}
	}
	if _, err := UserData([]string{good, good, good, good, good, good}); err == nil {
		t.Error("six keys were accepted")
	}
	large := rsaKey(t, 16384)
	if _, err := UserData([]string{large, large, large}); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Errorf("over the limit: %v", err)
	}
}
