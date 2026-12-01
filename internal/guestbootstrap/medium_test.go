package guestbootstrap

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixture(t *testing.T) Document {
	t.Helper()
	pub, key, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Unix(0, 0), NotAfter: time.Unix(2147483647, 0), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, e := x509.CreateCertificate(rand.Reader, template, template, pub, key)
	if e != nil {
		t.Fatal(e)
	}
	return Document{"https://example.invalid", strings.Repeat("a", 16), strings.Repeat("b", 64), string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
}
func frame(payload []byte) []byte {
	raw := make([]byte, Size)
	copy(raw, magic)
	binary.BigEndian.PutUint32(raw[len(magic):], uint32(len(payload)))
	copy(raw[len(magic)+4:], payload)
	return raw
}
func TestOriginalFrameAndMalformedInput(t *testing.T) {
	d := fixture(t)
	raw, e := Encode(d)
	if e != nil {
		t.Fatal(e)
	}
	// Independently assemble the original Python wire layout (sorted JSON keys).
	payload, e := json.Marshal(map[string]string{"origin": d.Origin, "operationKey": d.OperationKey, "token": d.Token, "caPEM": d.CAPEM})
	if e != nil {
		t.Fatal(e)
	}
	got, e := Decode(frame(payload))
	if e != nil || got != d {
		t.Fatal("original format rejected")
	}
	got, e = Decode(raw)
	if e != nil || got != d {
		t.Fatal("roundtrip failed")
	}
	invalid := [][]byte{raw[:Size-1], append(append([]byte{}, raw...), 0), frame(nil)}
	for _, offset := range []int{0, Size - 1} {
		b := bytes.Clone(raw)
		b[offset] = 'X'
		invalid = append(invalid, b)
	}
	b := bytes.Clone(raw)
	binary.BigEndian.PutUint32(b[len(magic):], Size)
	invalid = append(invalid, b)
	invalid = append(invalid, frame(append(payload[:len(payload)-1], []byte(`,"token":"duplicate"}`)...)))
	for _, b := range invalid {
		if _, e := Decode(b); e == nil {
			t.Fatal("invalid frame accepted")
		}
	}
}
func TestDocumentRejectsUnexpectedFieldsAndTrust(t *testing.T) {
	d := fixture(t)
	raw, _ := json.Marshal(d)
	for _, change := range []func(map[string]any){
		func(m map[string]any) { m["token"] = nil }, func(m map[string]any) { m["token"] = 42 }, func(m map[string]any) { m["token"] = "secret" },
		func(m map[string]any) { m["Origin"] = m["origin"]; delete(m, "origin") }, func(m map[string]any) { m["extra"] = "x" }, func(m map[string]any) { delete(m, "caPEM") },
		func(m map[string]any) { m["origin"] = "http://example.invalid" }, func(m map[string]any) { m["origin"] = "https://example.invalid/path" },
		func(m map[string]any) { m["caPEM"] = "PRIVATE KEY" }, func(m map[string]any) { m["operationKey"] = "../" },
	} {
		var m map[string]any
		json.Unmarshal(raw, &m)
		change(m)
		b, _ := json.Marshal(m)
		if _, e := ParseDocument(b); e == nil {
			t.Fatal("invalid document accepted")
		}
	}
	d.CAPEM = strings.Repeat(d.CAPEM, 300)
	if _, e := Encode(d); e == nil {
		t.Fatal("oversized frame accepted")
	}
}

type fakeMedium struct {
	*bytes.Reader
	size    uint64
	ro      int
	closed  bool
	changed bool
	calls   int
}

func (f *fakeMedium) Close() error { f.closed = true; return nil }
func (f *fakeMedium) metadata() (uint64, int, error) {
	f.calls++
	if f.changed && f.calls > 1 {
		return Size + 1, 1, nil
	}
	return f.size, f.ro, nil
}
func TestTwoCDDiscovery(t *testing.T) {
	d := fixture(t)
	raw, _ := Encode(d)
	for _, tc := range []struct {
		name    string
		count   int
		size    uint64
		ro      int
		data    []byte
		changed bool
		good    bool
	}{
		{"two CDs", 1, Size, 1, raw, false, true}, {"no private CD", 0, Size, 1, raw, false, false}, {"ambiguous", 2, Size, 1, raw, false, false},
		{"wrong size with magic", 1, Size + 1, 1, raw, false, false}, {"writable", 1, Size, 0, raw, false, false}, {"truncated", 1, Size, 1, raw[:32], false, false},
		{"changed after read", 1, Size, 1, raw, true, false}, {"size alone insufficient", 1, Size, 1, make([]byte, Size), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			media := map[string]*fakeMedium{"sr0": {Reader: bytes.NewReader(make([]byte, 64)), size: 1000000, ro: 1}}
			for i := 0; i < tc.count; i++ {
				name := []string{"sr1", "sr2"}[i]
				media[name] = &fakeMedium{Reader: bytes.NewReader(tc.data), size: tc.size, ro: tc.ro, changed: tc.changed}
			}
			for name := range media {
				p := filepath.Join(root, name, "device")
				os.MkdirAll(p, 0700)
				os.WriteFile(filepath.Join(p, "type"), []byte("5\n"), 0600)
			}
			// Non-optical names are never probed even with type 5.
			os.MkdirAll(filepath.Join(root, "vda", "device"), 0700)
			os.WriteFile(filepath.Join(root, "vda", "device/type"), []byte("5\n"), 0600)
			got, e := discover(root, func(name string) (medium, error) {
				m, ok := media[name]
				if !ok {
					t.Fatal("non-optical opened")
				}
				return m, nil
			})
			if (e == nil) != tc.good || (tc.good && got != d) {
				t.Fatalf("unexpected discovery result: %v", e)
			}
			for _, m := range media {
				if m.calls > 0 && !m.closed {
					t.Fatal("medium leaked")
				}
			}
		})
	}
}
func TestStageRefusesUnsafeParentsAndOverwrite(t *testing.T) {
	destination := filepath.Join(t.TempDir(), "bootstrap")
	if _, e := Stage(fixture(t), destination); e == nil {
		t.Fatal("non-root or unsafe temporary parent accepted")
	}
	path := filepath.Join(t.TempDir(), "private")
	if e := writePrivate(path, []byte("first")); e != nil {
		t.Fatal(e)
	}
	if e := writePrivate(path, []byte("second")); e == nil {
		t.Fatal("overwrite accepted")
	}
	link := path + "-link"
	if e := os.Symlink(path, link); e != nil {
		t.Fatal(e)
	}
	if e := writePrivate(link, nil); e == nil {
		t.Fatal("symlink accepted")
	}
	raw, _ := os.ReadFile(path)
	if string(raw) != "first" {
		t.Fatal("original changed")
	}
	i, _ := os.Stat(path)
	if i.Mode().Perm() != 0600 {
		t.Fatal("private mode missing")
	}
}
