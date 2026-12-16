package ipmi

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"
)

const maxDatagram = 4096

var errProxy = errors.New("ipmi: the BMC proxy is unavailable or refused the UDP tunnel")

func ProxyDial(address string, timeout time.Duration) (Dial, error) {
	if address == "" {
		return nil, nil
	}
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "http" || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || timeout <= 0 {
		return nil, errors.New("ipmi: IPMI reaches a BMC through a proxy only at http://host:port")
	}
	return func(ctx context.Context, _, target string) (net.Conn, error) {
		conn, err := (&net.Dialer{Timeout: timeout}).DialContext(ctx, "tcp", u.Host)
		if err != nil {
			return nil, errProxy
		}
		tunnel, err := open(ctx, conn, u.Host, target, timeout)
		if err != nil {
			conn.Close()
			return nil, errProxy
		}
		return tunnel, nil
	}, nil
}

func open(ctx context.Context, conn net.Conn, proxy, target string, timeout time.Duration) (net.Conn, error) {
	host, port, err := net.SplitHostPort(target)
	if err != nil || net.ParseIP(host) == nil {
		return nil, errors.New("ipmi: a tunnel target is IP:port")
	}
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()
	if _, err := fmt.Fprintf(conn, "GET /.well-known/masque/udp/%s/%s/ HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: connect-udp\r\nCapsule-Protocol: ?1\r\n\r\n",
		strings.ReplaceAll(host, ":", "%3A"), port, proxy); err != nil {
		return nil, err
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, nil)
	if err != nil {
		return nil, err
	}
	var capsules io.Reader = reader
	switch {
	case response.StatusCode == http.StatusSwitchingProtocols && strings.EqualFold(response.Header.Get("Upgrade"), "connect-udp"):
	case response.StatusCode == http.StatusOK && response.Header.Get("Capsule-Protocol") == "?1" && len(response.TransferEncoding) == 1:
		capsules = httputil.NewChunkedReader(reader)
	default:
		return nil, errors.New("ipmi: the proxy did not open the tunnel")
	}
	if !stop() {
		return nil, ctx.Err()
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	t := &tunnel{Conn: conn, datagrams: make(chan []byte, 16), closed: make(chan struct{}), deadline: make(chan struct{})}
	go t.receive(bufio.NewReader(capsules))
	return t, nil
}

type tunnel struct {
	net.Conn
	datagrams chan []byte
	closed    chan struct{}

	mu       sync.Mutex
	timer    *time.Timer
	deadline chan struct{}
}

func (t *tunnel) receive(reader *bufio.Reader) {
	defer close(t.closed)
	for {
		kind, err := readVarint(reader)
		if err != nil {
			return
		}
		length, err := readVarint(reader)
		if err != nil || length > maxDatagram {
			return
		}
		value := make([]byte, length)
		if _, err := io.ReadFull(reader, value); err != nil {
			return
		}
		if kind != 0 || len(value) == 0 || value[0] != 0 {
			continue
		}
		select {
		case t.datagrams <- value[1:]:
		default:
		}
	}
}

func (t *tunnel) Read(buffer []byte) (int, error) {
	t.mu.Lock()
	deadline := t.deadline
	t.mu.Unlock()
	select {
	case <-deadline:
		return 0, timeoutError{}
	default:
	}
	select {
	case datagram := <-t.datagrams:
		return copy(buffer, datagram), nil
	case <-t.closed:
		return 0, net.ErrClosed
	case <-deadline:
		return 0, timeoutError{}
	}
}

func (t *tunnel) Write(datagram []byte) (int, error) {
	if len(datagram) >= maxDatagram {
		return 0, errors.New("ipmi: the datagram is too large")
	}
	capsule := append(appendVarint([]byte{0}, uint64(len(datagram)+1)), 0)
	if _, err := t.Conn.Write(append(capsule, datagram...)); err != nil {
		return 0, err
	}
	return len(datagram), nil
}

func (t *tunnel) SetDeadline(at time.Time) error {
	return errors.Join(t.SetReadDeadline(at), t.Conn.SetWriteDeadline(at))
}

func (t *tunnel) SetReadDeadline(at time.Time) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.timer != nil && !t.timer.Stop() {
		<-t.deadline
	}
	t.timer = nil
	expired := false
	select {
	case <-t.deadline:
		expired = true
	default:
	}
	if !at.IsZero() && time.Until(at) <= 0 {
		if !expired {
			close(t.deadline)
		}
		return nil
	}
	if expired {
		t.deadline = make(chan struct{})
	}
	if !at.IsZero() {
		deadline := t.deadline
		t.timer = time.AfterFunc(time.Until(at), func() { close(deadline) })
	}
	return nil
}

type timeoutError struct{}

func (timeoutError) Error() string   { return "ipmi: i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

func readVarint(reader *bufio.Reader) (uint64, error) {
	first, err := reader.ReadByte()
	if err != nil {
		return 0, err
	}
	value := uint64(first & 0x3f)
	for range 1<<(first>>6) - 1 {
		next, err := reader.ReadByte()
		if err != nil {
			return 0, err
		}
		value = value<<8 | uint64(next)
	}
	return value, nil
}

func appendVarint(out []byte, value uint64) []byte {
	if value < 1<<6 {
		return append(out, byte(value))
	}
	return binary.BigEndian.AppendUint16(out, uint16(value)|1<<14)
}
