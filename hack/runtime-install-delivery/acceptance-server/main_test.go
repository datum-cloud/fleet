package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.datum.net/fleet/internal/guestbootstrap"
	"go.datum.net/fleet/internal/guestinstall"
	v2 "go.datum.net/fleet/internal/runtimeproofv2"
	"golang.org/x/sys/unix"
)

func fixture(t *testing.T, origin string) (initOptions, *authority) {
	t.Helper()
	parent := t.TempDir()
	rootfs := filepath.Join(parent, "rootfs.bin")
	rootfsRaw := []byte("synthetic transport bytes, not a bootable rootfs")
	if err := os.WriteFile(rootfs, rootfsRaw, 0600); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("../../../internal/runtimeproofv2/testdata/config.json")
	if err != nil {
		t.Fatal(err)
	}
	var config v2.Config
	if err = guestinstall.Decode(raw, &config); err != nil {
		t.Fatal(err)
	}
	config.ImageDigest = v2.Hash(rootfsRaw)
	configPath := filepath.Join(parent, "config.json")
	if err = writeJSON(configPath, config); err != nil {
		t.Fatal(err)
	}
	options := initOptions{filepath.Join(parent, "state"), configPath, rootfs, "synthetic-acceptance-test", "1", origin, time.Hour}
	if err = run(context.Background(), []string{"init", "--state", options.directory, "--config", options.config, "--rootfs", options.rootfs, "--operation", options.operation, "--fence", options.fence, "--origin", options.origin, "--ttl", options.ttl.String()}); err != nil {
		t.Fatal(err)
	}
	server, err := loadAuthority(options.directory)
	if err != nil {
		t.Fatal(err)
	}
	return options, server
}

func receiptBytes(t *testing.T, server *authority) []byte {
	t.Helper()
	expected := server.state.Document.Expected
	receipt := v2.Receipt{
		Schema: "fleet-installer-receipt/v3", InstallationIncarnation: expected.InstallationIncarnation,
		ImageDigest: expected.ImageDigest, ConfigDigest: expected.ConfigDigest,
		HostPublicKey: server.state.Document.Config.ManagementPublicKeys[0],
		RootUUID:      "11111111-2222-4333-8444-555555555555", Disk: expected.Disk,
		BootPermanentMAC: expected.BootPermanentMAC, Firmware: expected.Firmware,
		Installation: "flushed-unmounted", NextPowerAction: "Off",
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = v2.ParseReceipt(expected, raw); err != nil {
		t.Fatal(err)
	}
	return raw
}

func endpoint(server *authority, kind string) string {
	if kind == "enroll" {
		return "/runtime-enroll-v3/" + server.state.Bootstrap.OperationKey
	}
	return "/runtime-install-v3/" + server.state.Bootstrap.OperationKey + "/" + kind
}

func requestFor(server *authority, method, path string, body io.Reader) *http.Request {
	request := httptest.NewRequest(method, "https://localhost"+path, body)
	request.Header.Set("Authorization", "Bearer "+server.state.Bootstrap.Token)
	return request
}

func respond(server *authority, request *http.Request) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	return response
}

func noReceipt(t *testing.T, server *authority) {
	t.Helper()
	if _, err := server.store.Load(context.Background(), server.state.Document.Expected.OperationUID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected absent receipt, got %v", err)
	}
}

func TestTLSGuestWireContract(t *testing.T) {
	transport := httptest.NewUnstartedServer(nil)
	t.Cleanup(transport.Close)
	_, server := fixture(t, "https://"+transport.Listener.Addr().String())
	pair, err := server.certificate()
	if err != nil {
		t.Fatal(err)
	}
	transport.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}}
	transport.Config.Handler = server
	transport.StartTLS()
	bootstrap := guestinstall.Bootstrap{Origin: transport.URL, OperationKey: server.state.Bootstrap.OperationKey, Token: server.state.Bootstrap.Token, CAFile: filepath.Join(server.directory, "ca.pem")}
	delivery, err := guestinstall.NewDelivery(bootstrap, []byte(server.state.Bootstrap.CAPEM))
	if err != nil {
		t.Fatal(err)
	}
	document, err := delivery.Config(context.Background())
	if err != nil || document.Expected != server.state.Document.Expected {
		t.Fatalf("config: %v", err)
	}
	download := filepath.Join(t.TempDir(), "download.bin")
	if err = delivery.Download(context.Background(), download, document.Expected.ImageDigest); err != nil {
		t.Fatal(err)
	}
	if err = delivery.Enroll(context.Background(), document, receiptBytes(t, server)); err != nil {
		t.Fatal(err)
	}
	untrusted := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: x509.NewCertPool()}}, Timeout: time.Second}
	t.Cleanup(untrusted.CloseIdleConnections)
	if response, err := untrusted.Get(transport.URL + endpoint(server, "config")); err == nil {
		response.Body.Close()
		t.Fatal("untrusted TLS certificate accepted")
	}
}

