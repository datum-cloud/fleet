// Package guestinstall implements the unqualified, opt-in v2 guest installer.
// Its delivery endpoints are not registered in the production manager.
package guestinstall

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"syscall"
	"time"

	"go.datum.net/fleet/internal/closedjson"
	"go.datum.net/fleet/internal/networkd"
	v2 "go.datum.net/fleet/internal/runtimeproofv2"
	"golang.org/x/sys/unix"
)

const MaxRootFS int64 = 8 << 30

type Bootstrap struct {
	Origin       string `json:"origin"`
	OperationKey string `json:"operationKey"`
	Token        string `json:"token"`
	CAFile       string `json:"caFile"`
}
type Document struct {
	Schema        string      `json:"schema"`
	Expected      v2.Expected `json:"expected"`
	Config        v2.Config   `json:"config"`
	EnrollmentURL string      `json:"enrollmentURL"`
}

// Decode rejects duplicate fields, unknown fields, trailing values and oversized documents.
func Decode(raw []byte, target any) error {
	if len(raw) == 0 || len(raw) > v2.MaxBytes {
		return errors.New("document size invalid")
	}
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
	if e := walk(); e != nil {
		return e
	}
	if _, e := d.Token(); e != io.EOF {
		return errors.New("trailing JSON")
	}
	return closedjson.Decode(raw, target)
}

// TrustedFile accepts only root-owned regular files beneath non-writable real directories.
func TrustedFile(path string, private bool, limit int64) ([]byte, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errors.New("absolute clean trusted path required")
	}
	for p := filepath.Dir(path); ; p = filepath.Dir(p) {
		i, e := os.Lstat(p)
		if e != nil {
			return nil, e
		}
		s, ok := i.Sys().(*syscall.Stat_t)
		if !ok || s.Uid != 0 || !i.IsDir() || i.Mode().Perm()&0022 != 0 {
			return nil, errors.New("untrusted input parent")
		}
		if p == "/" {
			break
		}
	}
	f, e := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	i, e := f.Stat()
	if e != nil {
		return nil, e
	}
	s, ok := i.Sys().(*syscall.Stat_t)
	mask := os.FileMode(0022)
	if private {
		mask = 0077
	}
	if !ok || s.Uid != 0 || !i.Mode().IsRegular() || i.Mode().Perm()&mask != 0 {
		return nil, errors.New("untrusted input file")
	}
	return bounded(f, limit)
}
func bounded(r io.Reader, limit int64) ([]byte, error) {
	b, e := io.ReadAll(io.LimitReader(r, limit+1))
	if e != nil {
		return nil, e
	}
	if int64(len(b)) > limit {
		return nil, errors.New("input exceeds bound")
	}
	return b, nil
}
func (b Bootstrap) Validate() error {
	u, e := url.Parse(b.Origin)
	if e != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" || strings.ContainsAny(b.Origin, " \t\r\n") || !regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(b.OperationKey) || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(b.Token) || !filepath.IsAbs(b.CAFile) {
		return errors.New("invalid trusted bootstrap")
	}
	if u.Port() == "0" {
		return errors.New("invalid origin port")
	}
	return nil
}
func (d Document) Validate(b Bootstrap) ([]byte, error) {
	if e := b.Validate(); e != nil {
		return nil, e
	}
	if d.Schema != "fleet-runtime-install/v3" || strings.TrimPrefix(v2.Hash([]byte(d.Expected.OperationUID)), "sha256:")[:16] != b.OperationKey || d.EnrollmentURL != b.Origin+"/runtime-enroll-v3/"+b.OperationKey {
		return nil, errors.New("delivery identity mismatch")
	}
	if e := d.Config.Validate(d.Expected); e != nil {
		return nil, e
	}
	if d.Config.Firmware != "uefi" {
		return nil, errors.New("unsupported installation firmware: UEFI required")
	}
	files, e := networkd.Render(d.Config.Network)
	if e != nil {
		return nil, e
	}
	if len(files) != len(d.Config.RenderedFiles) {
		return nil, errors.New("rendered file set mismatch")
	}
	for n, b := range files {
		if v2.Hash(b) != d.Config.RenderedFiles[n] {
			return nil, errors.New("rendered file digest mismatch")
		}
	}
	return d.Config.Canonical()
}

type Delivery struct {
	Bootstrap Bootstrap
	client    *http.Client
}

