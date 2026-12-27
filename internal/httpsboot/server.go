// Package httpsboot serves one pinned UEFI loader over HTTPS to firmware,
// records what it delivered, and lets the site worker read those records
// over an authenticated listener. With installs turned on it also serves the
// install windows the worker opens: a per-window iPXE script, the installer
// kernel and initrd, a config for the window's one server, and the
// installer's and the installed OS's reports. With a burn-in image it serves
// burn-in windows the same way: that image, its config, its statuses and its
// one verdict. It has no HTTP listener.
package httpsboot

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// LoaderPath is the only path firmware is armed with.
	LoaderPath = "/boot/v1/ipxe.efi"
	// MarkerPrefix is followed by the MAC the loader booted from, as iPXE's
	// ${netX/mac:hexhyp}.
	MarkerPrefix = "/boot/v1/ran/"
	// EvidencePath and EvidenceLoaderPath are served on the evidence
	// listener only.
	EvidencePath       = "/evidence/v1/deliveries"
	EvidenceLoaderPath = "/evidence/v1/loader"
	// EvidenceLoadersPrefix is followed by a loader's "sha256:<hex>" digest.
	// The answer is that loader when the process holds it, and 503 with
	// RefusalOtherLoader when it does not.
	EvidenceLoadersPrefix = "/evidence/v1/loaders/"

	RouteLoaderHead = "loader-head"
	RouteLoader     = "loader"
	RouteMarker     = "marker"
	RouteOther      = "other"

	maxRecords = 512
	// markerLookback is how old a marker may be for its window to be looked up
	// again. A store forgets ended windows only after many later ones.
	markerLookback = 10 * time.Minute
	// MinTokenLength is the shortest evidence bearer accepted.
	MinTokenLength = 32
)

var markerMAC = regexp.MustCompile(`^[0-9a-f]{2}(-[0-9a-f]{2}){5}$`)

// Delivery is one request the boot listener answered. It never holds a URL,
// query, header or body.
type Delivery struct {
	Seq      uint64    `json:"seq"`
	At       time.Time `json:"at"`
	Route    string    `json:"route"`
	Source   string    `json:"source"`
	MAC      string    `json:"mac,omitempty"`
	Bytes    int64     `json:"bytes"`
	Complete bool      `json:"complete"`
	// site is the site of the window the request was answered from, or, for
	// a marker, of the live window that holds its MAC.
	site string
	// open is true for a marker whose MAC no live window holds, which every
	// caller may read.
	open bool
	// unknown is true for a marker whose window could not be looked up when it
	// was fetched. The next reads of the evidence look again.
	unknown bool
}

// Snapshot is the evidence listener's answer. Instance changes on every
// start, so a reader can tell lost records from absent ones. Next is the
// sequence the next record will get; records before First were dropped.
type Snapshot struct {
	Instance     string `json:"instance"`
	LoaderSHA256 string `json:"loaderSHA256"`
	// BurnInSHA256SUMS is the digest a burn-in plan pins to run the process's
	// own burn-in image. It is empty when the process has none, and from a
	// build that predates the field.
	BurnInSHA256SUMS string     `json:"burnInSHA256SUMS,omitempty"`
	First            uint64     `json:"first"`
	Next             uint64     `json:"next"`
	Deliveries       []Delivery `json:"deliveries"`
}

// Server holds the loader and the delivery records.
type Server struct {
	loader []byte
	digest string
	// loaders is every loader the process holds by its digest: the current
	// one, and those of the earlier generations its image carries.
	loaders  map[string][]byte
	instance string
	now      func() time.Time
	log      func(Delivery)

	installs *installs

	mu      sync.Mutex
	records []Delivery
	next    uint64
}

// Option configures a Server.
type Option func(*Server) error

