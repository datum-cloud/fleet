// Package guestbootstrap loads the private optical frame used by the disposable
// installer. Possession of the medium is not installation authority.
package guestbootstrap

import (
	"bytes"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"go.datum.net/fleet/internal/guestinstall"
)

const Size = 65536
const magic = "FLEET-CONFIG-v1\x00\x00"
const Destination = "/run/fleet-bootstrap"

var errInvalid = errors.New("private bootstrap unavailable")

type Document struct {
	Origin       string `json:"origin"`
	OperationKey string `json:"operationKey"`
	Token        string `json:"token"`
	CAPEM        string `json:"caPEM"`
}

func (d Document) bootstrap(destination string) guestinstall.Bootstrap {
	return guestinstall.Bootstrap{Origin: d.Origin, OperationKey: d.OperationKey, Token: d.Token, CAFile: filepath.Join(destination, "ca.pem")}
}
func (d Document) validate() error {
	if d.bootstrap(Destination).Validate() != nil || !strings.HasPrefix(d.CAPEM, "-----BEGIN CERTIFICATE-----\n") || !strings.HasSuffix(strings.TrimSpace(d.CAPEM), "-----END CERTIFICATE-----") || strings.Contains(d.CAPEM, "PRIVATE KEY") {
		return errInvalid
	}
	for _, c := range d.CAPEM {
		if c > 127 {
			return errInvalid
		}
	}
	remaining := []byte(d.CAPEM)
	for len(bytes.TrimSpace(remaining)) != 0 {
		remaining = bytes.TrimSpace(remaining)
		if !bytes.HasPrefix(remaining, []byte("-----BEGIN CERTIFICATE-----")) {
			return errInvalid
		}
		block, rest := pem.Decode(remaining)
		if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 {
			return errInvalid
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return errInvalid
		}
		remaining = rest
	}
	return nil
}

// ParseDocument rejects missing, unknown, duplicate and non-string fields.
func ParseDocument(raw []byte) (Document, error) {
	var fields map[string]json.RawMessage
	var d Document
	if len(raw) > Size || guestinstall.Decode(raw, &fields) != nil || len(fields) != 4 {
		return d, errInvalid
	}
	for _, k := range []string{"origin", "operationKey", "token", "caPEM"} {
		value, ok := fields[k]
		if !ok || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return d, errInvalid
		}
	}
	if guestinstall.Decode(raw, &d) != nil || d.validate() != nil {
		return Document{}, errInvalid
	}
	return d, nil
}
func Encode(d Document) ([]byte, error) {
	if d.validate() != nil {
		return nil, errInvalid
	}
	payload, e := json.Marshal(d)
	if e != nil || len(payload) > Size-len(magic)-4 {
		return nil, errInvalid
	}
	raw := make([]byte, Size)
	copy(raw, magic)
	binary.BigEndian.PutUint32(raw[len(magic):], uint32(len(payload)))
	copy(raw[len(magic)+4:], payload)
	return raw, nil
}
func Decode(raw []byte) (Document, error) {
	if len(raw) != Size || string(raw[:len(magic)]) != magic {
		return Document{}, errInvalid
	}
	n := int(binary.BigEndian.Uint32(raw[len(magic):]))
	start := len(magic) + 4
	if n == 0 || n > Size-start {
		return Document{}, errInvalid
	}
	for _, b := range raw[start+n:] {
		if b != 0 {
			return Document{}, errInvalid
		}
	}
	return ParseDocument(raw[start : start+n])
}
func trustedParents(destination string) error {
	if !filepath.IsAbs(destination) || filepath.Clean(destination) != destination {
		return errInvalid
	}
	for p := filepath.Dir(destination); ; p = filepath.Dir(p) {
		i, e := os.Lstat(p)
		if e != nil {
			return errInvalid
		}
		s, ok := i.Sys().(*syscall.Stat_t)
		if !ok || s.Uid != 0 || !i.IsDir() || i.Mode().Perm()&0022 != 0 {
			return errInvalid
		}
		if p == "/" {
			return nil
		}
	}
}
func writePrivate(path string, raw []byte) error {
	f, e := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		return errInvalid
	}
	_, e = f.Write(raw)
	closeErr := f.Close()
	if e != nil || closeErr != nil {
		return errInvalid
	}
	return nil
}

// Stage creates a fresh private directory; existing state is never reused.
func Stage(d Document, destination string) (string, error) {
	if os.Geteuid() != 0 || d.validate() != nil || trustedParents(destination) != nil {
		return "", errInvalid
	}
	if os.Mkdir(destination, 0700) != nil {
		return "", errInvalid
	}
	success := false
	defer func() {
		if !success {
			os.RemoveAll(destination)
		}
	}()
	if writePrivate(filepath.Join(destination, "ca.pem"), []byte(d.CAPEM)) != nil {
		return "", errInvalid
	}
	raw, e := json.Marshal(d.bootstrap(destination))
	if e != nil {
		return "", errInvalid
	}
	path := filepath.Join(destination, "bootstrap.json")
	if writePrivate(path, raw) != nil {
		return "", errInvalid
	}
	success = true
	return path, nil
}
