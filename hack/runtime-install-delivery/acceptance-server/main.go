package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"go.datum.net/fleet/internal/guestbootstrap"
	"go.datum.net/fleet/internal/guestinstall"
	v2 "go.datum.net/fleet/internal/runtimeproofv2"
	"golang.org/x/sys/unix"
)

type retained struct {
	Schema    string                  `json:"schema"`
	Document  guestinstall.Document   `json:"document"`
	Bootstrap guestbootstrap.Document `json:"bootstrap"`
	RootFS    string                  `json:"rootfs"`
	Expires   time.Time               `json:"expires"`
}

type authority struct {
	directory string
	state     retained
	store     *v2.FileStore
	now       func() time.Time
}

type initOptions struct {
	directory, config, rootfs, operation, fence, origin string
	ttl                                                 time.Duration
}

func privateDirectory(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return errors.New("absolute clean private directory required")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode().Perm()&0077 != 0 || stat.Uid != uint32(os.Geteuid()) {
		return errors.New("directory must be private and owned by this user")
	}
	return nil
}

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}

func writeNew(path string, raw []byte) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err = file.Write(raw); err != nil {
		return err
	}
	if err = file.Sync(); err != nil {
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

func writeJSON(path string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return writeNew(path, append(raw, '\n'))
}

func readJSON(path string, value any) error {
	raw, err := privateFile(path, v2.MaxBytes)
	if err != nil {
		return err
	}
	return guestinstall.Decode(raw, value)
}

func openPrivate(path string, flags int) (*os.File, error) {
	file, err := os.OpenFile(path, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || stat.Uid != uint32(os.Geteuid()) {
		file.Close()
		return nil, errors.New("file must be private, regular and owned by this user")
	}
	return file, nil
}

func privateFile(path string, limit int64) ([]byte, error) {
	file, err := openPrivate(path, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, errors.New("private input exceeds bound")
	}
	return raw, nil
}

func openRootFS(path, digest string) (*os.File, int64, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, 0, errors.New("absolute clean rootfs path required")
	}
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, 0, err
	}
	fail := func() (*os.File, int64, error) {
		file.Close()
		return nil, 0, errors.New("rootfs digest, type, or size mismatch")
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > guestinstall.MaxRootFS {
		return fail()
	}
	hash := sha256.New()
	count, err := io.Copy(hash, io.LimitReader(file, guestinstall.MaxRootFS+1))
	if err != nil || count != info.Size() || "sha256:"+hex.EncodeToString(hash.Sum(nil)) != digest {
		return fail()
	}
	if _, err = file.Seek(0, io.SeekStart); err != nil {
		return fail()
	}
	return file, count, nil
}

func initialize(options initOptions) error {
	if !filepath.IsAbs(options.directory) || filepath.Clean(options.directory) != options.directory || !strings.HasPrefix(options.operation, "synthetic-") || options.ttl <= 0 || options.ttl > 24*time.Hour {
		return errors.New("fresh absolute state directory, synthetic operation and TTL in (0,24h] required")
	}
	input, err := os.OpenFile(options.config, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer input.Close()
	info, err := input.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > v2.MaxBytes {
		return errors.New("bounded regular config required")
	}
	raw, err := io.ReadAll(io.LimitReader(input, v2.MaxBytes+1))
	if err != nil {
		return err
	}
	var config v2.Config
	if err = guestinstall.Decode(raw, &config); err != nil {
		return err
	}
	canonical, err := config.Canonical()
	if err != nil {
		return err
	}
	expected := v2.Expected{OperationUID: options.operation, Fence: options.fence, InstallationIncarnation: config.InstallationIncarnation, ImageDigest: config.ImageDigest, ConfigDigest: v2.Hash(canonical), Disk: config.Disk, BootPermanentMAC: config.BootPermanentMAC, Firmware: config.Firmware}
	if err = expected.Validate(); err != nil {
		return err
	}
	rootfs, _, err := openRootFS(options.rootfs, expected.ImageDigest)
	if err != nil {
		return err
	}
	rootfs.Close()
	token, err := v2.NewNonce()
	if err != nil {
		return err
	}
	key := strings.TrimPrefix(v2.Hash([]byte(expected.OperationUID)), "sha256:")[:16]
	bootstrap := guestinstall.Bootstrap{Origin: options.origin, OperationKey: key, Token: token, CAFile: filepath.Join(options.directory, "ca.pem")}
	if err = bootstrap.Validate(); err != nil {
		return err
	}
	document := guestinstall.Document{Schema: "fleet-runtime-install/v3", Expected: expected, Config: config, EnrollmentURL: options.origin + "/runtime-enroll-v3/" + key}
	if _, err = document.Validate(bootstrap); err != nil {
		return err
	}
	encodedDocument, err := json.Marshal(document)
	if err != nil || len(encodedDocument) > v2.MaxBytes {
		return errors.New("delivery document exceeds bound")
	}
	now := time.Now().UTC().Truncate(time.Second)
	expires := now.Add(options.ttl).Truncate(time.Second)
	if !expires.After(time.Now()) {
		return errors.New("TTL must leave a future certificate-second deadline")
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return err
	}
	certificate := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "synthetic-local-fleet-acceptance"}, NotBefore: now.Add(-time.Minute), NotAfter: expires, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	origin, _ := url.Parse(options.origin)
	if address := net.ParseIP(origin.Hostname()); address != nil {
		certificate.IPAddresses = []net.IP{address}
	} else {
		certificate.DNSNames = []string{origin.Hostname()}
	}
	der, err := x509.CreateCertificate(rand.Reader, certificate, certificate, public, private)
	if err != nil {
		return err
	}
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	privateDER, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		return err
	}
	medium := guestbootstrap.Document{Origin: options.origin, OperationKey: key, Token: token, CAPEM: string(ca)}
	frame, err := guestbootstrap.Encode(medium)
	if err != nil {
		return err
	}
	state := retained{Schema: "fleet-acceptance-authority/v3", Document: document, Bootstrap: medium, RootFS: options.rootfs, Expires: certificate.NotAfter}
	stateRaw, err := json.Marshal(state)
	if err != nil || len(stateRaw) > v2.MaxBytes {
		return errors.New("retained authority exceeds bound")
	}
	if err = os.Mkdir(options.directory, 0700); err != nil {
		return err
	}
	if err = privateDirectory(options.directory); err != nil {
		return err
	}
	files := []struct {
		name string
		raw  []byte
	}{
		{"authority.json", stateRaw}, {"document.json", encodedDocument}, {"ca.pem", ca},
		{"tls-key.pem", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateDER})},
		{"medium.bin", frame}, {"authority.lock", nil},
		{"server.lock", nil},
	}
	for _, file := range files {
		if err = writeNew(filepath.Join(options.directory, file.name), file.raw); err != nil {
			return err
		}
	}
	if err = writeJSON(filepath.Join(options.directory, "medium-source.json"), medium); err != nil {
		return err
	}
	if _, err = v2.NewFileStore(filepath.Join(options.directory, "receipts")); err != nil {
		return err
	}
	if err = writeJSON(filepath.Join(options.directory, "current.json"), expected); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(options.directory))
}