func NewDelivery(b Bootstrap, ca []byte) (*Delivery, error) {
	if e := b.Validate(); e != nil {
		return nil, e
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("invalid CA")
	}
	return &Delivery{b, &http.Client{Timeout: 300 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("redirect forbidden") }}}, nil
}
func (d *Delivery) request(ctx context.Context, path string, body []byte) (io.ReadCloser, error) {
	u, e := url.Parse(path)
	origin, _ := url.Parse(d.Bootstrap.Origin)
	if e != nil || u.Scheme != origin.Scheme || u.Host != origin.Host || u.User != nil || u.Fragment != "" || u.RawQuery != "" || u.ForceQuery || !strings.HasPrefix(path, d.Bootstrap.Origin+"/") {
		return nil, errors.New("destination outside trusted origin")
	}
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
	}
	r, e := http.NewRequestWithContext(ctx, method, path, bytes.NewReader(body))
	if e != nil {
		return nil, e
	}
	r.Header.Set("Authorization", "Bearer "+d.Bootstrap.Token)
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	response, e := d.client.Do(r)
	if e != nil {
		return nil, errors.New("delivery request failed")
	}
	if response.StatusCode != 200 {
		response.Body.Close()
		return nil, errors.New("delivery response rejected")
	}
	return response.Body, nil
}
func (d *Delivery) Config(ctx context.Context) (Document, error) {
	var doc Document
	r, e := d.request(ctx, d.Bootstrap.Origin+"/runtime-install-v3/"+d.Bootstrap.OperationKey+"/config", nil)
	if e != nil {
		return doc, e
	}
	defer r.Close()
	b, e := bounded(r, v2.MaxBytes)
	if e != nil {
		return doc, e
	}
	if e = Decode(b, &doc); e != nil {
		return doc, e
	}
	_, e = doc.Validate(d.Bootstrap)
	return doc, e
}
func (d *Delivery) Download(ctx context.Context, path, digest string) error {
	r, e := d.request(ctx, d.Bootstrap.Origin+"/runtime-install-v3/"+d.Bootstrap.OperationKey+"/rootfs", nil)
	if e != nil {
		return e
	}
	defer r.Close()
	f, e := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	defer f.Close()
	h := sha256.New()
	n, e := io.Copy(io.MultiWriter(f, h), io.LimitReader(r, MaxRootFS+1))
	if e != nil {
		return e
	}
	if n == 0 || n > MaxRootFS || "sha256:"+hex.EncodeToString(h.Sum(nil)) != digest {
		return errors.New("artifact digest or size mismatch")
	}
	return f.Sync()
}
func (d *Delivery) Enroll(ctx context.Context, doc Document, raw []byte) error {
	if _, e := doc.Validate(d.Bootstrap); e != nil {
		return e
	}
	if _, e := v2.ParseReceipt(doc.Expected, raw); e != nil {
		return e
	}
	r, e := d.request(ctx, doc.EnrollmentURL, raw)
	if e != nil {
		return e
	}
	defer r.Close()
	b, e := bounded(r, v2.MaxBytes)
	if e != nil {
		return e
	}
	var ack v2.Ack
	if e = Decode(b, &ack); e != nil {
		return e
	}
	want := v2.Ack{Schema: "fleet-enrollment-ack/v3", OperationUID: doc.Expected.OperationUID, InstallationIncarnation: doc.Expected.InstallationIncarnation, ReceiptSHA256: v2.Hash(raw), Durable: true}
	if ack != want {
		return errors.New("receipt not durably acknowledged")
	}
	return nil
}

func removeEmptyWorkDirectory(dir string) {
	_ = os.Remove(dir)
}

func Run(ctx context.Context, bootstrapPath string, erase bool) error {
	if os.Geteuid() != 0 || !erase {
		return errors.New("root and explicit --erase-disk required")
	}
	raw, e := TrustedFile(bootstrapPath, true, v2.MaxBytes)
	if e != nil {
		return e
	}
	var b Bootstrap
	if e = Decode(raw, &b); e != nil {
		return e
	}
	if e = b.Validate(); e != nil {
		return e
	}
	ca, e := TrustedFile(b.CAFile, false, 1<<20)
	if e != nil {
		return e
	}
	delivery, e := NewDelivery(b, ca)
	if e != nil {
		return e
	}
	doc, e := delivery.Config(ctx)
	if e != nil {
		return e
	}
	dir, e := os.MkdirTemp("/run", "fleet-install-")
	if e != nil {
		return e
	}
	defer removeEmptyWorkDirectory(dir)
	artifact := filepath.Join(dir, "rootfs.tar.gz")
	if e = delivery.Download(ctx, artifact, doc.Expected.ImageDigest); e != nil {
		return e
	}
	installer := Installer{Exec: Command, SysNet: "/sys/class/net", ResolveDisk: BlockDevice}
	installer.Actions = debianActions{exec: Command}
	installer.AuthorizeExecution = func(ctx context.Context) error {
		latest, e := delivery.Config(ctx)
		if e != nil {
			return e
		}
		if !reflect.DeepEqual(doc, latest) {
			return errors.New("admitted installation changed before effects")
		}
		return nil
	}
	installer.Enroll = func(ctx context.Context, raw []byte) error { return delivery.Enroll(ctx, doc, raw) }
	return installer.Install(ctx, doc, artifact, filepath.Join(dir, "target"))
}
