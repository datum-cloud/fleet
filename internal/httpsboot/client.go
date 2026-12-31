package httpsboot

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ErrEndpointUnavailable means the endpoint could not be reached, or
// answered that it cannot answer now: a process that has not loaded its
// windows, cannot reach the API they are kept in, or is being replaced. It
// says nothing about any window, and the request may be sent again.
var ErrEndpointUnavailable = errors.New("httpsboot: the boot endpoint is unavailable")

var ErrWindowUnreadable = errors.New("httpsboot: the endpoint's window status is not one this build reads")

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

// send makes one authenticated request and returns the status code and at
// most limit bytes of the body.
func (c *EvidenceClient) send(ctx context.Context, method, path string, body []byte, limit int64) (int, []byte, error) {
	code, data, _, err := c.sendRefusable(ctx, method, path, body, limit)
	return code, data, err
}

// sendRefusable is send, and also returns the answer's RefusalHeader.
func (c *EvidenceClient) sendRefusable(ctx context.Context, method, path string, body []byte, limit int64) (int, []byte, string, error) {
	fail := func(code int, err error) (int, []byte, string, error) { return code, nil, "", err }
	token, err := os.ReadFile(c.tokenFile)
	if err != nil {
		return fail(0, errors.New("httpsboot: the evidence token is unreadable"))
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.origin+path, reader)
	if err != nil {
		return fail(0, err)
	}
	request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if method == http.MethodPut {
		request.Header.Set(BootSecretHeader, ShortBootSecret)
	}
	if method == http.MethodGet {
		request.Header.Set(WindowFieldsHeader, WindowFieldConfigTaken)
		request.Header.Add(WindowFieldsHeader, WindowFieldBootEntries)
		request.Header.Add(WindowFieldsHeader, WindowFieldInstallerLastStatus)
		request.Header.Add(WindowFieldsHeader, WindowFieldUnplannedDisk)
	}
	response, err := c.client.Do(request)
	if err != nil {
		// The error can name the origin; it never carries the token.
		return fail(0, fmt.Errorf("%w: the evidence listener is unreachable or failed TLS verification", ErrEndpointUnavailable))
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return fail(response.StatusCode, errors.New("httpsboot: the evidence response is unreadable or too large"))
	}
	return response.StatusCode, data, response.Header.Get(RefusalHeader), nil
}

func (c *EvidenceClient) get(ctx context.Context, path string, limit int64) ([]byte, error) {
	code, data, err := c.send(ctx, http.MethodGet, path, nil, limit)
	if err != nil {
		return nil, err
	}
	switch code {
	case http.StatusOK:
		return data, nil
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return nil, fmt.Errorf("%w: the evidence listener answered HTTP %d", ErrEndpointUnavailable, code)
	}
	return nil, errors.New("httpsboot: the evidence listener answered HTTP " + strconv.Itoa(code))
}

var _ WindowAPI = (*EvidenceClient)(nil)

// windowError maps a refused window request to the contract's errors, and
// 501 to ErrInstallsOff. refusal is the answer's RefusalHeader, which tells
// a missing or different burn-in image, and a different installer, from the
// other 501 and 503 answers. body tells a bootstrap digest mismatch from the
// other 400 answers. 502, 503 and 504 are ErrEndpointUnavailable: the
// endpoint, or something in front of it, could not answer, which says
// nothing about the window. An open for another image than the process
// serves is 503 too, because another process may serve it: its error is
// both ErrEndpointUnavailable and ErrInstallerImage or ErrBurnInImage.
func windowError(code int, refusal string, body []byte) error {
	switch {
	case code == http.StatusBadRequest && refusal == "" && strings.TrimSpace(string(body)) == BootstrapMismatchMessage:
		return ErrBootstrapMismatch
	case code == http.StatusNotImplemented && refusal == RefusalNoBurnInImage:
		return ErrBurnInOff
	case code == http.StatusServiceUnavailable && refusal == RefusalOtherBurnInImage:
		return fmt.Errorf("%w: %w", ErrEndpointUnavailable, ErrBurnInImage)
	case code == http.StatusServiceUnavailable && refusal == RefusalOtherInstaller:
		return fmt.Errorf("%w: %w", ErrEndpointUnavailable, ErrInstallerImage)
	case code == http.StatusServiceUnavailable && refusal == RefusalOtherLoader:
		return fmt.Errorf("%w: %w", ErrEndpointUnavailable, ErrLoaderImage)
	case code == http.StatusBadGateway || code == http.StatusServiceUnavailable || code == http.StatusGatewayTimeout:
		return fmt.Errorf("%w: the evidence listener answered HTTP %d", ErrEndpointUnavailable, code)
	}
	switch code {
	case http.StatusConflict:
		return ErrWindowConflict
	case http.StatusUnauthorized, http.StatusForbidden:
		return ErrWindowDenied
	case http.StatusBadRequest:
		return ErrWindowInvalid
	case http.StatusNotImplemented:
		return ErrInstallsOff
	}
	return errors.New("httpsboot: the evidence listener answered HTTP " + strconv.Itoa(code))
}

