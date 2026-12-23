package sshkeys

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/pem"
	"slices"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	"sigs.k8s.io/yaml"
)

// wire is an authorized_keys line made from the SSH wire strings of a key.
func wire(kind string, parts ...[]byte) string {
	blob := ssh.Marshal(struct{ Kind string }{kind})
	for _, part := range parts {
		blob = append(blob, ssh.Marshal(struct{ Part []byte }{part})...)
	}
	return kind + " " + base64.StdEncoding.EncodeToString(blob)
}

// acceptedKeys is one key of each type Fleet takes.
func acceptedKeys(t *testing.T) map[string]string {
	t.Helper()
	keys := map[string]string{"ed25519": newKey(t), "rsa 2048": rsaKey(t, 2048), "rsa 16384": rsaKey(t, 16384)}
	var point []byte
	for name, curve := range map[string]elliptic.Curve{"ecdsa 256": elliptic.P256(), "ecdsa 384": elliptic.P384(), "ecdsa 521": elliptic.P521()} {
		private, err := ecdsa.GenerateKey(curve, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		keys[name] = line(t, &private.PublicKey)
		if curve == elliptic.P256() {
			ecdhKey, err := private.PublicKey.ECDH()
			if err != nil {
				t.Fatal(err)
			}
			point = ecdhKey.Bytes()
		}
	}
	// Keys held on a security key, in their wire form.
	keys["sk ed25519"] = wire(ssh.KeyAlgoSKED25519, make([]byte, ed25519.PublicKeySize), []byte("ssh:"))
	if point == nil {
		t.Fatal("no P-256 point")
	}
	keys["sk ecdsa"] = wire(ssh.KeyAlgoSKECDSA256, []byte("nistp256"), point, []byte("ssh:"))
	return keys
}

// onlyKeys requires the text to be a cloud-config whose one setting is the
// list of these keys.
func onlyKeys(t testing.TB, text string, want []string) {
	t.Helper()
	if !strings.HasPrefix(text, "#cloud-config\n") {
		t.Fatalf("no cloud-config header: %q", text)
	}
	config := map[string]any{}
	if err := yaml.UnmarshalStrict([]byte(text), &config); err != nil {
		t.Fatalf("%q: %v", text, err)
	}
	list, ok := config["ssh_authorized_keys"].([]any)
	if !ok || len(config) != 1 || len(list) != len(want) {
		t.Fatalf("config = %v, want %d keys and nothing else", config, len(want))
	}
	for index, key := range want {
		if list[index] != key {
			t.Fatalf("key %d = %q, want %q", index, list[index], key)
		}
	}
}

// spacing is what may stand around an accepted key.
var spacing = map[string]func(string) string{
	"as is":                   func(k string) string { return k },
	"a comment":               func(k string) string { return k + " alice@example.com" },
	"tabs":                    func(k string) string { return "\t" + strings.Replace(k, " ", "\t\t", 1) + "\tINJECT\t" },
	"spaces":                  func(k string) string { return "   " + strings.Replace(k, " ", "    ", 1) + "   " },
	"a YAML list comment":     func(k string) string { return k + " - INJECT" },
	"a YAML mapping comment":  func(k string) string { return k + " runcmd: [INJECT]" },
	"a YAML document":         func(k string) string { return k + " --- users: [{name: INJECT}]" },
	"a YAML anchor":           func(k string) string { return k + " &INJECT *INJECT !!python/object" },
	"quotes and backslashes":  func(k string) string { return k + ` "INJECT' \n \r \u000a` },
	"a header":                func(k string) string { return k + " #cloud-config #include INJECT" },
	"a jinja header":          func(k string) string { return k + " ## template: jinja {{INJECT}}" },
	"options after the key":   func(k string) string { return k + ` command="INJECT"` },
	"a unicode line break":    func(k string) string { return k + "\u2028runcmd: [INJECT]" },
	"a next-line character":   func(k string) string { return k + "\u0085runcmd: [INJECT]" },
	"a vertical tab":          func(k string) string { return k + "\vruncmd: [INJECT]" },
	"a form feed":             func(k string) string { return k + "\fruncmd: [INJECT]" },
	"a zero byte":             func(k string) string { return k + " \x00INJECT" },
	"an escape and bad UTF-8": func(k string) string { return k + " \x1b[31m\xff\xfeINJECT" },
	"a very long comment":     func(k string) string { return k + " " + strings.Repeat("INJECT ", 180) },
}

// TestNothingBesideAnAcceptedKeyReachesTheServer gives each key type each
// kind of thing a comment or spacing can hold.
func TestNothingBesideAnAcceptedKeyReachesTheServer(t *testing.T) {
	for name, key := range acceptedKeys(t) {
		for how, change := range spacing {
			// A large RSA key is long, but one fits.
			text, err := UserData([]string{change(key)})
			if err != nil {
				t.Errorf("%s, %s: %v", name, how, err)
				continue
			}
			onlyKeys(t, text, []string{key})
			if strings.Contains(text, "INJECT") || strings.Contains(text, "alice") {
				t.Errorf("%s, %s: %q", name, how, text)
			}
			again, err := UserData([]string{change(key)})
			plain, plainErr := UserData([]string{key})
			if err != nil || plainErr != nil || again != text || plain != text {
				t.Errorf("%s, %s: renderings differ (%v, %v)", name, how, err, plainErr)
			}
		}
	}
}

// TestKeysKeepTheirOrderAndCount takes the most keys and repeats of one.
func TestKeysKeepTheirOrderAndCount(t *testing.T) {
	a, b := newKey(t), newKey(t)
	for _, keys := range [][]string{{a, b, a, b, a}, {b, a}, {a, a}} {
		text, err := UserData(keys)
		if err != nil {
			t.Fatal(err)
		}
		onlyKeys(t, text, keys)
	}
	if text, err := UserData([]string{}); err != nil || text != "" {
		t.Fatalf("an empty list: %q, %v", text, err)
	}
}

// TestHostileEntriesAreRefusedWithoutBeingQuoted covers what an accepted
// key's own comment cannot: a second key, another kind of key, and private
// keys.
func TestHostileEntriesAreRefusedWithoutBeingQuoted(t *testing.T) {
	good, other := newKey(t), newKey(t)
	body := strings.Fields(good)[1]

	signerPublic, signerPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(signerPrivate)
	if err != nil {
		t.Fatal(err)
	}
	public, err := ssh.NewPublicKey(signerPublic)
	if err != nil {
		t.Fatal(err)
	}
	certificate := &ssh.Certificate{Key: public, CertType: ssh.UserCert, ValidPrincipals: []string{"debian"}, ValidBefore: ssh.CertTimeInfinity}
	if err := certificate.SignCert(rand.Reader, signer); err != nil {
		t.Fatal(err)
	}
	signed := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(certificate)))
	signedBody := strings.Fields(signed)[1]

	block, err := ssh.MarshalPrivateKey(signerPrivate, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	private := string(pem.EncodeToMemory(block))
	privateLines := strings.Split(strings.TrimSpace(private), "\n")
	privateBody := strings.Join(privateLines[1:len(privateLines)-1], "")

	small, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}

	for name, test := range map[string]struct{ entry, want string }{
		"a line feed between keys":            {good + "\n" + other, "line break"},
		"a CRLF":                              {good + "\r\n", "line break"},
		"a leading line feed":                 {"\n" + good, "line break"},
		"a line feed in the blob":             {good[:40] + "\n" + good[40:], "line break"},
		"two keys, a tab apart":               {good + "\t" + other, "more than one key"},
		"a second key after a comment":        {good + " alice " + other, "more than one key"},
		"a second key of another type":        {good + " " + rsaKey(t, 2048), "more than one key"},
		"a second key after options":          {good + ` command="x" ` + other, "more than one key"},
		"a certificate after the key":         {good + " " + signed, "more than one key"},
		"a DSA key after the key":             {good + " ssh-dss AAAA", "more than one key"},
		"only spaces":                         {" \t ", "is empty"},
		"restrict and from options":           {`from="192.0.2.0/24",restrict ` + good, "no options"},
		"a command option with a space":       {`command="echo INJECT" ` + good, "no options"},
		"the blob alone":                      {body, "no options"},
		"a type in capitals":                  {"SSH-ED25519 " + body, "no options"},
		"a comment line":                      {"# " + good, "no options"},
		"a signed certificate":                {signed, "certificate"},
		"a certificate under a plain type":    {"ssh-ed25519 " + signedBody, "not a valid"},
		"a certificate type, one key's blob":  {"ssh-rsa-cert-v01@openssh.com " + body, "certificate"},
		"an ssh-dss key":                      {wire(ssh.InsecureKeyAlgoDSA, []byte{1}, []byte{1}, []byte{1}, []byte{1}), "DSA"},
		"a DSA blob under an RSA type":        {"ssh-rsa " + strings.Fields(wire(ssh.InsecureKeyAlgoDSA, []byte{1}, []byte{1}, []byte{1}, []byte{1}))[1], "not a valid"},
		"RSA 1024":                            {line(t, &small.PublicKey), "1024 bits"},
		"a private key":                       {private, "private key"},
		"a private key on one line":           {strings.ReplaceAll(private, "\n", " "), "private key"},
		"a private key in the comment":        {good + " " + strings.ReplaceAll(private, "\n", ""), "private key"},
		"a private key's body":                {privateBody, "no options"},
		"a private key's body with a type":    {"ssh-ed25519 " + privateBody, "not a valid"},
		"trailing bytes after the padding":    {good + "AAAA", "not a valid"},
		"a truncated blob":                    {good[:len(good)-8], "not a valid"},
		"unpadded base64 of an RSA key":       {strings.TrimRight(rsaKey(t, 2048), "=") + "!", "not a valid"},
		"a key type with a trailing zero":     {"ssh-ed25519\x00 " + body, "no options"},
		"a non-breaking space between fields": {"ssh-ed25519\u200b" + body, "no options"},
	} {
		text, err := UserData([]string{test.entry})
		if err == nil || text != "" {
			t.Errorf("%s was accepted: %q", name, text)
			continue
		}
		message := err.Error()
		if !strings.HasPrefix(message, "Entry 1 of spec.sshAuthorizedKeys ") || !strings.Contains(message, test.want) || !strings.HasSuffix(message, "Nothing was installed.") {
			t.Errorf("%s: %q, want %q", name, message, test.want)
		}
		for _, secret := range []string{body, strings.Fields(other)[1], signedBody[40:], privateBody[40:], "INJECT", "alice", "PRIVATE KEY"} {
			if strings.Contains(message, secret) {
				t.Errorf("%s: the message quotes the entry: %q", name, message)
			}
		}
	}
}