func TestAuthenticationAndExactEndpoints(t *testing.T) {
	_, server := fixture(t, "https://127.0.0.1:8443")
	for _, kind := range []string{"config", "rootfs", "enroll"} {
		for _, invalid := range []string{"missing", "wrong", "duplicate", "plaintext"} {
			t.Run(kind+"/"+invalid, func(t *testing.T) {
				method := http.MethodGet
				if kind == "enroll" {
					method = http.MethodPost
				}
				request := requestFor(server, method, endpoint(server, kind), bytes.NewReader(receiptBytes(t, server)))
				switch invalid {
				case "missing":
					request.Header.Del("Authorization")
				case "wrong":
					request.Header.Set("Authorization", "Bearer "+strings.Repeat("0", 64))
				case "duplicate":
					request.Header.Add("Authorization", request.Header.Get("Authorization"))
				case "plaintext":
					request.TLS = nil
				}
				if got := respond(server, request); got.Code != http.StatusUnauthorized || strings.Contains(got.Body.String(), server.state.Bootstrap.Token) {
					t.Fatalf("authentication status %d", got.Code)
				}
			})
		}
	}
	for _, suffix := range []string{"/", "?", "?x=1", "/../config"} {
		if got := respond(server, requestFor(server, http.MethodGet, endpoint(server, "config")+suffix, nil)); got.Code != http.StatusNotFound {
			t.Fatalf("suffix %q status %d", suffix, got.Code)
		}
	}
	encoded := requestFor(server, http.MethodGet, endpoint(server, "config"), nil)
	encoded.URL.RawPath = strings.Replace(encoded.URL.Path, "config", "%63onfig", 1)
	if got := respond(server, encoded); got.Code != http.StatusNotFound {
		t.Fatalf("encoded alias status %d", got.Code)
	}
	for _, kind := range []string{"config", "rootfs", "enroll"} {
		if got := respond(server, requestFor(server, http.MethodDelete, endpoint(server, kind), nil)); got.Code != http.StatusMethodNotAllowed {
			t.Fatalf("method %s status %d", kind, got.Code)
		}
	}
	noReceipt(t, server)
}

func TestMalformedAndOversizedReceipts(t *testing.T) {
	_, server := fixture(t, "https://127.0.0.1:8443")
	raw := receiptBytes(t, server)
	cases := map[string][]byte{
		"empty": nil, "malformed": []byte("{"), "oversized": bytes.Repeat([]byte(" "), v2.MaxBytes+1),
		"unknown":        append([]byte(`{"unknown":true,`), raw[1:]...),
		"duplicate":      append([]byte(`{"schema":"fleet-installer-receipt/v3",`), raw[1:]...),
		"trailing":       append(append([]byte(nil), raw...), []byte(" {}")...),
		"wrong identity": bytes.Replace(raw, []byte(server.state.Document.Expected.ImageDigest), []byte("sha256:"+strings.Repeat("0", 64)), 1),
		"wrong case":     bytes.Replace(raw, []byte(`"schema"`), []byte(`"Schema"`), 1),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if got := respond(server, requestFor(server, http.MethodPost, endpoint(server, "enroll"), bytes.NewReader(body))); got.Code != http.StatusBadRequest {
				t.Fatalf("status %d", got.Code)
			}
			noReceipt(t, server)
		})
	}
}