// Digest is the "sha256:<hex>" digest of data: of the loader file, or of an
// installer's or a burn-in image's SHA256SUMS.
func Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// NewServer refuses a loader whose SHA-256 is not wantDigest
// ("sha256:<hex>"). It takes no source list: the loader is public, and an
// install window learns its one source from the first GET of its loader
// URL, which carries the window's boot secret.
func NewServer(loader []byte, wantDigest string, now func() time.Time, log func(Delivery), options ...Option) (*Server, error) {
	if len(loader) == 0 || Digest(loader) != wantDigest {
		return nil, errors.New("httpsboot: the loader does not have the pinned digest")
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	if now == nil {
		now = time.Now
	}
	if log == nil {
		log = func(Delivery) {}
	}
	s := &Server{loader: loader, digest: wantDigest, loaders: map[string][]byte{wantDigest: loader}, instance: hex.EncodeToString(id[:]), now: now, log: log, next: 1}
	for _, option := range options {
		if err := option(s); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// WithEarlierLoaders makes the server hold the loaders of earlier
// generations next to its own. Firmware armed with the constant loader URL
// is always served the current loader; a window is served the loader whose
// digest its open named when the process holds it, and the evidence listener
// answers for each loader held.
func WithEarlierLoaders(loaders ...[]byte) Option {
	return func(s *Server) error {
		for _, loader := range loaders {
			if len(loader) == 0 {
				return errors.New("httpsboot: an earlier loader is empty")
			}
			s.loaders[Digest(loader)] = loader
		}
		return nil
	}
}

// LoaderDigests are the digests of the loaders the server holds, the
// current one first and the others in order.
func (s *Server) LoaderDigests() []string {
	earlier := make([]string, 0, len(s.loaders))
	for digest := range s.loaders {
		if digest != s.digest {
			earlier = append(earlier, digest)
		}
	}
	slices.Sort(earlier)
	return append([]string{s.digest}, earlier...)
}

// Instance changes on every start.
func (s *Server) Instance() string { return s.instance }

func (s *Server) record(d Delivery) {
	s.mu.Lock()
	d.Seq, d.At = s.next, s.now().UTC()
	s.next++
	s.records = append(s.records, d)
	if len(s.records) > maxRecords {
		s.records = s.records[len(s.records)-maxRecords:]
	}
	s.mu.Unlock()
	s.log(d)
}

// Snapshot returns a copy of the records.
func (s *Server) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	first := s.next
	if len(s.records) > 0 {
		first = s.records[0].Seq
	}
	snapshot := Snapshot{Instance: s.instance, LoaderSHA256: s.digest, First: first, Next: s.next, Deliveries: append([]Delivery(nil), s.records...)}
	if s.installs != nil && s.installs.options.BurnIn != nil {
		snapshot.BurnInSHA256SUMS = s.installs.options.BurnIn.Digest
	}
	return snapshot
}

// snapshotFor is Snapshot without the records of other callers' windows. The
// diagnostic's records are in every answer: its URL names no window. So is a
// marker, unless a live window holds its MAC: the loader of a window fetches
// the marker too.
func (s *Server) snapshotFor(ctx context.Context, site string) Snapshot {
	s.resolveMarkers(ctx, site)
	snapshot := s.Snapshot()
	snapshot.Deliveries = slices.DeleteFunc(snapshot.Deliveries, func(d Delivery) bool {
		return d.site != site && d.Route != RouteLoaderHead && d.Route != RouteLoader && (d.Route != RouteMarker || !d.open)
	})
	return snapshot
}

// resolveMarkers looks up the windows of the markers that could not be looked
// up when they were fetched. Anyone may fetch a marker, and those lookups share
// a small budget, so anyone can make one fail. This read draws on the worker's
// budget, which only a caller with a token can spend. A marker older than
// markerLookback stays unknown, because its window may be forgotten.
func (s *Server) resolveMarkers(ctx context.Context, site string) {
	if s.installs == nil {
		return
	}
	oldest := s.now().Add(-markerLookback)
	pending := func(d Delivery) bool { return d.unknown && d.At.After(oldest) }
	s.mu.Lock()
	next, found := s.next, slices.ContainsFunc(s.records, pending)
	s.mu.Unlock()
	if !found {
		return
	}
	ctx = WithReadCaller(ctx, ReadCaller{Worker: true, Site: site})
	windows, err := s.installs.store.FreshList(ctx, WindowSelector{}, time.Now())
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for index := range s.records {
		// The read may not show the window of a marker fetched since.
		d := &s.records[index]
		if d.Seq >= next || !pending(*d) {
			continue
		}
		d.unknown = false
		at := slices.IndexFunc(windows, func(w Window) bool { return slices.Contains(w.MACs, d.MAC) && w.liveAt(d.At) })
		if d.open = at < 0; !d.open {
			d.site = windows[at].Site
		}
	}
}

func source(r *http.Request) (netip.Addr, bool) {
	addrPort, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}, false
	}
	return addrPort.Addr().Unmap(), true
}