func loadAuthority(directory string) (*authority, error) {
	if err := privateDirectory(directory); err != nil {
		return nil, err
	}
	var state retained
	if err := readJSON(filepath.Join(directory, "authority.json"), &state); err != nil {
		return nil, err
	}
	if state.Schema != "fleet-acceptance-authority/v3" {
		return nil, errors.New("unsupported acceptance authority schema; initialize fresh v3 state")
	}
	bootstrap := guestinstall.Bootstrap{Origin: state.Bootstrap.Origin, OperationKey: state.Bootstrap.OperationKey, Token: state.Bootstrap.Token, CAFile: filepath.Join(directory, "ca.pem")}
	if _, err := guestbootstrap.Encode(state.Bootstrap); err != nil {
		return nil, err
	}
	if _, err := state.Document.Validate(bootstrap); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(state.Document.Expected.OperationUID, "synthetic-") || state.Expires.IsZero() {
		return nil, errors.New("invalid synthetic authority")
	}
	if err := privateDirectory(filepath.Join(directory, "receipts")); err != nil {
		return nil, err
	}
	store, err := v2.NewFileStore(filepath.Join(directory, "receipts"))
	if err != nil {
		return nil, err
	}
	server := &authority{directory: directory, state: state, store: store, now: time.Now}
	if err = server.current(context.Background(), state.Document.Expected); err != nil {
		return nil, err
	}
	prior, err := store.Load(context.Background(), state.Document.Expected.OperationUID)
	if err == nil && prior.Expected != state.Document.Expected {
		return nil, errors.New("retained receipt belongs to different authority")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	file, _, err := openRootFS(state.RootFS, state.Document.Expected.ImageDigest)
	if err != nil {
		return nil, err
	}
	file.Close()
	return server, nil
}

func (server *authority) current(ctx context.Context, expected v2.Expected) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if expected != server.state.Document.Expected || !server.now().Before(server.state.Expires) {
		return errors.New("synthetic operation expired or changed")
	}
	var current v2.Expected
	if err := readJSON(filepath.Join(server.directory, "current.json"), &current); err != nil {
		return err
	}
	if current != expected {
		return errors.New("synthetic operation no longer current")
	}
	return nil
}