func TestDurableReceiptRestartAndConflict(t *testing.T) {
	options, server := fixture(t, "https://127.0.0.1:8443")
	raw := receiptBytes(t, server)
	first := respond(server, requestFor(server, http.MethodPost, endpoint(server, "enroll"), bytes.NewReader(raw)))
	if first.Code != http.StatusOK {
		t.Fatalf("first enrollment status %d", first.Code)
	}
	var ack v2.Ack
	if err := guestinstall.Decode(first.Body.Bytes(), &ack); err != nil {
		t.Fatal(err)
	}
	expected := server.state.Document.Expected
	if ack != (v2.Ack{Schema: "fleet-enrollment-ack/v3", OperationUID: expected.OperationUID, InstallationIncarnation: expected.InstallationIncarnation, ReceiptSHA256: v2.Hash(raw), Durable: true}) {
		t.Fatal("incorrect durable acknowledgement")
	}
	restarted, err := loadAuthority(options.directory)
	if err != nil {
		t.Fatal(err)
	}
	if restarted.state.Bootstrap != server.state.Bootstrap || restarted.state.Expires != server.state.Expires {
		t.Fatal("restart rotated identity or extended expiry")
	}
	accepted, err := restarted.store.Load(context.Background(), expected.OperationUID)
	if err != nil || !bytes.Equal(accepted.RawReceipt, raw) || accepted.Expected != expected {
		t.Fatalf("durable receipt read: %v", err)
	}
	retry := respond(restarted, requestFor(restarted, http.MethodPost, endpoint(restarted, "enroll"), bytes.NewReader(raw)))
	if retry.Code != http.StatusOK || retry.Body.String() != first.Body.String() {
		t.Fatal("exact retry did not return original acknowledgement")
	}
	conflictRaw := bytes.Replace(raw, []byte("11111111-2222-4333-8444-555555555555"), []byte("aaaaaaaa-2222-4333-8444-555555555555"), 1)
	if got := respond(restarted, requestFor(restarted, http.MethodPost, endpoint(restarted, "enroll"), bytes.NewReader(conflictRaw))); got.Code != http.StatusConflict {
		t.Fatalf("conflict status %d", got.Code)
	}
	if err = initialize(options); err == nil {
		t.Fatal("init overwrote retained authority")
	}
	if err = revoke(context.Background(), options.directory); err != nil {
		t.Fatal(err)
	}
	if got := respond(restarted, requestFor(restarted, http.MethodPost, endpoint(restarted, "enroll"), bytes.NewReader(raw))); got.Code != http.StatusUnauthorized {
		t.Fatal("revoked durable retry acknowledged")
	}
	if _, err = restarted.store.Load(context.Background(), expected.OperationUID); err != nil {
		t.Fatal("revocation deleted evidence", err)
	}
}

func TestArtifactBinding(t *testing.T) {
	for _, mutation := range []string{"bytes", "symlink", "directory"} {
		t.Run(mutation, func(t *testing.T) {
			options, server := fixture(t, "https://127.0.0.1:8443")
			if err := os.Remove(options.rootfs); err != nil {
				t.Fatal(err)
			}
			var err error
			switch mutation {
			case "bytes":
				err = os.WriteFile(options.rootfs, []byte("changed bytes"), 0600)
			case "symlink":
				err = os.Symlink(options.config, options.rootfs)
			case "directory":
				err = os.Mkdir(options.rootfs, 0700)
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, kind := range []string{"config", "rootfs", "enroll"} {
				method := http.MethodGet
				if kind == "enroll" {
					method = http.MethodPost
				}
				if got := respond(server, requestFor(server, method, endpoint(server, kind), bytes.NewReader(receiptBytes(t, server)))); got.Code != http.StatusServiceUnavailable {
					t.Fatalf("%s artifact mismatch status %d", kind, got.Code)
				}
			}
			if _, err = loadAuthority(options.directory); err == nil {
				t.Fatal("restart accepted invalid artifact")
			}
			noReceipt(t, server)
		})
	}
}

func TestConcurrentEnrollment(t *testing.T) {
	options, first := fixture(t, "https://127.0.0.1:8443")
	second, err := loadAuthority(options.directory)
	if err != nil {
		t.Fatal(err)
	}
	raw := receiptBytes(t, first)
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, 8)
	for index := range 8 {
		server := first
		if index%2 != 0 {
			server = second
		}
		go func() {
			<-start
			results <- respond(server, requestFor(server, http.MethodPost, endpoint(server, "enroll"), bytes.NewReader(raw)))
		}()
	}
	close(start)
	var prior string
	for range 8 {
		result := <-results
		if result.Code != http.StatusOK || (prior != "" && prior != result.Body.String()) {
			t.Fatalf("concurrent retry status %d", result.Code)
		}
		prior = result.Body.String()
	}
	path := filepath.Join(options.directory, "receipts", strings.TrimPrefix(v2.Hash([]byte(first.state.Document.Expected.OperationUID)), "sha256:")+".json")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm()&0077 != 0 {
		t.Fatal("receipt not private", err)
	}
}

