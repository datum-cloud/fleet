// Package redfish implements a Redfish provisioning executor for one site.
//
// It drives exact enrolled ComputerSystems through standard Redfish requests:
// service-root discovery, ComputerSystem.Reset and a one-time boot source
// override. It holds no hypervisor credential and never shells out. The local
// acceptance runs it against the DMTF Redfish Interface Emulator with a
// lab-only libvirt adapter (hack/redfish-lab); that adapter is not part of
// this package. See docs/operations/redfish-lab.md for what is verified and
// what remains hardware-unqualified.
//
// Redfish requests, schema decoding and collection paging use gofish. Fleet
// issues every mutation itself as one request: gofish's SetBoot (a second
// PATCH to the Settings resource on failure) and Reset (a resend without
// If-Match on 412) are deliberately not used.
package redfish

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/stmcginnis/gofish"
	"github.com/stmcginnis/gofish/schemas"
)

const maxBody = 1 << 20

var (
	// ErrUnauthorized matches a BMC request denied with HTTP 401 or 403.
	ErrUnauthorized = errors.New("redfish: credential rejected")
	// ErrUnsupported means a required action or value is not advertised.
	ErrUnsupported = errors.New("redfish: required capability not advertised")
	// ErrIdentity means the enrolled System is not exactly present.
	ErrIdentity = errors.New("redfish: enrolled system identity not matched exactly")
	// ErrPrecondition means the BMC refused a mutation's If-Match. It is not
	// retried without the precondition; the caller observes and decides.
	ErrPrecondition = errors.New("redfish: System changed since it was observed")
)

// Client is a minimal Redfish client over gofish. Its transport admits only
// /redfish/v1 paths on the configured endpoint, never follows redirects or an
// environment proxy, and bounds every response body.
type Client struct {
	config gofish.ClientConfig
	mu     sync.Mutex
	api    *gofish.APIClient
	// power is the System's power state as Observe last read it. Reset
	// forgets it, so it is never older than the client's last power command.
	powerMu sync.Mutex
	power   *observedPower
}

type observedPower struct {
	state string
	at    time.Time
}

// LastPower returns the System's power state as Observe last read it, and
// when, unless a Reset was sent since.
func (c *Client) LastPower() (string, time.Time, bool) {
	c.powerMu.Lock()
	defer c.powerMu.Unlock()
	if c.power == nil {
		return "", time.Time{}, false
	}
	return c.power.state, c.power.at, true
}

func (c *Client) remember(power *observedPower) {
	c.powerMu.Lock()
	defer c.powerMu.Unlock()
	c.power = power
}

// ParseEndpoint accepts only an http(s)://IPv4:port BMC endpoint without path
// or query, and returns its canonical form.
func ParseEndpoint(endpoint string) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("redfish endpoint must be http(s)://IPv4:port")
	}
	port, err := strconv.Atoi(u.Port())
	ip := net.ParseIP(u.Hostname())
	if ip == nil || ip.To4() == nil || err != nil || port < 1 || port > 65535 {
		return "", errors.New("redfish endpoint must be http(s)://IPv4:port")
	}
	return u.Scheme + "://" + ip.To4().String() + ":" + strconv.Itoa(port), nil
}

// NewClient accepts only an endpoint ParseEndpoint accepts. It performs no
// request until first use.
func NewClient(endpoint, user, password string, timeout time.Duration) (*Client, error) {
	endpoint, err := ParseEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	return newClient(endpoint, user, password, timeout, nil, nil)
}

// newClient builds the guarded client for a canonical endpoint. A nil
// tlsConfig keeps the system trust store.
// Dial opens the TCP connection to a BMC. TLS, and so the pin, still runs
// end to end over whatever it returns.
type Dial func(ctx context.Context, network, address string) (net.Conn, error)