// BootHandler serves firmware and the loader to any source. HEAD and GET of
// the loader and GET of a well-formed marker succeed; with installs on, so
// do the routes of an open window for the one source the window is pinned
// to. Anything else, including any query, is 404.
func (s *Server) BootHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addr, ok := source(r)
		if !ok {
			w.Header().Set("Connection", "close")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		arrived := time.Now()
		w.Header().Set("Cache-Control", "no-store")
		clean := r.URL.RawQuery == "" && r.URL.Fragment == "" && !strings.Contains(r.URL.EscapedPath(), "%")
		switch {
		case clean && r.URL.Path == LoaderPath && (r.Method == http.MethodGet || r.Method == http.MethodHead):
			w.Header().Set("Content-Type", "application/efi")
			w.Header().Set("Content-Length", strconv.Itoa(len(s.loader)))
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				s.record(Delivery{Route: RouteLoaderHead, Source: addr.String()})
				return
			}
			n, err := w.Write(s.loader)
			s.record(Delivery{Route: RouteLoader, Source: addr.String(), Bytes: int64(n), Complete: err == nil && n == len(s.loader)})
		case clean && r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, MarkerPrefix) && markerMAC.MatchString(strings.TrimPrefix(r.URL.Path, MarkerPrefix)):
			mac := strings.ReplaceAll(strings.TrimPrefix(r.URL.Path, MarkerPrefix), "-", ":")
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Length", "3")
			_, err := w.Write([]byte("ok\n"))
			marker := Delivery{Route: RouteMarker, Source: addr.String(), MAC: mac, Bytes: 3, Complete: err == nil, open: s.installs == nil}
			if s.installs != nil {
				marker.site, marker.open, marker.unknown = s.installs.markerOwner(r.Context(), arrived, addr, mac)
			}
			s.record(marker)
		default:
			if clean && s.installs != nil {
				if d, ok := s.installs.serveBoot(w, r, addr); ok {
					s.record(d)
					return
				}
			}
			s.record(Delivery{Route: RouteOther, Source: addr.String()})
			http.NotFound(w, r)
		}
	})
}

// PublicHandler is the handler for the public TLS port. The evidence and
// window routes go to the evidence handler for any source, where the bearer
// token alone guards them, and are never recorded as deliveries. Every
// other path gets the boot routes.
func (s *Server) PublicHandler(evidence http.Handler) (http.Handler, error) {
	if evidence == nil {
		return nil, errors.New("httpsboot: the public port needs the evidence handler")
	}
	boot := s.BootHandler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == EvidencePath || r.URL.Path == EvidenceLoaderPath || strings.HasPrefix(r.URL.Path, EvidenceLoadersPrefix) || strings.HasPrefix(r.URL.Path, EvidenceWindowsPrefix) {
			evidence.ServeHTTP(w, r)
			return
		}
		boot.ServeHTTP(w, r)
	}), nil
}

// EvidenceHandler serves the records, the loader bytes and, with installs
// on, the window routes to a caller with the shared token. With installs
// off the window routes answer 501, so a worker cannot read a misconfigured
// endpoint as one without its window. It records nothing about its own
// callers. A request without the token gets 401 before its path, method or
// body is looked at, so it learns nothing about windows and changes none.
func (s *Server) EvidenceHandler(token []byte) (http.Handler, error) {
	shared, err := newCallerToken("", token)
	if err != nil {
		return nil, err
	}
	return s.evidenceHandler(callerTokens{shared}.identify), nil
}