func TestCorruptReceiptFailsClosed(t *testing.T) {
	options, server := fixture(t, "https://127.0.0.1:8443")
	path := filepath.Join(options.directory, "receipts", strings.TrimPrefix(v2.Hash([]byte(server.state.Document.Expected.OperationUID)), "sha256:")+".json")
	if err := writeNew(path, []byte("not a receipt")); err != nil {
		t.Fatal(err)
	}
	if got := respond(server, requestFor(server, http.MethodPost, endpoint(server, "enroll"), bytes.NewReader(receiptBytes(t, server)))); got.Code != http.StatusServiceUnavailable {
		t.Fatalf("corrupt store status %d", got.Code)
	}
	if _, err := loadAuthority(options.directory); err == nil {
		t.Fatal("restart accepted corrupt receipt")
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "not a receipt" {
		t.Fatal("corrupt evidence overwritten", err)
	}
}

func TestExpiredRestartFailsClosed(t *testing.T) {
	options, server := fixture(t, "https://127.0.0.1:8443")
	server.state.Expires = time.Now().Add(-time.Second)
	raw, err := json.Marshal(server.state)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(options.directory, "authority.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = loadAuthority(options.directory); err == nil {
		t.Fatal("restart extended expired authority")
	}
}

type gatedReader struct {
	reader  io.Reader
	entered chan struct{}
	release chan struct{}
}

func (reader *gatedReader) Read(buffer []byte) (int, error) {
	if reader.entered != nil {
		close(reader.entered)
		reader.entered = nil
		<-reader.release
	}
	return reader.reader.Read(buffer)
}

func TestRevocationSerializesWithEnrollment(t *testing.T) {
	options, server := fixture(t, "https://127.0.0.1:8443")
	entered, release := make(chan struct{}), make(chan struct{})
	body := &gatedReader{bytes.NewReader(receiptBytes(t, server)), entered, release}
	request := requestFor(server, http.MethodPost, endpoint(server, "enroll"), body)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- respond(server, request) }()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	err := revoke(ctx, options.directory)
	cancel()
	close(release)
	response := <-done
	if !errors.Is(err, context.DeadlineExceeded) || response.Code != http.StatusOK {
		t.Fatalf("revoke crossed active acceptance: revoke=%v status=%d", err, response.Code)
	}
	for range 2 {
		if err := revoke(context.Background(), options.directory); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := loadAuthority(options.directory); err == nil {
		t.Fatal("restart resurrected revoked authority")
	}
}

func TestExpiryAndAuthorityRevalidation(t *testing.T) {
	for _, mutation := range []string{"expired", "fence", "artifact"} {
		t.Run(mutation, func(t *testing.T) {
			options, server := fixture(t, "https://127.0.0.1:8443")
			entered, release := make(chan struct{}), make(chan struct{})
			body := &gatedReader{bytes.NewReader(receiptBytes(t, server)), entered, release}
			request := requestFor(server, http.MethodPost, endpoint(server, "enroll"), body)
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- respond(server, request) }()
			<-entered
			var err error
			switch mutation {
			case "expired":
				server.now = func() time.Time { return server.state.Expires }
			case "fence":
				expected := server.state.Document.Expected
				expected.Fence = "2"
				var raw []byte
				raw, err = json.Marshal(expected)
				if err == nil {
					err = os.WriteFile(filepath.Join(options.directory, "current.json"), raw, 0600)
				}
			case "artifact":
				err = os.WriteFile(options.rootfs, []byte("modified during receipt upload"), 0600)
			}
			close(release)
			response := <-done
			if err != nil {
				t.Fatal(err)
			}
			if response.Code != http.StatusServiceUnavailable {
				t.Fatalf("stale commit status %d", response.Code)
			}
			noReceipt(t, server)
			if mutation != "artifact" {
				for _, kind := range []string{"config", "rootfs", "enroll"} {
					if got := respond(server, requestFor(server, http.MethodGet, endpoint(server, kind), nil)); got.Code != http.StatusUnauthorized {
						t.Fatalf("stale %s status %d", kind, got.Code)
					}
				}
			}
		})
	}
}

