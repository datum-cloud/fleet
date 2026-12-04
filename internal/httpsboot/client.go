package httpsboot

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

func parse(der []byte) (*x509.Certificate, error) {
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, errors.New("httpsboot: a certificate does not parse")
	}
	return cert, nil
}

func x509NewPool() *x509.CertPool { return x509.NewCertPool() }

func verifyOptions(roots, intermediates *x509.CertPool, now time.Time) x509.VerifyOptions {
	return x509.VerifyOptions{Roots: roots, Intermediates: intermediates, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
}

// RootPool accepts exactly one PEM CA certificate.
func RootPool(rootPEM []byte) (*x509.CertPool, error) {
	root, err := Root(rootPEM)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	pool.AddCert(root)
	return pool, nil
}

// Root parses exactly one PEM CA certificate.
func Root(rootPEM []byte) (*x509.Certificate, error) {
	block, rest := pem.Decode(rootPEM)
	if block == nil || block.Type != "CERTIFICATE" || strings.TrimSpace(string(rest)) != "" {
		return nil, errors.New("httpsboot: the root is not exactly one PEM certificate")
	}
	root, err := parse(block.Bytes)
	if err != nil {
		return nil, err
	}
	if !root.IsCA || !root.BasicConstraintsValid {
		return nil, errors.New("httpsboot: the root is not a CA certificate")
	}
	return root, nil
}

// RootFingerprint is the hex SHA-256 of the root's DER encoding, as Redfish
// Boot.Certificates entries are compared.
func RootFingerprint(rootPEM []byte) (string, error) {
	root, err := Root(rootPEM)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(root.Raw)
	return hex.EncodeToString(sum[:]), nil
}

// EvidenceClient reads the boot service's evidence listener. It trusts only
// the loader's root and requires the certificate to name the boot address,
// whatever in-cluster address it dials, so it reads the same service
// firmware is verified against.
type EvidenceClient struct {
	origin    string
	tokenFile string
	client    *http.Client
}

// NewEvidenceClient accepts an https://host:port origin with no path.
func NewEvidenceClient(origin string, identity netip.Addr, rootPEM []byte, tokenFile string, timeout time.Duration) (*EvidenceClient, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Port() == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("httpsboot: the evidence origin must be https://host:port")
	}
	roots, err := RootPool(rootPEM)
	if err != nil {
		return nil, err
	}
	if !identity.Is4() || tokenFile == "" || timeout <= 0 {
		return nil, errors.New("httpsboot: the evidence client needs an IPv4 identity, a token file and a timeout")
	}
	transport := &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: identity.String(), MinVersion: tls.VersionTLS12, CipherSuites: slices.Clone(forwardSecret)}, ForceAttemptHTTP2: false, MaxIdleConns: 1}
	return &EvidenceClient{origin: "https://" + u.Host, tokenFile: tokenFile, client: &http.Client{Timeout: timeout, Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func (c *EvidenceClient) get(ctx context.Context, path string, limit int64) ([]byte, error) {
	token, err := os.ReadFile(c.tokenFile)
	if err != nil {
		return nil, errors.New("httpsboot: the evidence token is unreadable")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.origin+path, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	response, err := c.client.Do(request)
	if err != nil {
		// The error can name the origin; it never carries the token.
		return nil, errors.New("httpsboot: the evidence listener is unreachable or failed TLS verification")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, errors.New("httpsboot: the evidence listener answered HTTP " + response.Status)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("httpsboot: the evidence response is unreadable or too large")
	}
	return data, nil
}

// Deliveries reads the boot service's records.
func (c *EvidenceClient) Deliveries(ctx context.Context) (Snapshot, error) {
	data, err := c.get(ctx, EvidencePath, 1<<20)
	if err != nil {
		return Snapshot{}, err
	}
	var snapshot Snapshot
	if err := json.Unmarshal(data, &snapshot); err != nil || snapshot.Instance == "" || snapshot.Next < 1 || snapshot.First > snapshot.Next {
		return Snapshot{}, errors.New("httpsboot: the evidence response does not parse")
	}
	return snapshot, nil
}

// LoaderDigest fetches the loader the service serves and returns its
// "sha256:<hex>" digest.
func (c *EvidenceClient) LoaderDigest(ctx context.Context) (string, error) {
	data, err := c.get(ctx, EvidenceLoaderPath, 16<<20)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// Correlation is what one boot delivered, from records after a baseline.
type Correlation struct {
	LoaderAt    time.Time
	LoaderBytes int64
	MarkerAt    time.Time
	MarkerMAC   string
	// Lost means the service restarted or dropped records after the
	// baseline, so absence proves nothing.
	Lost bool
}

// Delivered reports a complete loader and a marker after it.
func (c Correlation) Delivered() bool { return !c.LoaderAt.IsZero() && !c.MarkerAt.IsZero() }

// Correlate keeps only records after baseline, at or after notBefore, from
// source; a marker counts only for one of macs and only after the loader.
// Records from before the baseline, another source or another MAC are never
// this boot's.
func Correlate(baseline, now Snapshot, source netip.Addr, macs []string, notBefore time.Time) Correlation {
	var out Correlation
	if now.Instance != baseline.Instance || now.First > baseline.Next {
		out.Lost = true
		return out
	}
	for _, d := range now.Deliveries {
		if d.Seq < baseline.Next || d.At.Before(notBefore) || d.Source != source.String() {
			continue
		}
		switch {
		case d.Route == RouteLoader && d.Complete && out.LoaderAt.IsZero():
			out.LoaderAt, out.LoaderBytes = d.At, d.Bytes
		case d.Route == RouteMarker && d.Complete && !out.LoaderAt.IsZero() && out.MarkerAt.IsZero() && !d.At.Before(out.LoaderAt) && slices.Contains(macs, strings.ToLower(d.MAC)):
			out.MarkerAt, out.MarkerMAC = d.At, d.MAC
		}
	}
	return out
}
