package httpsboot

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	loader       = []byte("synthetic loader bytes")
	loaderDigest = func() string { sum := sha256.Sum256(loader); return "sha256:" + hex.EncodeToString(sum[:]) }()
	host         = netip.MustParseAddr("192.0.2.21")
	loopback     = netip.MustParseAddr("127.0.0.1")
	token        = strings.Repeat("t", 40)
)

type authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newAuthority(t *testing.T) authority {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	template := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "synthetic boot root " + serial.String()}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return authority{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// leaf issues a serving certificate for ip, valid from notBefore to notAfter.
func (a authority) leaf(t *testing.T, ip string, notBefore, notAfter time.Time) tls.Certificate {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	template := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), NotBefore: notBefore, NotAfter: notAfter, IPAddresses: []net.IP{net.ParseIP(ip)}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, template, a.cert, &key.PublicKey, a.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func writePair(t *testing.T, dir string, pair tls.Certificate) (string, string) {
	t.Helper()
	keyDER, _ := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pair.Certificate[0]}), 0o600)
	os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600)
	return certFile, keyFile
}

func newServer(t *testing.T, allowed ...netip.Addr) *Server {
	t.Helper()
	server, err := NewServer(loader, loaderDigest, allowed, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func TestNewServerRefusesAnUnpinnedLoader(t *testing.T) {
	if _, err := NewServer(loader, "sha256:"+strings.Repeat("0", 64), []netip.Addr{host}, nil, nil); err == nil {
		t.Fatal("served a loader with another digest")
	}
	if _, err := NewServer(loader, loaderDigest, nil, nil, nil); err == nil {
		t.Fatal("served with no source allowlist")
	}
}

func do(handler http.Handler, method, target, remote string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, target, nil)
	request.RemoteAddr = remote
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func TestBootRoutes(t *testing.T) {
	server := newServer(t, host)
	handler := server.BootHandler()
	from := host.String() + ":40000"
	head := do(handler, http.MethodHead, LoaderPath, from)
	if head.Code != 200 || head.Header().Get("Content-Length") != "22" || head.Body.Len() != 0 || head.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("HEAD: %d %v", head.Code, head.Header())
	}
	get := do(handler, http.MethodGet, LoaderPath, from)
	if get.Code != 200 || get.Body.String() != string(loader) {
		t.Fatalf("GET: %d", get.Code)
	}
	if marker := do(handler, http.MethodGet, MarkerPrefix+"50-7c-6f-8d-d3-20", from); marker.Code != 200 || marker.Body.String() != "ok\n" {
		t.Fatalf("marker: %d", marker.Code)
	}
	for _, request := range [][2]string{
		{http.MethodGet, "/boot/v1/autoexec.ipxe"}, {http.MethodGet, "/autoexec.ipxe"}, {http.MethodGet, LoaderPath + "?token=secret"},
		{http.MethodPost, LoaderPath}, {http.MethodGet, MarkerPrefix + "50-7C-6F-8D-D3-20"}, {http.MethodGet, MarkerPrefix + "plain-http"},
		{http.MethodGet, MarkerPrefix + "50-7c-6f-8d-d3-20/x"}, {http.MethodGet, "/boot/v1/%69pxe.efi"}, {http.MethodGet, EvidencePath},
	} {
		if response := do(handler, request[0], request[1], from); response.Code != 404 {
			t.Errorf("%s %s: %d", request[0], request[1], response.Code)
		}
	}
	if denied := do(handler, http.MethodGet, LoaderPath, "198.51.100.7:40000"); denied.Code != 403 || denied.Body.Len() != 0 {
		t.Fatalf("other source: %d", denied.Code)
	}
	snapshot := server.Snapshot()
	routes := map[string]int{}
	for _, d := range snapshot.Deliveries {
		routes[d.Route]++
	}
	if routes[RouteLoaderHead] != 1 || routes[RouteLoader] != 1 || routes[RouteMarker] != 1 || routes[RouteDenied] != 1 || routes[RouteOther] != 9 {
		t.Fatalf("routes %v", routes)
	}
	data, _ := json.Marshal(snapshot)
	for _, leaked := range []string{"token", "secret", "autoexec", "?", "plain-http"} {
		if strings.Contains(string(data), leaked) {
			t.Fatalf("evidence carries %q: %s", leaked, data)
		}
	}
	if d := snapshot.Deliveries[1]; d.Bytes != int64(len(loader)) || !d.Complete || d.Source != host.String() {
		t.Fatalf("loader record %+v", d)
	}
	if d := snapshot.Deliveries[2]; d.MAC != "50:7c:6f:8d:d3:20" {
		t.Fatalf("marker record %+v", d)
	}
}

func TestEvidenceRequiresTheBearer(t *testing.T) {
	server := newServer(t, host)
	if _, err := server.EvidenceHandler([]byte("short")); err == nil {
		t.Fatal("accepted a short token")
	}
	handler, err := server.EvidenceHandler([]byte(token))
	if err != nil {
		t.Fatal(err)
	}
	for _, header := range []string{"", "Bearer wrong", "Bearer " + token + "x", token} {
		request := httptest.NewRequest(http.MethodGet, EvidencePath, nil)
		request.Header.Set("Authorization", header)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("%q: %d", header, recorder.Code)
		}
	}
}