// SiteEvidenceHandler is EvidenceHandler for the callers tokens names. A
// caller with a site's own token reaches the windows that site opened, and a
// caller with the shared token those that record no site. Any other window is
// answered as one that does not exist.
func (s *Server) SiteEvidenceHandler(tokens *EvidenceTokens) http.Handler {
	return s.evidenceHandler(tokens.identify)
}

func (s *Server) evidenceHandler(identify func(authorization string) (site string, ok bool)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		site, ok := identify(r.Header.Get("Authorization"))
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.RawQuery != "" {
			http.NotFound(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, EvidenceWindowsPrefix) {
			if s.installs == nil {
				w.WriteHeader(http.StatusNotImplemented)
				return
			}
			s.installs.serveEvidence(w, r, site)
			return
		}
		if r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		if digest, ok := strings.CutPrefix(r.URL.Path, EvidenceLoadersPrefix); ok {
			loader, held := s.loaders[digest]
			switch {
			case !validDigest(digest):
				http.NotFound(w, r)
			case !held:
				// Another process may hold it, as one does during a rollout.
				refuseOtherOpen(w, RefusalOtherLoader, "this endpoint process holds no loader with that digest")
			default:
				w.Header().Set("Content-Type", "application/efi")
				w.Write(loader)
			}
			return
		}
		switch r.URL.Path {
		case EvidencePath:
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(s.snapshotFor(r.Context(), site))
		case EvidenceLoaderPath:
			w.Header().Set("Content-Type", "application/efi")
			w.Write(s.loader)
		default:
			http.NotFound(w, r)
		}
	})
}

// TLSConfig serves the certificate the reloader holds, TLS 1.2 or 1.3 only,
// with ECDHE AES-GCM suites for TLS 1.2: firmware and iPXE v2.0.0 speak
// TLS 1.2 only.
var forwardSecret = []uint16{
	tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
	tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256, tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
}

// BootTLSConfig is for firmware. EDK2 HTTPS boot built without elliptic
// curves offers only DHE-RSA and RSA key exchange, and Go has no DHE, so
// the RSA key exchange AES-GCM suites are enabled after the ECDHE ones. The
// loader is public; what TLS must give firmware is the server's identity,
// which RSA key exchange still proves. CBC suites stay off.
func BootTLSConfig(certificates *Reloader) *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: certificates.Get, CipherSuites: append(slices.Clone(forwardSecret),
		tls.TLS_RSA_WITH_AES_128_GCM_SHA256, tls.TLS_RSA_WITH_AES_256_GCM_SHA384)}
}

// EvidenceTLSConfig is for the Fleet worker, which always supports ECDHE.
func EvidenceTLSConfig(certificates *Reloader) *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: certificates.Get, CipherSuites: slices.Clone(forwardSecret)}
}

// Reloader serves the key pair in two files and picks up a rotated pair,
// such as a cert-manager Secret volume update, without a restart. Every
// pair, the served one included, is checked again at the current time: a
// rotated pair the check refuses is never served and is reported, and a
// served pair that stops passing, such as one past its NotAfter, is no
// longer served at all.
type Reloader struct {
	certFile, keyFile string
	now               func() time.Time
	check             func([][]byte, time.Time) error
	event             func(map[string]string)
	mu                sync.Mutex
	checked           time.Time
	certPEM, keyPEM   []byte
	current           *tls.Certificate
	leaf              *x509.Certificate
	rejected          string
	problem           string
	invalid           string
}

// Health is the reloader's state. Ready is false while a rotated or
// unreadable pair is waiting behind the served one. Invalid is set once the
// served pair no longer passes the check: nothing is served, and the
// process must stop so that a restart refuses to start.
type Health struct {
	Ready    bool      `json:"ready"`
	Invalid  bool      `json:"invalid"`
	Reason   string    `json:"reason,omitempty"`
	NotAfter time.Time `json:"notAfter"`
}