func TestPrivateStateAndBootstrap(t *testing.T) {
	options, server := fixture(t, "https://127.0.0.1:8443")
	if err := filepath.Walk(options.directory, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Mode().Perm()&0077 != 0 {
			t.Errorf("nonprivate output %s: %v", path, info.Mode())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var source guestbootstrap.Document
	if err := readJSON(filepath.Join(options.directory, "medium-source.json"), &source); err != nil || source != server.state.Bootstrap {
		t.Fatalf("bootstrap source: %v", err)
	}
	frame, err := guestbootstrap.Encode(source)
	if err != nil {
		t.Fatal(err)
	}
	gotFrame, err := os.ReadFile(filepath.Join(options.directory, "medium.bin"))
	if err != nil || !bytes.Equal(frame, gotFrame) {
		t.Fatalf("bootstrap frame: %v", err)
	}
	for _, name := range []string{"authority.json", "current.json", "tls-key.pem", "authority.lock", "server.lock"} {
		path := filepath.Join(options.directory, name)
		if err = os.Chmod(path, 0644); err != nil {
			t.Fatal(err)
		}
		if _, err = privateFile(path, v2.MaxBytes); err == nil {
			t.Errorf("accepted public %s", name)
		}
		if err = os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, kind := range []string{"symlink", "fifo"} {
		path := filepath.Join(options.directory, kind)
		if kind == "symlink" {
			err = os.Symlink(filepath.Join(options.directory, "authority.json"), path)
		} else {
			err = unix.Mkfifo(path, 0600)
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err = privateFile(path, v2.MaxBytes); err == nil {
			t.Fatalf("accepted %s", kind)
		}
	}
	if err = os.Chmod(options.directory, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err = loadAuthority(options.directory); err == nil {
		t.Fatal("accepted public state directory")
	}
}

func TestServeLifecycleAndReadySummary(t *testing.T) {
	options, server := fixture(t, "https://127.0.0.1:8443")
	if err := serve(context.Background(), options.directory, "0.0.0.0:0"); err == nil {
		t.Fatal("accepted nonloopback listener")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, []string{"serve", "--state", options.directory, "--listen", "127.0.0.1:0"}) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("serve did not stop")
		}
		if _, err := os.Stat(filepath.Join(options.directory, "ready.json")); !errors.Is(err, os.ErrNotExist) {
			t.Error("ready summary survived shutdown")
		}
	})
	deadline := time.Now().Add(3 * time.Second)
	var ready struct {
		Origin      string      `json:"origin"`
		Listen      string      `json:"listen"`
		Expected    v2.Expected `json:"expected"`
		Expires     time.Time   `json:"expires"`
		ReceiptPath string      `json:"receiptPath"`
	}
	for {
		if err := readJSON(filepath.Join(options.directory, "ready.json"), &ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no ready summary")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ready.Origin != options.origin || ready.Expected != server.state.Document.Expected || !ready.Expires.Equal(server.state.Expires) || ready.ReceiptPath == "" {
		t.Fatal("incorrect ready summary")
	}
	raw, err := os.ReadFile(filepath.Join(options.directory, "ready.json"))
	if err != nil || bytes.Contains(raw, []byte(server.state.Bootstrap.Token)) || bytes.Contains(raw, []byte("PRIVATE KEY")) {
		t.Fatal("unsafe ready summary", err)
	}
	if err = serve(context.Background(), options.directory, "127.0.0.1:0"); err == nil {
		t.Fatal("second process served same authority")
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(server.state.Bootstrap.CAPEM))
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}, Timeout: time.Second}
	t.Cleanup(client.CloseIdleConnections)
	request, err := http.NewRequest(http.MethodGet, "https://"+ready.Listen+endpoint(server, "config"), nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+server.state.Bootstrap.Token)
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("real serve status %d", response.StatusCode)
	}
}

func TestCLIRejectsInvalidInputs(t *testing.T) {
	for _, args := range [][]string{nil, {"unknown"}, {"init", "--state", "relative"}, {"revoke", "extra"}, {"serve", "extra"}, {"init", "extra"}, {"serve", "--unknown"}} {
		if err := run(context.Background(), args); err == nil {
			t.Fatalf("accepted arguments %v", args)
		}
	}
	options, _ := fixture(t, "https://127.0.0.1:8443")
	for _, invalid := range []string{"ttl", "zero ttl", "subsecond ttl", "operation", "fence", "origin", "digest"} {
		candidate := options
		candidate.directory = filepath.Join(t.TempDir(), "fresh")
		switch invalid {
		case "ttl":
			candidate.ttl = 25 * time.Hour
		case "zero ttl":
			candidate.ttl = 0
		case "subsecond ttl":
			candidate.ttl = time.Nanosecond
		case "operation":
			candidate.operation = "production-operation"
		case "fence":
			candidate.fence = "0"
		case "origin":
			candidate.origin = "http://localhost:8443"
		case "digest":
			candidate.rootfs = options.config
		}
		if err := initialize(candidate); err == nil {
			t.Fatalf("accepted invalid %s", invalid)
		}
		if _, err := os.Stat(candidate.directory); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("invalid %s left state", invalid)
		}
	}
	if err := run(context.Background(), []string{"revoke", "--state", options.directory}); err != nil {
		t.Fatal(err)
	}
}
