package ipmi

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bougou/go-ipmi/pkg/bmc"
	"github.com/bougou/go-ipmi/pkg/clock"
	"github.com/bougou/go-ipmi/pkg/hal/mock"
	"github.com/bougou/go-ipmi/pkg/handlers"
	"github.com/bougou/go-ipmi/pkg/server"
	"github.com/bougou/go-ipmi/pkg/transport/udp"
	"github.com/bougou/go-ipmi/pkg/types"
)

const (
	username = "operator"
	password = "synthetic-secret"
)

type fakeBMC struct {
	port   int
	resets atomic.Int64
	code   types.CompletionCode
	silent bool
	server *server.Server
}

func startBMC(t *testing.T, configure func(*fakeBMC)) *fakeBMC {
	t.Helper()
	f := &fakeBMC{code: types.CodeOK}
	if configure != nil {
		configure(f)
	}
	b := bmc.New(bmc.DeviceInfo{IPMIVersion: 0x20}, [16]byte{}, mock.New(), bmc.WithClock(clock.Real))
	user, err := b.Users.Add(2, username)
	if err != nil {
		t.Fatal(err)
	}
	user.SetPassword([]byte(password))
	user.Enabled = true
	user.ChannelAccess[1] = bmc.UserChannelAccess{MaxPrivilege: bmc.PrivilegeLevelAdministrator, Enabled: true}
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	f.port = conn.LocalAddr().(*net.UDPAddr).Port
	registry := handlers.NewRegistry()
	handlers.RegisterAllHandlers(registry)
	registry.RegisterFunc(types.CommandColdReset, func(context.Context, *handlers.HandlerContext, []byte) ([]byte, types.CompletionCode, error) {
		f.resets.Add(1)
		if f.silent {
			go f.server.Close()
			time.Sleep(100 * time.Millisecond)
		}
		return nil, f.code, nil
	})
	f.server = server.NewServer(b, udp.Wrap(conn, udp.WithReadTimeout(100*time.Millisecond)), server.WithHandlerRegistry(registry))
	ctx, cancel := context.WithCancel(context.Background())
	go f.server.Serve(ctx)
	t.Cleanup(func() { cancel(); f.server.Close() })
	return f
}

func startProxy(t *testing.T, status int) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serveTunnel(conn, status)
		}
	}()
	return "http://" + listener.Addr().String()
}

func serveTunnel(conn net.Conn, status int) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	request, err := http.ReadRequest(reader)
	if err != nil {
		return
	}
	parts := strings.Split(strings.Trim(request.URL.Path, "/"), "/")
	if len(parts) != 5 || parts[0] != ".well-known" || parts[1] != "masque" || parts[2] != "udp" || request.Header.Get("Upgrade") != "connect-udp" {
		status = http.StatusBadRequest
	}
	var out io.Writer = conn
	switch status {
	case http.StatusSwitchingProtocols:
		fmt.Fprint(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: upgrade\r\nUpgrade: connect-udp\r\nCapsule-Protocol: ?1\r\n\r\n")
	case http.StatusOK:
		fmt.Fprint(conn, "HTTP/1.1 200 OK\r\ncapsule-protocol: ?1\r\nconnection: close\r\ntransfer-encoding: chunked\r\n\r\n")
		out = httputil.NewChunkedWriter(conn)
	default:
		fmt.Fprintf(conn, "HTTP/1.1 %d Refused\r\ncontent-length: 0\r\nconnection: close\r\n\r\n", status)
		return
	}
	upstream, err := net.Dial("udp", net.JoinHostPort(parts[3], parts[4]))
	if err != nil {
		return
	}
	defer upstream.Close()
	go func() {
		buffer := make([]byte, maxDatagram)
		for {
			n, err := upstream.Read(buffer)
			if err != nil {
				return
			}
			out.Write([]byte{0x21, 1, 'x'})
			out.Write(append(append(appendVarint([]byte{0}, uint64(n+1)), 0), buffer[:n]...))
		}
	}()
	for {
		if _, err := readVarint(reader); err != nil {
			return
		}
		length, err := readVarint(reader)
		if err != nil {
			return
		}
		value := make([]byte, length)
		if _, err := io.ReadFull(reader, value); err != nil {
			return
		}
		upstream.Write(value[1:])
	}
}