// NewReloader loads the pair once and fails if it does not load or check
// refuses its chain at now. event receives each rotation, refusal and
// expiry; it may be nil.
func NewReloader(certFile, keyFile string, now func() time.Time, check func([][]byte, time.Time) error, event func(map[string]string)) (*Reloader, error) {
	if now == nil {
		now = time.Now
	}
	if check == nil {
		return nil, errors.New("httpsboot: a serving pair needs a check")
	}
	if event == nil {
		event = func(map[string]string) {}
	}
	r := &Reloader{certFile: certFile, keyFile: keyFile, now: now, check: check, event: event}
	certPEM, keyPEM, err := r.read()
	if err != nil {
		return nil, err
	}
	pair, leaf, err := r.load(certPEM, keyPEM, now())
	if err != nil {
		return nil, err
	}
	r.certPEM, r.keyPEM, r.current, r.leaf, r.checked = certPEM, keyPEM, pair, leaf, now()
	return r, nil
}

func (r *Reloader) read() ([]byte, []byte, error) {
	certPEM, err := os.ReadFile(r.certFile)
	if err != nil {
		return nil, nil, errors.New("httpsboot: the serving certificate is unreadable")
	}
	keyPEM, err := os.ReadFile(r.keyFile)
	if err != nil {
		return nil, nil, errors.New("httpsboot: the serving key is unreadable")
	}
	return certPEM, keyPEM, nil
}

func (r *Reloader) load(certPEM, keyPEM []byte, now time.Time) (*tls.Certificate, *x509.Certificate, error) {
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, nil, errors.New("httpsboot: the serving key pair does not load")
	}
	leaf, err := parse(pair.Certificate[0])
	if err != nil {
		return nil, nil, err
	}
	if err := r.check(pair.Certificate, now); err != nil {
		return nil, nil, err
	}
	return &pair, leaf, nil
}

func pairDigest(certPEM, keyPEM []byte) string {
	sum := sha256.Sum256(append(append([]byte{}, certPEM...), keyPEM...))
	return hex.EncodeToString(sum[:8])
}

// refresh re-reads the files and re-checks the served pair at now. The
// caller holds mu.
func (r *Reloader) refresh(now time.Time) {
	r.checked = now
	if r.invalid != "" {
		return
	}
	r.problem = ""
	certPEM, keyPEM, err := r.read()
	switch {
	case err != nil:
		r.problem = err.Error()
		if r.rejected != "unreadable" {
			r.rejected = "unreadable"
			r.event(map[string]string{"event": "certificate-rejected", "reason": err.Error(), "serving": r.leaf.NotAfter.UTC().Format(time.RFC3339)})
		}
	case string(certPEM) != string(r.certPEM) || string(keyPEM) != string(r.keyPEM):
		digest := pairDigest(certPEM, keyPEM)
		pair, leaf, err := r.load(certPEM, keyPEM, now)
		if err != nil {
			r.problem = "a rotated pair was refused: " + err.Error()
			if r.rejected != digest {
				r.rejected = digest
				r.event(map[string]string{"event": "certificate-rejected", "reason": err.Error(), "pair": digest, "serving": r.leaf.NotAfter.UTC().Format(time.RFC3339)})
			}
			break
		}
		r.certPEM, r.keyPEM, r.current, r.leaf, r.rejected = certPEM, keyPEM, pair, leaf, ""
		r.event(map[string]string{"event": "certificate-rotated", "pair": digest, "notAfter": leaf.NotAfter.UTC().Format(time.RFC3339)})
	}
	if err := r.check(r.current.Certificate, now); err != nil {
		r.invalid = err.Error()
		r.event(map[string]string{"event": "certificate-invalid", "reason": r.invalid, "notAfter": r.leaf.NotAfter.UTC().Format(time.RFC3339)})
	}
}

// Refresh re-reads and re-checks now, and returns the health.
func (r *Reloader) Refresh() Health {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refresh(r.now())
	return r.health()
}

func (r *Reloader) health() Health {
	h := Health{Ready: r.invalid == "" && r.problem == "", Invalid: r.invalid != "", Reason: r.problem, NotAfter: r.leaf.NotAfter}
	if h.Invalid {
		h.Reason = r.invalid
	}
	return h
}