// OpenWindow PUTs the request and returns the window's status and boot
// secret. A request that does not validate is refused before anything is
// sent. A burn-in request, one whose Kind is WindowKindBurnIn, opens a
// burn-in window: ErrBurnInOff and ErrBurnInImage say the endpoint has no
// burn-in image or another one, and an endpoint from before burn-in windows
// answers ErrWindowInvalid. ErrEndpointUnavailable says the endpoint could
// not answer; the same request may be sent again, and an open that did land
// is answered with its window.
func (c *EvidenceClient) OpenWindow(ctx context.Context, key string, request OpenRequest) (OpenedWindow, error) {
	if err := request.Validate(key); err != nil {
		return OpenedWindow{}, fmt.Errorf("%w: %v", ErrWindowInvalid, err)
	}
	body, err := json.Marshal(request)
	if err != nil {
		return OpenedWindow{}, fmt.Errorf("%w: the request does not encode", ErrWindowInvalid)
	}
	code, data, refusal, err := c.sendRefusable(ctx, http.MethodPut, EvidenceWindowPath(key), body, MaxWindowStatusBytes)
	if err != nil {
		return OpenedWindow{}, err
	}
	if code != http.StatusOK {
		return OpenedWindow{}, windowError(code, refusal, data)
	}
	opened, err := DecodeOpenedWindow(bytes.NewReader(data))
	if err != nil {
		return OpenedWindow{}, err
	}
	if opened.Operation != request.Operation || opened.Fence != request.Fence {
		return OpenedWindow{}, errors.New("httpsboot: the endpoint answered for another operation")
	}
	if request.RequireDiskBoot && opened.ReportPhase != ReportPhasePending && opened.ReportPhase != ReportPhaseDiskBoot {
		return OpenedWindow{}, errors.New("httpsboot: the endpoint did not gate first-boot reports on disk boot")
	}
	if got := cmp.Or(opened.Kind, WindowKindInstall); got != request.kind() {
		return OpenedWindow{}, errors.New("httpsboot: the endpoint answered with a window of another kind")
	}
	return opened, nil
}

// Window reads a window's status; found is false when the endpoint has none.
// An endpoint that could not answer is ErrEndpointUnavailable, never a
// window that is not found.
func (c *EvidenceClient) Window(ctx context.Context, key string) (WindowStatus, bool, error) {
	if !ValidWindowKey(key) {
		return WindowStatus{}, false, ErrWindowInvalid
	}
	code, data, err := c.send(ctx, http.MethodGet, EvidenceWindowPath(key), nil, MaxWindowStatusBytes)
	switch {
	case err != nil:
		return WindowStatus{}, false, err
	case code == http.StatusNotFound:
		return WindowStatus{}, false, nil
	case code != http.StatusOK:
		return WindowStatus{}, false, windowError(code, "", nil)
	}
	status, err := DecodeWindowStatus(bytes.NewReader(data))
	if err != nil {
		return WindowStatus{}, false, fmt.Errorf("%w: %w", ErrWindowUnreadable, err)
	}
	return status, true, nil
}