// FuzzUserData: whatever an entry holds, it is refused without being quoted,
// or the user-data's only setting is one canonical key.
func FuzzUserData(f *testing.F) {
	const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFB"
	for _, seed := range []string{key, key + " comment: [x]", "\t" + key + "\t#cloud-config", key + "\nruncmd: [x]", key + "\u2028x",
		key + " " + key, `command="x" ` + key, "ssh-dss AAAA", "ssh-ed25519-cert-v01@openssh.com AAAA", "-----BEGIN OPENSSH PRIVATE KEY-----", "", key + "AAAA"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, entry string) {
		text, err := UserData([]string{entry})
		if err != nil {
			if text != "" {
				t.Fatalf("refused with user data %q", text)
			}
			return
		}
		fields := strings.Fields(entry)
		if strings.ContainsAny(entry, "\r\n") || len(fields) < 2 || !slices.Contains(keyTypes, fields[0]) {
			t.Fatalf("accepted %q", entry)
		}
		parsed, _, options, _, err := ssh.ParseAuthorizedKey([]byte(fields[0] + " " + fields[1]))
		if err != nil || len(options) != 0 {
			t.Fatalf("accepted %q: %v", entry, err)
		}
		canonical := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(parsed)))
		onlyKeys(t, text, []string{canonical})
		if again, err := UserData([]string{canonical}); err != nil || again != text {
			t.Fatalf("the canonical key renders otherwise: %v", err)
		}
	})
}