func newClient(endpoint, user, password string, timeout time.Duration, tlsConfig *tls.Config, dial Dial) (*Client, error) {
	u, _ := url.Parse(endpoint)
	if user == "" || password == "" || strings.ContainsAny(user, ":\r\n") || strings.ContainsAny(password, "\r\n") {
		return nil, errors.New("redfish credential must be a nonempty single-line username and password")
	}
	if timeout <= 0 {
		return nil, errors.New("redfish client requires a positive timeout")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	if dial != nil {
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if network != "tcp" || addr != u.Host {
				return nil, errors.New("redfish: unexpected TCP destination")
			}
			return dial(ctx, network, addr)
		}
	}
	if tlsConfig != nil {
		transport.TLSClientConfig = tlsConfig
	}
	guarded := guard{scheme: u.Scheme, host: u.Host, next: transport}
	if tlsConfig != nil && u.Scheme == "https" {
		guarded.authenticateRoot = func(request *http.Request) { request.SetBasicAuth(user, password) }
	}
	return &Client{config: gofish.ClientConfig{
		Endpoint: u.Scheme + "://" + u.Host, Username: user, Password: password,
		// Basic authentication: creating a session would itself be a BMC
		// mutation with its own lifetime and cleanup.
		BasicAuth: true, NoModifyTransport: true,
		HTTPClient: &http.Client{Timeout: timeout, Transport: guarded,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}}, nil
}

// SetUserAgent makes every request this client sends carry userAgent, so a
// lab BMC's audit can tell its requests from another reader's. Without it the
// client sends gofish's default. It must be called before the first request.
func (c *Client) SetUserAgent(userAgent string) error {
	if userAgent == "" || len(userAgent) > 128 || strings.ContainsFunc(userAgent, func(r rune) bool { return r < 0x20 || r > 0x7e }) {
		return errors.New("redfish: a user agent must be 1 to 128 printable ASCII characters")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.api != nil {
		return errors.New("redfish: the user agent must be set before the first request")
	}
	httpClient := *c.config.HTTPClient
	g := httpClient.Transport.(guard)
	g.userAgent = userAgent
	httpClient.Transport = g
	c.config.HTTPClient = &httpClient
	return nil
}

func anonymousRegistryPath(p string) bool {
	name, ok := strings.CutPrefix(p, "/registries/")
	if !ok || !strings.HasSuffix(name, ".json") || strings.Contains(name, "..") || len(name) > 128 {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func cleanPath(p string) (string, error) {
	if (p != "/redfish/v1" && !strings.HasPrefix(p, "/redfish/v1/")) || strings.Contains(p, "..") || strings.ContainsAny(p, "?#\\ ") {
		return "", fmt.Errorf("%w: unexpected resource path", ErrIdentity)
	}
	return strings.TrimSuffix(p, "/"), nil
}

// guard is the only path from gofish to the network. A link the BMC returns
// cannot direct a request to another host or outside /redfish/v1, and a
// mutation cannot carry a query.
type guard struct {
	scheme, host     string
	userAgent        string
	authenticateRoot func(*http.Request)
	next             http.RoundTripper
}

// CloseIdleConnections closes the transport's idle connections, so the
// next request opens a new one and checks the pin again.
func (g guard) CloseIdleConnections() {
	if closer, ok := g.next.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

// CloseIdleConnections closes the client's idle connections. A long-lived
// caller that replaces the client calls it on the old one, so no connection
// to the BMC stays open behind it.
func (c *Client) CloseIdleConnections() {
	if c.config.HTTPClient != nil {
		c.config.HTTPClient.CloseIdleConnections()
	}
}

func (g guard) RoundTrip(r *http.Request) (*http.Response, error) {
	u := r.URL
	allowed, _ := r.Context().Value(registryFetch{}).(bool)
	anonymous := allowed && r.Method == http.MethodGet && u.RawQuery == "" && anonymousRegistryPath(u.Path)
	if _, err := cleanPath(u.Path); (err != nil && !anonymous) || u.Scheme != g.scheme || u.Host != g.host || u.User != nil || u.Fragment != "" || (u.RawQuery != "" && r.Method != http.MethodGet) {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, fmt.Errorf("%w: unexpected resource path", ErrIdentity)
	}
	r = r.Clone(r.Context())
	if anonymous {
		r.Header.Del("Authorization")
		r.Header.Del("X-Auth-Token")
	}
	if g.authenticateRoot != nil && r.Context().Value(anonymousRead{}) == nil && r.Method == http.MethodGet && strings.TrimSuffix(u.Path, "/") == "/redfish/v1" && r.Header.Get("Authorization") == "" {
		g.authenticateRoot(r)
	}
	r.Header.Set("OData-Version", "4.0")
	if g.userAgent != "" {
		r.Header.Set("User-Agent", g.userAgent)
	}
	resp, err := g.next.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	limit := int64(maxBody)
	if larger, ok := r.Context().Value(bodyLimit{}).(int64); ok && larger > limit {
		limit = larger
	}
	resp.Body = &bounded{ReadCloser: resp.Body, left: limit}
	return resp, nil
}

// bodyLimit raises the response bound for the requests of one context.
type bodyLimit struct{}

type registryFetch struct{}

func withRegistryFetch(ctx context.Context) context.Context {
	return context.WithValue(ctx, registryFetch{}, true)
}

func withBodyLimit(ctx context.Context, limit int64) context.Context {
	return context.WithValue(ctx, bodyLimit{}, limit)
}

type bounded struct {
	io.ReadCloser
	left int64
}

func (b *bounded) Read(p []byte) (int, error) {
	if b.left <= 0 {
		return 0, errors.New("redfish: response exceeds size bound")
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.ReadCloser.Read(p)
	b.left -= int64(n)
	return n, err
}

// Status is a non-2xx Redfish response.
type Status struct{ Code int }

func (s Status) Error() string { return "redfish: HTTP " + strconv.Itoa(s.Code) }

func (s Status) Is(target error) bool {
	return target == ErrUnauthorized && (s.Code == http.StatusUnauthorized || s.Code == http.StatusForbidden)
}

// classify reduces a gofish error to Fleet's outcome classes. The result
// never carries a URL, header or response body.
func classify(err error) error {
	var coll *schemas.CollectionError
	if errors.As(err, &coll) {
		var worst error
		for _, e := range coll.Failures {
			e = classify(e)
			if worst == nil || errors.Is(e, ErrIdentity) || (errors.Is(e, ErrUnauthorized) && !errors.Is(worst, ErrIdentity)) {
				worst = e
			}
		}
		return worst
	}
	var rf *schemas.Error
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrPinMismatch):
		return ErrPinMismatch
	case errors.Is(err, ErrIdentity):
		return fmt.Errorf("%w: unexpected resource path", ErrIdentity)
	case errors.As(err, &rf) && rf.HTTPReturnedStatusCode == http.StatusPreconditionFailed:
		return ErrPrecondition
	case errors.As(err, &rf) && rf.HTTPReturnedStatusCode != 0:
		return Status{rf.HTTPReturnedStatusCode}
	}
	// Transport failure, unreadable or oversized response, or a body gofish
	// cannot decode as the expected schema.
	if errors.Is(readError(err), ErrNoReply) {
		return errTimedOut{}
	}
	var request *url.Error
	var network net.Error
	if errors.As(err, &request) || errors.As(err, &network) {
		return errNoAnswer{}
	}
	return errTransport
}

// systemUnanswered is the 5xx a BMC answers a read of the System with, as one
// that stopped answering for its host does.
type systemUnanswered struct{ err error }

func (s systemUnanswered) Error() string { return s.err.Error() }
func (s systemUnanswered) Unwrap() error { return s.err }

// systemRead marks the classified error of a read of the System itself.
func systemRead(err error) error {
	var status Status
	if errors.As(err, &status) && status.Code >= 500 && status.Code != http.StatusNotImplemented {
		return systemUnanswered{err}
	}
	return err
}

// Unanswered reports an error of a BMC that did not answer, or did not answer
// for its System. A 5xx to any other request does not count, and neither does
// a reply that is too large or that cannot be decoded: the BMC answered.
func Unanswered(err error) bool {
	var system systemUnanswered
	var silent errNoAnswer
	var late errTimedOut
	return errors.As(err, &system) || errors.As(err, &silent) || errors.As(err, &late) || errors.Is(err, ErrNoReply)
}

var errTransport = errors.New("redfish: transport failure or unreadable response")

// errNoAnswer is the errTransport of a request that got no response, such as
// one whose connection was refused or reset.
type errNoAnswer struct{}

func (errNoAnswer) Error() string { return errTransport.Error() }
func (errNoAnswer) Unwrap() error { return errTransport }

// errTimedOut is the errTransport of a request the BMC did not answer in time.
type errTimedOut struct{}

func (errTimedOut) Error() string { return errTransport.Error() }
func (errTimedOut) Unwrap() error { return errTransport }

// connect reads the service root once and binds the
// stateless basic-auth client to each call's context.
func (c *Client) connect(ctx context.Context) (*gofish.APIClient, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.api == nil {
		api, err := gofish.ConnectContext(ctx, c.config)
		if err != nil {
			return nil, classify(err)
		}
		c.api = api
	}
	return c.api.WithContext(ctx), nil
}

func contains[T ~string](list []T, v string) bool {
	for _, x := range list {
		if string(x) == v {
			return true
		}
	}
	return false
}

// System is the discovered, retained identity and capability of one target.
type System struct {
	Path        string   `json:"path"`
	ID          string   `json:"id"`
	UUID        string   `json:"uuid"`
	ResetTarget string   `json:"resetTarget"`
	ResetTypes  []string `json:"resetTypes"`
	BootTargets []string `json:"bootTargets"`
	// BootMode is the System's BootSourceOverrideMode as a firmware mode,
	// UEFI or BIOS. Empty when it reports neither: the property is the
	// override's mode, and a BMC may report none while no override is set.
	BootMode string `json:"bootMode,omitempty"`
	// noOnce records that the System does not offer a one-time override.
	noOnce       bool
	qualifiedPXE bool
	uefiOverride bool
	// overrideModes is the BootSourceOverrideMode@Redfish.AllowableValues
	// list, nil when the System reports none.
	overrideModes []string
}

func (s System) ExplicitPXEOnce() bool { return s.qualifiedPXE }

// OffersOnce reports whether the System offers a one-time boot override.
func (s System) OffersOnce() bool { return !s.noOnce }

// OffersUEFIOverride reports whether a boot override can be armed in UEFI
// mode: the System reports UEFI, or reports no mode and lists UEFI among
// the modes it allows. A reported Legacy is never one.
func (s System) OffersUEFIOverride() bool { return s.uefiOverride }

// Power is one observation of a System's power and boot override state.
type Power struct {
	State           string `json:"state"`
	OverrideEnabled string `json:"overrideEnabled"`
	OverrideTarget  string `json:"overrideTarget"`
	// LastResetTime is when the BMC reports the System last came out of a
	// reset. It is zero when the BMC reports none or an unreadable time.
	LastResetTime       time.Time `json:"lastResetTime,omitzero"`
	ResetTimeUnreadable bool      `json:"resetTimeUnreadable,omitempty"`
	etag                string
	// mode is the BootSourceOverrideMode the System reports, sent back with
	// a boot override: some BMCs refuse an override that omits it.
	mode string
}

// resetAction holds the annotations gofish decodes into unexported fields.
type resetAction struct {
	Actions struct {
		Reset struct {
			Target  string   `json:"target"`
			Info    string   `json:"@Redfish.ActionInfo"`
			Allowed []string `json:"ResetType@Redfish.AllowableValues"`
		} `json:"#ComputerSystem.Reset"`
	}
	Boot struct {
		Targets []string  `json:"BootSourceOverrideTarget@Redfish.AllowableValues"`
		Enabled *[]string `json:"BootSourceOverrideEnabled@Redfish.AllowableValues"`
		Modes   []string  `json:"BootSourceOverrideMode@Redfish.AllowableValues"`
	}
}

// Discover is Identify followed by the install and cleanup capability
// checks: On, ForceOff, Pxe and Hdd must be advertised, and a one-time boot
// override offered.
func (c *Client) Discover(ctx context.Context, t Target) (System, error) {
	sys, err := c.Identify(ctx, t)
	if err != nil {
		return System{}, err
	}
	for _, need := range []string{"On", "ForceOff"} {
		if !contains(sys.ResetTypes, need) {
			return System{}, fmt.Errorf("%w: ResetType %s", ErrUnsupported, need)
		}
	}
	for _, need := range []string{"Pxe", "Hdd"} {
		if !contains(sys.BootTargets, need) {
			return System{}, fmt.Errorf("%w: boot override target %s", ErrUnsupported, need)
		}
	}
	if sys.noOnce {
		return System{}, fmt.Errorf("%w: one-time boot override", ErrUnsupported)
	}
	return sys, nil
}

// Identify walks the service root to the enrolled System and reads what it
// offers. Every member of the Systems collection, across all pages, must be
// read: exactly one must carry the enrolled UUID, and it must have the
// enrolled Id; a member with the enrolled Id but another UUID is a renumbered
// or swapped target. The reset target and ActionInfo must belong to that
// System. It requires no capability, so each caller checks what it uses. It
// issues GETs only.
func (c *Client) Identify(ctx context.Context, t Target) (System, error) {
	api, err := c.connect(ctx)
	if err != nil {
		return System{}, err
	}
	// gofish keeps the Systems link unexported; read the root once more to
	// validate it, then walk exactly that collection.
	resp, err := api.Get(schemas.DefaultServiceRoot)
	var root struct {
		Systems struct {
			ID string `json:"@odata.id"`
		}
	}
	if err == nil {
		err = json.NewDecoder(resp.Body).Decode(&root)
	}
	schemas.DeferredCleanupHTTPResponse(resp)
	if err != nil {
		return System{}, classify(err)
	}
	if root.Systems.ID == "" {
		return System{}, fmt.Errorf("%w: service root has no Systems collection", ErrUnsupported)
	}
	collection, err := cleanPath(root.Systems.ID)
	if err != nil {
		return System{}, err
	}
	members, err := schemas.GetCollectionObjects[schemas.ComputerSystem](api, collection)
	if err != nil {
		// A partially read collection cannot prove the UUID is unique.
		return System{}, classify(err)
	}
	var found []*schemas.ComputerSystem
	for _, s := range members {
		p, err := cleanPath(s.ODataID)
		if err != nil || !strings.HasPrefix(p, collection+"/") {
			return System{}, fmt.Errorf("%w: system member outside the collection", ErrIdentity)
		}
		if strings.EqualFold(s.UUID, t.SystemUUID) {
			found = append(found, s)
		} else if s.ID == t.SystemID {
			return System{}, fmt.Errorf("%w: enrolled Id reports another UUID", ErrIdentity)
		}
	}
	if len(found) != 1 || found[0].ID != t.SystemID {
		return System{}, fmt.Errorf("%w: %d members carry the enrolled UUID", ErrIdentity, len(found))
	}
	s := found[0]
	sys := System{ID: t.SystemID, UUID: t.SystemUUID}
	sys.Path, _ = cleanPath(s.ODataID)
	var raw resetAction
	if err := json.Unmarshal(s.RawData, &raw); err != nil {
		return System{}, classify(err)
	}
	if sys.ResetTarget, sys.ResetTypes, _, err = resetTypes(api, sys.Path, raw); err != nil {
		return System{}, err
	}
	for _, b := range s.Boot.AllowableBootSourceOverrideTargetValues {
		sys.BootTargets = append(sys.BootTargets, string(b))
	}
	sys.noOnce = raw.Boot.Enabled != nil && !contains(*raw.Boot.Enabled, "Once")
	sys.qualifiedPXE = raw.Boot.Enabled != nil && contains(*raw.Boot.Enabled, "Once") && contains(raw.Boot.Targets, "Pxe")
	sys.UUID = s.UUID
	switch s.Boot.BootSourceOverrideMode {
	case "UEFI":
		sys.BootMode = "UEFI"
	case "Legacy":
		sys.BootMode = "BIOS"
	}
	sys.uefiOverride = uefiOverride(string(s.Boot.BootSourceOverrideMode), raw.Boot.Modes)
	sys.overrideModes = raw.Boot.Modes
	return sys, nil
}

// uefiOverride reports an override mode of UEFI, or none reported by a
// System that allows UEFI.
func uefiOverride(mode string, allowed []string) bool {
	return mode == "UEFI" || (mode == "" && contains(allowed, "UEFI"))
}

func observe(api *gofish.APIClient, sys System) (Power, error) {
	s, err := schemas.GetObject[schemas.ComputerSystem](api, sys.Path)
	if err != nil {
		return Power{}, systemRead(classify(err))
	}
	if s.ID != sys.ID || !strings.EqualFold(s.UUID, sys.UUID) {
		return Power{}, fmt.Errorf("%w: retained System path changed identity", ErrIdentity)
	}
	lastReset, unreadable := resetTime(s.LastResetTime)
	return Power{State: string(s.PowerState), OverrideEnabled: string(s.Boot.BootSourceOverrideEnabled),
		OverrideTarget: string(s.Boot.BootSourceOverrideTarget), LastResetTime: lastReset, ResetTimeUnreadable: unreadable, etag: s.ODataEtag, mode: string(s.Boot.BootSourceOverrideMode)}, nil
}

// Observe reads the retained System again and re-checks its identity.
func (c *Client) Observe(ctx context.Context, sys System) (Power, error) {
	api, err := c.connect(ctx)
	if err != nil {
		return Power{}, err
	}
	power, err := observe(api, sys)
	if err == nil {
		c.remember(&observedPower{state: power.State, at: time.Now()})
	}
	return power, err
}

// SetBootOnce observes the System, sends exactly one PATCH of the one-time
// boot override (conditional on the observed ETag when the BMC provides one,
// and carrying the boot mode the System reports), and reads it back. A refused precondition is returned, not retried.
func (c *Client) SetBootOnce(ctx context.Context, sys System, target string) error {
	if !contains(sys.BootTargets, target) {
		return fmt.Errorf("%w: boot override target %s", ErrUnsupported, target)
	}
	api, err := c.connect(ctx)
	if err != nil {
		return err
	}
	before, err := observe(api, sys)
	if err != nil {
		return err
	}
	headers := map[string]string{}
	if before.etag != "" {
		headers["If-Match"] = before.etag
	}
	boot := map[string]string{"BootSourceOverrideTarget": target, "BootSourceOverrideEnabled": "Once"}
	// The System's own boot mode goes with the override, unchanged. Some
	// BMCs, AMI MegaRAC among them, answer 400 to an override without it. A
	// mode the System does not list as allowed is left out, as before.
	if before.mode != "" && (sys.overrideModes == nil || contains(sys.overrideModes, before.mode)) {
		boot["BootSourceOverrideMode"] = before.mode
	}
	resp, err := api.PatchWithHeaders(sys.Path, map[string]any{"Boot": boot}, headers)
	schemas.DeferredCleanupHTTPResponse(resp)
	if err != nil {
		return classify(err)
	}
	p, err := observe(api, sys)
	if err != nil {
		return err
	}
	if p.OverrideTarget != target || p.OverrideEnabled != "Once" {
		return errors.New("redfish: boot override not observed after PATCH")
	}
	return nil
}

// Reset posts exactly one ComputerSystem.Reset to the discovered action
// target. HTTP success, including 202 with a task monitor, is not evidence of
// the effect; callers observe the System.
func (c *Client) Reset(ctx context.Context, sys System, kind string) error {
	if !contains(sys.ResetTypes, kind) {
		return fmt.Errorf("%w: ResetType %s", ErrUnsupported, kind)
	}
	api, err := c.connect(ctx)
	if err != nil {
		return err
	}
	c.remember(nil)
	resp, err := api.PostWithHeaders(sys.ResetTarget, map[string]string{"ResetType": kind}, nil)
	schemas.DeferredCleanupHTTPResponse(resp)
	return classify(err)
}

var resetTimeLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02T15:04:05.999999999-0700",
	"2006-01-02T15:04:05.999999999",
}

func resetTime(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, false
	}
	for _, layout := range resetTimeLayouts {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed.UTC(), false
		}
	}
	return time.Time{}, true
}