// Get returns the served pair, re-reading the files at most every ten
// seconds. It refuses the handshake, rather than serve a pair outside its
// validity or one the check no longer passes.
func (r *Reloader) Get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	if now.Sub(r.checked) >= 10*time.Second || now.Before(r.checked) {
		r.refresh(now)
	}
	if r.invalid == "" && (now.After(r.leaf.NotAfter) || now.Before(r.leaf.NotBefore)) {
		r.invalid = "httpsboot: the served certificate is outside its validity"
		r.event(map[string]string{"event": "certificate-invalid", "reason": r.invalid, "notAfter": r.leaf.NotAfter.UTC().Format(time.RFC3339)})
	}
	if r.invalid != "" {
		return nil, errors.New(r.invalid)
	}
	return r.current, nil
}

// Chain returns the DER certificates currently served.
func (r *Reloader) Chain() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.current.Certificate
}

// BootURL is the endpoint's constant, credential-free loader URL: what the
// boot diagnostic arms a BMC with and what anyone may fetch. An install arms
// WindowURL instead.
type BootURL struct {
	URL  string
	Addr netip.Addr
}

// WindowURL is the loader URL an install arms a BMC with for one window. It
// carries the window's boot secret in its path, so it is a secret.
func (b BootURL) WindowURL(secret string) string {
	return "https://" + b.Addr.String() + BootSecretPath(secret)
}

// RedactedWindowURL is WindowURL without the secret, for journals and
// evidence.
func (b BootURL) RedactedWindowURL() string {
	return "https://" + b.Addr.String() + RedactedBootSecretPath
}

// ParseBootURL accepts only https://<IPv4>/boot/v1/ipxe.efi, optionally
// with port 443, and returns its canonical form. No user information, query,
// fragment or other path: it is the site's configuration, so it must carry
// nothing secret, and it names exactly the public loader route.
func ParseBootURL(raw string) (BootURL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" || u.Path != LoaderPath || u.RawPath != "" {
		return BootURL{}, errors.New("httpsboot: the boot URL must be https://<IPv4>" + LoaderPath)
	}
	if port := u.Port(); port != "" && port != "443" {
		return BootURL{}, errors.New("httpsboot: the boot URL must use port 443")
	}
	addr, err := netip.ParseAddr(u.Hostname())
	if err != nil || !addr.Is4() || addr.String() != u.Hostname() || addr.IsLoopback() || addr.IsUnspecified() {
		return BootURL{}, errors.New("httpsboot: the boot URL host must be an IPv4 literal")
	}
	return BootURL{URL: "https://" + addr.String() + LoaderPath, Addr: addr}, nil
}

// VerifyChain checks that leaf chains to root and names addr in an IP SAN,
// at now. The server runs it at start so a loader built for another root
// cannot be served behind a certificate it would refuse.
func VerifyChain(chain [][]byte, rootPEM []byte, addr netip.Addr, now time.Time) error {
	roots, err := RootPool(rootPEM)
	if err != nil {
		return err
	}
	if len(chain) == 0 {
		return errors.New("httpsboot: no serving certificate")
	}
	leaf, err := parse(chain[0])
	if err != nil {
		return err
	}
	intermediates := x509NewPool()
	for _, der := range chain[1:] {
		cert, err := parse(der)
		if err != nil {
			return err
		}
		intermediates.AddCert(cert)
	}
	if _, err := leaf.Verify(verifyOptions(roots, intermediates, now)); err != nil {
		return errors.New("httpsboot: the serving certificate does not chain to the loader's root")
	}
	if err := leaf.VerifyHostname(addr.String()); err != nil {
		return errors.New("httpsboot: the serving certificate does not name the boot address")
	}
	return nil
}

// ListenerAddress validates a host:port listen address.
func ListenerAddress(value string) error {
	host, port, err := net.SplitHostPort(value)
	if err != nil || port == "" || port == "0" {
		return errors.New("httpsboot: a listen address is host:port")
	}
	if host != "" && net.ParseIP(host) == nil {
		return errors.New("httpsboot: a listen host is an IP address")
	}
	return nil
}