func (c *EvidenceClient) ConfirmDiskBoot(ctx context.Context, key string, confirmation DiskBootConfirmation) error {
	return c.windowAction(ctx, key, EvidenceDiskBootSuffix, confirmation)
}

const closeOwnedSuffix = "/close-owned"

func (c *EvidenceClient) CloseOwnedWindow(ctx context.Context, key string, owner DiskBootConfirmation) error {
	return c.windowAction(ctx, key, closeOwnedSuffix, owner)
}

// AuthorizeErase authorizes the erase an erase window's installer reported
// ready.
func (c *EvidenceClient) AuthorizeErase(ctx context.Context, key string, authorization EraseAuthorization) error {
	if WindowKey(authorization.Operation) != key {
		return ErrWindowInvalid
	}
	return c.postAction(ctx, key, EvidenceAuthorizeEraseSuffix, authorization)
}

func (c *EvidenceClient) windowAction(ctx context.Context, key, suffix string, confirmation DiskBootConfirmation) error {
	if WindowKey(confirmation.Operation) != key {
		return ErrWindowInvalid
	}
	return c.postAction(ctx, key, suffix, confirmation)
}

func (c *EvidenceClient) postAction(ctx context.Context, key, suffix string, action any) error {
	if !ValidWindowKey(key) {
		return ErrWindowInvalid
	}
	body, err := json.Marshal(action)
	if err != nil {
		return err
	}
	code, _, err := c.send(ctx, http.MethodPost, EvidenceWindowPath(key)+suffix, body, 1024)
	if err != nil {
		return err
	}
	if code != http.StatusNoContent {
		return windowError(code, "", nil)
	}
	return nil
}

// CloseWindow closes a window; a closed or unknown one is already closed.
func (c *EvidenceClient) CloseWindow(ctx context.Context, key string) error {
	if !ValidWindowKey(key) {
		return ErrWindowInvalid
	}
	code, _, err := c.send(ctx, http.MethodPost, EvidenceWindowClosePath(key), nil, 1<<10)
	switch {
	case err != nil:
		return err
	case code != http.StatusOK && code != http.StatusNoContent:
		return windowError(code, "", nil)
	}
	return nil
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

// BurnInDigest reads the digest of the burn-in image the process that answers
// serves as its own, or "" when it has none or is too old to say.
func (c *EvidenceClient) BurnInDigest(ctx context.Context) (string, error) {
	snapshot, err := c.Deliveries(ctx)
	if err != nil {
		return "", err
	}
	if digest := snapshot.BurnInSHA256SUMS; digest != "" && !validDigest(digest) {
		return "", errors.New("httpsboot: the endpoint's burn-in digest is not sha256:<hex>")
	}
	return snapshot.BurnInSHA256SUMS, nil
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

// HoldsLoader fetches the loader with the digest from the process that
// answers and checks the bytes against it. A process that does not hold the
// loader answers ErrLoaderImage, and one whose build has no such route
// answers 404, which is ErrOlderEndpoint. Both are also
// ErrEndpointUnavailable: during a rollout another process may hold the
// loader. A current endpoint answers 404 only for a digest that is not
// sha256:<hex>, which is refused here before it is sent.
func (c *EvidenceClient) HoldsLoader(ctx context.Context, digest string) error {
	if !validDigest(digest) {
		return errors.New("httpsboot: the loader digest is not sha256:<hex>")
	}
	code, data, refusal, err := c.sendRefusable(ctx, http.MethodGet, EvidenceLoadersPrefix+digest, nil, 16<<20)
	switch {
	case err != nil:
		return err
	case code == http.StatusNotFound:
		return fmt.Errorf("%w: %w", ErrEndpointUnavailable, ErrOlderEndpoint)
	case code != http.StatusOK:
		return windowError(code, refusal, nil)
	case Digest(data) != digest:
		return errors.New("httpsboot: the endpoint answered with another loader than the digest names")
	}
	return nil
}

// Correlation is what one boot delivered, from records after a baseline.
type Correlation struct {
	LoaderAt    time.Time
	LoaderBytes int64
	MarkerAt    time.Time
	MarkerMAC   string
	// Lost means another process answered than the one the baseline came
	// from, or the service restarted or dropped records after the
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