type served struct{ URL string }

func serveTLS(t *testing.T, handler http.Handler, config *tls.Config) served {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler, ErrorLog: log.New(io.Discard, "", 0)}
	go server.Serve(tls.NewListener(listener, config))
	t.Cleanup(func() { server.Close() })
	return served{URL: "https://" + listener.Addr().String()}
}

// tlsBootService serves the boot and evidence handlers over TLS with pair,
// as the command does: the reloader is the only certificate source.
func tlsBootService(t *testing.T, server *Server, pair tls.Certificate) (served, served) {
	t.Helper()
	certFile, keyFile := writePair(t, t.TempDir(), pair)
	reloader, err := NewReloader(certFile, keyFile, nil, func([][]byte, time.Time) error { return nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := server.EvidenceHandler([]byte(token))
	if err != nil {
		t.Fatal(err)
	}
	return serveTLS(t, server.BootHandler(), BootTLSConfig(reloader)), serveTLS(t, evidence, EvidenceTLSConfig(reloader))
}

func tokenFile(t *testing.T) string {
	path := filepath.Join(t.TempDir(), "token")
	os.WriteFile(path, []byte(token+"\n"), 0o600)
	return path
}

func TestEvidenceClientVerifiesRootAndIdentity(t *testing.T) {
	ca := newAuthority(t)
	other := newAuthority(t)
	now := time.Now()
	for name, scenario := range map[string]struct {
		pair  tls.Certificate
		root  []byte
		works bool
	}{
		"valid":          {ca.leaf(t, "127.0.0.1", now.Add(-time.Hour), now.Add(time.Hour)), ca.pem, true},
		"untrusted root": {other.leaf(t, "127.0.0.1", now.Add(-time.Hour), now.Add(time.Hour)), ca.pem, false},
		"wrong address":  {ca.leaf(t, "127.0.0.2", now.Add(-time.Hour), now.Add(time.Hour)), ca.pem, false},
		"expired":        {ca.leaf(t, "127.0.0.1", now.Add(-2*time.Hour), now.Add(-time.Hour)), ca.pem, false},
		"not yet valid":  {ca.leaf(t, "127.0.0.1", now.Add(time.Hour), now.Add(2*time.Hour)), ca.pem, false},
	} {
		t.Run(name, func(t *testing.T) {
			server := newServer(t, loopback)
			_, evidence := tlsBootService(t, server, scenario.pair)
			client, err := NewEvidenceClient(evidence.URL, loopback, scenario.root, tokenFile(t), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err := client.Deliveries(context.Background())
			digest, derr := client.LoaderDigest(context.Background())
			if scenario.works != (err == nil) || scenario.works != (derr == nil) {
				t.Fatalf("deliveries %v, loader %v", err, derr)
			}
			if scenario.works && (snapshot.LoaderSHA256 != loaderDigest || digest != loaderDigest) {
				t.Fatalf("digest %s %s", snapshot.LoaderSHA256, digest)
			}
			if err != nil && strings.Contains(err.Error(), token) {
				t.Fatal("error carries the token")
			}
		})
	}
}

func TestBootListenerRefusesPlainHTTPAndOldTLS(t *testing.T) {
	ca := newAuthority(t)
	server := newServer(t, loopback)
	boot, _ := tlsBootService(t, server, ca.leaf(t, "127.0.0.1", time.Now().Add(-time.Hour), time.Now().Add(time.Hour)))
	plain := strings.Replace(boot.URL, "https://", "http://", 1)
	response, err := (&http.Client{Timeout: time.Second}).Get(plain + LoaderPath)
	if err == nil {
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if strings.Contains(string(body), string(loader)) {
			t.Fatal("served the loader over plain HTTP")
		}
	}
	roots, _ := RootPool(ca.pem)
	old := &http.Client{Timeout: time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MaxVersion: tls.VersionTLS11, MinVersion: tls.VersionTLS10}}}
	if _, err := old.Get(boot.URL + LoaderPath); err == nil {
		t.Fatal("negotiated TLS below 1.2")
	}
	modern := &http.Client{Timeout: time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MaxVersion: tls.VersionTLS12}}}
	response, err = modern.Get(boot.URL + LoaderPath)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if string(body) != string(loader) || response.TLS.Version != tls.VersionTLS12 {
		t.Fatal("TLS 1.2 delivery failed")
	}
}