func lockAuthority(ctx context.Context, directory string, exclusive bool) (*os.File, error) {
	file, err := openPrivate(filepath.Join(directory, "authority.lock"), os.O_RDWR)
	if err != nil {
		return nil, err
	}
	mode := unix.LOCK_SH
	if exclusive {
		mode = unix.LOCK_EX
	}
	for {
		if err = ctx.Err(); err != nil {
			file.Close()
			return nil, err
		}
		err = unix.Flock(int(file.Fd()), mode|unix.LOCK_NB)
		if err == nil {
			return file, nil
		}
		if err != unix.EWOULDBLOCK {
			file.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			file.Close()
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func unlock(file *os.File) { _ = unix.Flock(int(file.Fd()), unix.LOCK_UN); _ = file.Close() }

func revoke(ctx context.Context, directory string) error {
	if err := privateDirectory(directory); err != nil {
		return err
	}
	lock, err := lockAuthority(ctx, directory, true)
	if err != nil {
		return err
	}
	defer unlock(lock)
	if err = os.Remove(filepath.Join(directory, "current.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncDirectory(directory)
}

func (server *authority) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("X-Content-Type-Options", "nosniff")
	key := server.state.Bootstrap.OperationKey
	configPath := "/runtime-install-v3/" + key + "/config"
	rootfsPath := "/runtime-install-v3/" + key + "/rootfs"
	enrollPath := "/runtime-enroll-v3/" + key
	if request.URL.RawPath != "" || request.URL.RawQuery != "" || request.URL.ForceQuery || request.URL.Fragment != "" || (request.URL.Path != configPath && request.URL.Path != rootfsPath && request.URL.Path != enrollPath) {
		http.Error(writer, "unknown exact endpoint", http.StatusNotFound)
		return
	}
	if request.TLS == nil || len(request.Header.Values("Authorization")) != 1 {
		http.Error(writer, "unauthorized", http.StatusUnauthorized)
		return
	}
	want := sha256.Sum256([]byte("Bearer " + server.state.Bootstrap.Token))
	got := sha256.Sum256([]byte(request.Header.Get("Authorization")))
	if subtle.ConstantTimeCompare(want[:], got[:]) != 1 {
		http.Error(writer, "unauthorized", http.StatusUnauthorized)
		return
	}
	lock, err := lockAuthority(request.Context(), server.directory, false)
	if err != nil {
		http.Error(writer, "authority unavailable", http.StatusServiceUnavailable)
		return
	}
	defer unlock(lock)
	if server.current(request.Context(), server.state.Document.Expected) != nil {
		http.Error(writer, "operation not current", http.StatusUnauthorized)
		return
	}
	if request.URL.Path == enrollPath {
		authorizer := v2.BearerAuthorizer{EndpointPath: enrollPath, Token: server.state.Bootstrap.Token, Expected: server.state.Document.Expected, Current: server.current}
		handler := v2.Handler{Store: server.store, Authorize: authorizer.Authorize, CommitGuard: func(request *http.Request, expected v2.Expected, commit func() (v2.Accepted, error)) (v2.Accepted, error) {
			file, _, err := openRootFS(server.state.RootFS, expected.ImageDigest)
			if err != nil {
				return v2.Accepted{}, err
			}
			file.Close()
			if err = server.current(request.Context(), expected); err != nil {
				return v2.Accepted{}, err
			}
			return commit()
		}}
		handler.ServeHTTP(writer, request)
		return
	}
	if request.Method != http.MethodGet {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	file, size, err := openRootFS(server.state.RootFS, server.state.Document.Expected.ImageDigest)
	if err != nil {
		http.Error(writer, "artifact unavailable", http.StatusServiceUnavailable)
		return
	}
	defer file.Close()
	if server.current(request.Context(), server.state.Document.Expected) != nil {
		http.Error(writer, "operation not current", http.StatusUnauthorized)
		return
	}
	if request.URL.Path == configPath {
		writer.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(writer).Encode(server.state.Document)
		return
	}
	writer.Header().Set("Content-Type", "application/octet-stream")
	writer.Header().Set("Content-Length", fmt.Sprint(size))
	if _, err := io.CopyN(writer, file, size); err != nil {
		panic(http.ErrAbortHandler)
	}
}

func (server *authority) certificate() (tls.Certificate, error) {
	key, err := privateFile(filepath.Join(server.directory, "tls-key.pem"), 16384)
	if err != nil {
		return tls.Certificate{}, err
	}
	pair, err := tls.X509KeyPair([]byte(server.state.Bootstrap.CAPEM), key)
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return tls.Certificate{}, err
	}
	origin, _ := url.Parse(server.state.Bootstrap.Origin)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(server.state.Bootstrap.CAPEM))
	if _, err = leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: origin.Hostname(), CurrentTime: server.now()}); err != nil {
		return tls.Certificate{}, err
	}
	if server.state.Expires.After(leaf.NotAfter) {
		return tls.Certificate{}, errors.New("authority outlives TLS certificate")
	}
	return pair, nil
}

func serve(ctx context.Context, directory, address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		return errors.New("numeric loopback listener required")
	}
	server, err := loadAuthority(directory)
	if err != nil {
		return err
	}
	processLock, err := openPrivate(filepath.Join(directory, "server.lock"), os.O_RDWR)
	if err != nil {
		return err
	}
	defer processLock.Close()
	if err = unix.Flock(int(processLock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return errors.New("authority already serving")
	}
	defer unlock(processLock)
	pair, err := server.certificate()
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	defer listener.Close()
	httpServer := &http.Server{Handler: server, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 5 * time.Minute, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192, ErrorLog: log.New(io.Discard, "", 0), TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}}}
	ready := struct {
		Origin      string      `json:"origin"`
		Listen      string      `json:"listen"`
		Expected    v2.Expected `json:"expected"`
		Expires     time.Time   `json:"expires"`
		ReceiptPath string      `json:"receiptPath"`
	}{server.state.Bootstrap.Origin, listener.Addr().String(), server.state.Document.Expected, server.state.Expires, filepath.Join(directory, "receipts", strings.TrimPrefix(v2.Hash([]byte(server.state.Document.Expected.OperationUID)), "sha256:")+".json")}
	if err = os.Remove(filepath.Join(directory, "ready.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err = writeJSON(filepath.Join(directory, "ready.json"), ready); err != nil {
		return err
	}
	defer os.Remove(filepath.Join(directory, "ready.json"))
	stop := context.AfterFunc(ctx, func() { _ = httpServer.Close() })
	defer stop()
	err = httpServer.ServeTLS(listener, "", "")
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("use init, serve, or revoke")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	directory := flags.String("state", "", "absolute private state directory")
	switch args[0] {
	case "init":
		config := flags.String("config", "", "existing v2.Config JSON")
		rootfs := flags.String("rootfs", "", "absolute rootfs archive path")
		operation := flags.String("operation", "", "synthetic- prefixed operation UID")
		fence := flags.String("fence", "1", "positive decimal fence")
		origin := flags.String("origin", "", "guest-reachable HTTPS origin")
		ttl := flags.Duration("ttl", time.Hour, "fixed authority lifetime, maximum 24h")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 {
			return errors.New("unexpected arguments")
		}
		return initialize(initOptions{*directory, *config, *rootfs, *operation, *fence, *origin, *ttl})
	case "serve":
		listen := flags.String("listen", "127.0.0.1:8443", "numeric loopback listener")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 {
			return errors.New("unexpected arguments")
		}
		return serve(ctx, *directory, *listen)
	case "revoke":
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 {
			return errors.New("unexpected arguments")
		}
		return revoke(ctx, *directory)
	default:
		return errors.New("use init, serve, or revoke")
	}
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "synthetic acceptance authority failed (inspect private inputs; no installation readiness implied)")
		os.Exit(1)
	}
}