func TestAColdResetIsSentOnce(t *testing.T) {
	for name, proxied := range map[string]int{"directly": 0, "through a proxy that answers 101": http.StatusSwitchingProtocols, "through a proxy that answers 200": http.StatusOK} {
		t.Run(name, func(t *testing.T) {
			b := startBMC(t, nil)
			var dial Dial
			if proxied != 0 {
				var err error
				if dial, err = ProxyDial(startProxy(t, proxied), time.Second); err != nil {
					t.Fatal(err)
				}
			}
			if err := coldReset(context.Background(), "127.0.0.1", b.port, username, password, dial); err != nil || b.resets.Load() != 1 {
				t.Fatalf("%v, %d resets", err, b.resets.Load())
			}
		})
	}
}

func TestABMCThatDropsBeforeItAnswersWasReset(t *testing.T) {
	b := startBMC(t, func(f *fakeBMC) { f.silent = true })
	if err := coldReset(context.Background(), "127.0.0.1", b.port, username, password, nil); err != nil || b.resets.Load() == 0 {
		t.Fatalf("%v, %d resets", err, b.resets.Load())
	}
}

func TestNothingIsResetWithoutALogin(t *testing.T) {
	for name, c := range map[string]struct {
		username, password string
		want               error
	}{
		"another password":      {username, "another-secret", ErrLogin},
		"a long password":       {username, strings.Repeat("a", maxPasswordLength+1), ErrCredential},
		"no password":           {username, "", ErrCredential},
		"a long username":       {strings.Repeat("a", maxUserNameLength+1), password, ErrCredential},
		"a user it has not got": {"stranger", password, ErrLogin},
	} {
		t.Run(name, func(t *testing.T) {
			b := startBMC(t, nil)
			err := coldReset(context.Background(), "127.0.0.1", b.port, c.username, c.password, nil)
			if !errors.Is(err, c.want) || b.resets.Load() != 0 {
				t.Fatalf("%v, %d resets", err, b.resets.Load())
			}
			if c.password != "" && strings.Contains(err.Error(), c.password) {
				t.Fatal("the error carries the password")
			}
		})
	}
}

func TestARefusedResetIsAnError(t *testing.T) {
	b := startBMC(t, func(f *fakeBMC) { f.code = types.CodeInsufficientPrivilege })
	if err := coldReset(context.Background(), "127.0.0.1", b.port, username, password, nil); !errors.Is(err, ErrRefused) {
		t.Fatal(err)
	}
}

func TestAClosedPathEndsInTime(t *testing.T) {
	dial, err := ProxyDial(startProxy(t, http.StatusForbidden), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := coldReset(context.Background(), "127.0.0.1", 1, username, password, dial); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	silent, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	started := time.Now()
	if err := coldReset(ctx, "127.0.0.1", silent.LocalAddr().(*net.UDPAddr).Port, username, password, nil); !errors.Is(err, ErrUnavailable) || time.Since(started) > 3*time.Second {
		t.Fatalf("%v after %s", err, time.Since(started))
	}
}

func TestTunnelDeadlines(t *testing.T) {
	dial, err := ProxyDial(startProxy(t, http.StatusOK), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := dial(context.Background(), "udp", "127.0.0.1:9")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, wait := range []time.Duration{20 * time.Millisecond, -time.Second, 20 * time.Millisecond} {
		if err := conn.SetDeadline(time.Now().Add(wait)); err != nil {
			t.Fatal(err)
		}
		var timeout net.Error
		if _, err := conn.Read(make([]byte, 10)); !errors.As(err, &timeout) || !timeout.Timeout() {
			t.Fatalf("read after %s: %v", wait, err)
		}
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(20*time.Millisecond, func() { conn.SetDeadline(time.Now()) })
	if _, err := conn.Read(make([]byte, 10)); err == nil {
		t.Fatal("a read outlived its deadline")
	}
}

func TestProxyAddresses(t *testing.T) {
	for address, valid := range map[string]bool{"": true, "http://192.0.2.1:3128": true, "socks5://192.0.2.1:1080": false, "http://user@192.0.2.1:3128": false, "https://192.0.2.1": false} {
		if _, err := ProxyDial(address, time.Second); (err == nil) != valid {
			t.Errorf("%q: %v", address, err)
		}
	}
	if err := ColdReset(context.Background(), "https://bmc.example.invalid:443", username, password, nil); err == nil {
		t.Error("a name was resolved for IPMI")
	}
}