func TestReloaderPicksUpRotation(t *testing.T) {
	ca := newAuthority(t)
	dir := t.TempDir()
	first := ca.leaf(t, "127.0.0.1", time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	certFile, keyFile := writePair(t, dir, first)
	clock := time.Now()
	other := newAuthority(t)
	reloader, err := NewReloader(certFile, keyFile, func() time.Time { return clock }, func(chain [][]byte, at time.Time) error { return VerifyChain(chain, ca.pem, loopback, at) }, nil)
	if err != nil {
		t.Fatal(err)
	}
	second := ca.leaf(t, "127.0.0.1", time.Now().Add(-time.Hour), time.Now().Add(2*time.Hour))
	writePair(t, dir, second)
	clock = clock.Add(11 * time.Second)
	got, _ := reloader.Get(nil)
	if string(got.Certificate[0]) != string(second.Certificate[0]) {
		t.Fatal("did not pick up the rotated certificate")
	}
	os.WriteFile(certFile, []byte("broken"), 0o600)
	clock = clock.Add(11 * time.Second)
	got, _ = reloader.Get(nil)
	if string(got.Certificate[0]) != string(second.Certificate[0]) {
		t.Fatal("dropped the last good certificate")
	}
	writePair(t, dir, other.leaf(t, "127.0.0.1", time.Now().Add(-time.Hour), time.Now().Add(time.Hour)))
	clock = clock.Add(11 * time.Second)
	got, _ = reloader.Get(nil)
	if string(got.Certificate[0]) != string(second.Certificate[0]) {
		t.Fatal("served a rotated certificate from another root")
	}
	if _, err := NewReloader(certFile, keyFile, nil, func(chain [][]byte, at time.Time) error { return VerifyChain(chain, ca.pem, loopback, at) }, nil); err == nil {
		t.Fatal("started with a certificate from another root")
	}
}

func TestParseBootURL(t *testing.T) {
	for _, good := range []string{"https://35.236.220.152/boot/v1/ipxe.efi", "https://35.236.220.152:443/boot/v1/ipxe.efi"} {
		parsed, err := ParseBootURL(good)
		if err != nil || parsed.URL != "https://35.236.220.152/boot/v1/ipxe.efi" {
			t.Errorf("%s: %v %v", good, parsed, err)
		}
	}
	for _, bad := range []string{
		"http://35.236.220.152/boot/v1/ipxe.efi", "https://35.236.220.152:8443/boot/v1/ipxe.efi", "https://boot.example/boot/v1/ipxe.efi",
		"https://user:pass@35.236.220.152/boot/v1/ipxe.efi", "https://35.236.220.152/boot/v1/ipxe.efi?token=x", "https://35.236.220.152/boot/v1/ipxe.efi#x",
		"https://35.236.220.152/boot/v1/other.efi", "https://[2001:db8::1]/boot/v1/ipxe.efi", "https://127.0.0.1/boot/v1/ipxe.efi", "https://035.236.220.152/boot/v1/ipxe.efi",
		"https://35.236.220.152/boot/v1/ipxe.efi?",
	} {
		if _, err := ParseBootURL(bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestVerifyChain(t *testing.T) {
	ca, other := newAuthority(t), newAuthority(t)
	now := time.Now()
	good := ca.leaf(t, host.String(), now.Add(-time.Hour), now.Add(time.Hour))
	if err := VerifyChain(good.Certificate, ca.pem, host, now); err != nil {
		t.Fatal(err)
	}
	if VerifyChain(good.Certificate, other.pem, host, now) == nil || VerifyChain(good.Certificate, ca.pem, netip.MustParseAddr("192.0.2.22"), now) == nil || VerifyChain(good.Certificate, ca.pem, host, now.Add(2*time.Hour)) == nil {
		t.Fatal("accepted a serving certificate the loader would refuse")
	}
	if _, err := Root(good.Certificate[0]); err == nil {
		t.Fatal("accepted DER as a root")
	}
}

func TestCorrelate(t *testing.T) {
	start := time.Now().UTC()
	at := func(seconds int) time.Time { return start.Add(time.Duration(seconds) * time.Second) }
	macs := []string{"50:7c:6f:8d:d3:20"}
	baseline := Snapshot{Instance: "a", First: 1, Next: 3}
	records := []Delivery{
		{Seq: 1, At: at(-60), Route: RouteLoader, Source: host.String(), Bytes: 22, Complete: true},
		{Seq: 2, At: at(-50), Route: RouteMarker, Source: host.String(), MAC: macs[0], Complete: true},
		{Seq: 3, At: at(5), Route: RouteMarker, Source: host.String(), MAC: macs[0], Complete: true},
		{Seq: 4, At: at(6), Route: RouteLoader, Source: "192.0.2.22", Bytes: 22, Complete: true},
		{Seq: 5, At: at(7), Route: RouteLoader, Source: host.String(), Bytes: 10, Complete: false},
		{Seq: 6, At: at(8), Route: RouteLoader, Source: host.String(), Bytes: 22, Complete: true},
		{Seq: 7, At: at(9), Route: RouteMarker, Source: host.String(), MAC: "02:00:00:00:00:09", Complete: true},
		{Seq: 8, At: at(10), Route: RouteMarker, Source: host.String(), MAC: macs[0], Complete: true},
	}
	now := Snapshot{Instance: "a", First: 1, Next: 9, Deliveries: records}
	got := Correlate(baseline, now, host, macs, start)
	if got.Lost || !got.Delivered() || !got.LoaderAt.Equal(at(8)) || !got.MarkerAt.Equal(at(10)) || got.MarkerMAC != macs[0] {
		t.Fatalf("%+v", got)
	}
	if got := Correlate(baseline, Snapshot{Instance: "a", First: 1, Next: 9, Deliveries: records[:5]}, host, macs, start); got.Delivered() || got.Lost {
		t.Fatalf("old, foreign or partial records counted: %+v", got)
	}
	if got := Correlate(baseline, Snapshot{Instance: "b", First: 1, Next: 9, Deliveries: records}, host, macs, start); !got.Lost {
		t.Fatal("a restarted service was not reported lost")
	}
	if got := Correlate(baseline, Snapshot{Instance: "a", First: 4, Next: 9, Deliveries: records[3:]}, host, macs, start); !got.Lost {
		t.Fatal("dropped records were not reported lost")
	}
	if got := Correlate(baseline, now, host, macs, at(9)); got.Delivered() {
		t.Fatal("records before power-on counted")
	}
}

func (a authority) rsaLeaf(t *testing.T, ip string) tls.Certificate {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP(ip)}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment}
	der, err := x509.CreateCertificate(rand.Reader, template, a.cert, &key.PublicKey, a.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestFirmwareCipherOffer(t *testing.T) {
	ca := newAuthority(t)
	boot, evidence := tlsBootService(t, newServer(t, loopback), ca.rsaLeaf(t, "127.0.0.1"))
	roots, _ := RootPool(ca.pem)
	offer := func(suites ...uint16) *http.Client {
		return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MaxVersion: tls.VersionTLS12, CipherSuites: suites}}}
	}
	edk2 := offer(tls.TLS_RSA_WITH_AES_256_GCM_SHA384, tls.TLS_RSA_WITH_AES_128_GCM_SHA256, tls.TLS_RSA_WITH_AES_256_CBC_SHA, tls.TLS_RSA_WITH_AES_128_CBC_SHA256, tls.TLS_RSA_WITH_AES_128_CBC_SHA)
	response, err := edk2.Get(boot.URL + LoaderPath)
	if err != nil {
		t.Fatalf("an EDK2 offer without ECDHE did not reach the loader: %v", err)
	}
	response.Body.Close()
	if s := response.TLS.CipherSuite; s != tls.TLS_RSA_WITH_AES_256_GCM_SHA384 && s != tls.TLS_RSA_WITH_AES_128_GCM_SHA256 {
		t.Fatalf("negotiated %s", tls.CipherSuiteName(s))
	}
	if _, err := edk2.Get(evidence.URL + EvidencePath); err == nil {
		t.Fatal("the evidence listener accepted RSA key exchange")
	}
	cbc := offer(tls.TLS_RSA_WITH_AES_128_CBC_SHA, tls.TLS_RSA_WITH_AES_256_CBC_SHA, tls.TLS_RSA_WITH_AES_128_CBC_SHA256)
	if _, err := cbc.Get(boot.URL + LoaderPath); err == nil {
		t.Fatal("the boot listener negotiated a CBC suite")
	}
	ecdhe := offer(tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256)
	response, err = ecdhe.Get(boot.URL + LoaderPath)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
}

type events struct{ list []map[string]string }

func (e *events) add(event map[string]string) { e.list = append(e.list, event) }

func (e *events) count(name string) int {
	n := 0
	for _, event := range e.list {
		if event["event"] == name {
			n++
		}
	}
	return n
}

// The reviewer's B3 reproduction: a pair valid at start must not be served
// past its NotAfter, and a rejected rotation must be reported and leave the
// reloader not ready.
func TestReloaderStopsServingAnExpiredPair(t *testing.T) {
	ca := newAuthority(t)
	dir := t.TempDir()
	start := time.Now()
	first := ca.leaf(t, "127.0.0.1", start.Add(-time.Hour), start.Add(time.Minute))
	certFile, keyFile := writePair(t, dir, first)
	clock := start
	var seen events
	reloader, err := NewReloader(certFile, keyFile, func() time.Time { return clock }, func(chain [][]byte, at time.Time) error { return VerifyChain(chain, ca.pem, loopback, at) }, seen.add)
	if err != nil {
		t.Fatal(err)
	}
	if h := reloader.Refresh(); !h.Ready || h.Invalid {
		t.Fatalf("%+v", h)
	}
	clock = start.Add(30 * time.Second)
	other := newAuthority(t)
	writePair(t, dir, other.leaf(t, "127.0.0.1", clock.Add(-time.Hour), clock.Add(time.Hour)))
	if h := reloader.Refresh(); h.Ready || h.Invalid || !strings.Contains(h.Reason, "rotated pair was refused") || seen.count("certificate-rejected") != 1 {
		t.Fatalf("a refused rotation was silent: %+v %v", h, seen.list)
	}
	reloader.Refresh()
	if seen.count("certificate-rejected") != 1 {
		t.Fatal("the same refused pair was reported twice")
	}
	if got, err := reloader.Get(nil); err != nil || string(got.Certificate[0]) != string(first.Certificate[0]) {
		t.Fatal("stopped serving a pair that is still valid")
	}
	clock = start.Add(2 * time.Minute)
	if got, err := reloader.Get(nil); err == nil || got != nil {
		t.Fatal("served a pair past its NotAfter")
	}
	if h := reloader.Refresh(); h.Ready || !h.Invalid || seen.count("certificate-invalid") != 1 {
		t.Fatalf("%+v %v", h, seen.list)
	}
	writePair(t, dir, ca.leaf(t, "127.0.0.1", clock.Add(-time.Hour), clock.Add(time.Hour)))
	if h := reloader.Refresh(); !h.Invalid {
		t.Fatal("an invalid reloader recovered in place; it must stop so a restart decides")
	}
	if _, err := NewReloader(certFile, keyFile, func() time.Time { return clock }, func(chain [][]byte, at time.Time) error { return VerifyChain(chain, ca.pem, loopback, at) }, nil); err != nil {
		t.Fatalf("a restart refused a valid pair: %v", err)
	}
}

// Over a real handshake: the pair is refused as soon as it expires, even
// inside the ten-second reload interval.
func TestBootListenerRefusesHandshakeAfterExpiry(t *testing.T) {
	ca := newAuthority(t)
	start := time.Now()
	pair := ca.leaf(t, "127.0.0.1", start.Add(-time.Hour), start.Add(time.Hour))
	certFile, keyFile := writePair(t, t.TempDir(), pair)
	var mu sync.Mutex
	clock := start
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	reloader, err := NewReloader(certFile, keyFile, now, func(chain [][]byte, at time.Time) error { return VerifyChain(chain, ca.pem, loopback, at) }, nil)
	if err != nil {
		t.Fatal(err)
	}
	boot := serveTLS(t, newServer(t, loopback).BootHandler(), BootTLSConfig(reloader))
	roots, _ := RootPool(ca.pem)
	client := func() *http.Client {
		return &http.Client{Timeout: time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}}
	}
	if response, err := client().Get(boot.URL + LoaderPath); err != nil {
		t.Fatal(err)
	} else {
		response.Body.Close()
	}
	mu.Lock()
	clock = start.Add(time.Hour + time.Second)
	mu.Unlock()
	insecure := &http.Client{Timeout: time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	if _, err := insecure.Get(boot.URL + LoaderPath); err == nil {
		t.Fatal("the server completed a handshake with an expired pair")
	}
}

func TestPublicHandlerSeparatesEvidenceSources(t *testing.T) {
	server := newServer(t, host)
	evidence, err := server.EvidenceHandler([]byte(token))
	if err != nil {
		t.Fatal(err)
	}
	worker := netip.MustParseAddr("198.51.100.9")
	if _, err := server.PublicHandler(evidence, []netip.Addr{host}); err == nil {
		t.Fatal("a boot source was also allowed to read evidence")
	}
	if handler, err := server.PublicHandler(evidence, nil); err != nil || do(handler, http.MethodGet, EvidencePath, worker.String()+":1").Code != 403 {
		t.Fatal("evidence was public without an evidence source")
	}
	handler, err := server.PublicHandler(evidence, []netip.Addr{worker})
	if err != nil {
		t.Fatal(err)
	}
	from := worker.String() + ":40000"
	read := func(path, bearer string) int {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.RemoteAddr = from
		if bearer != "" {
			request.Header.Set("Authorization", "Bearer "+bearer)
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder.Code
	}
	if code := read(EvidencePath, token); code != 200 {
		t.Fatalf("evidence source with the bearer: %d", code)
	}
	if code := read(EvidencePath, ""); code != 401 {
		t.Fatalf("evidence source without the bearer: %d", code)
	}
	if code := read(LoaderPath, token); code != 403 {
		t.Fatalf("evidence source fetched the loader: %d", code)
	}
	if response := do(handler, http.MethodGet, EvidencePath, host.String()+":40000"); response.Code != 404 {
		t.Fatalf("boot source read evidence: %d", response.Code)
	}
	if response := do(handler, http.MethodGet, EvidencePath, "203.0.113.5:40000"); response.Code != 403 {
		t.Fatalf("other source: %d", response.Code)
	}
	if response := do(handler, http.MethodGet, LoaderPath, host.String()+":40000"); response.Code != 200 {
		t.Fatalf("boot source lost the loader: %d", response.Code)
	}
	routes := map[string]int{}
	for _, d := range server.Snapshot().Deliveries {
		routes[d.Route]++
	}
	if routes[RouteDenied] != 3 || routes[RouteOther] != 1 || routes[RouteLoader] != 1 || len(server.Snapshot().Deliveries) != 5 {
		t.Fatalf("evidence reads were recorded as deliveries: %v", routes)
	}
}
