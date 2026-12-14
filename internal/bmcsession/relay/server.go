package relay

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Tokens looks up the registration token of a site.
type Tokens interface {
	// Token returns the site's token, or false if the site has none.
	Token(site string) (string, bool, error)
}

// DirTokens reads each site's token from a file named for the site in a
// directory, such as a mounted Secret whose keys are site names. It reads
// the file on every registration, so a rotated Secret applies without a
// restart.
type DirTokens string

func (d DirTokens) Token(site string) (string, bool, error) {
	if !ValidSite(site) {
		return "", false, nil
	}
	data, err := os.ReadFile(filepath.Join(string(d), site))
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	token := strings.TrimSpace(string(data))
	return token, token != "", nil
}

// StaticTokens is a fixed site to token map, for tests.
type StaticTokens map[string]string

func (s StaticTokens) Token(site string) (string, bool, error) {
	token, ok := s[site]
	return token, ok && token != "", nil
}

// Defaults for the server's bounds.
const (
	DefaultMaxRoutes        = 1024
	DefaultMaxRoutesPerSite = 256
	DefaultMaxConns         = 4096
	DefaultPrefaceTimeout   = 10 * time.Second
)

// Server is the relay.
type Server struct {
	Tokens Tokens
	// MaxRoutes bounds the routes held at once, and MaxRoutesPerSite the
	// routes of one site. MaxConns bounds open connections of every kind.
	MaxRoutes        int
	MaxRoutesPerSite int
	MaxConns         int
	// PrefaceTimeout bounds the time to send a preface line.
	PrefaceTimeout time.Duration
	Logger         *slog.Logger

	mu        sync.Mutex
	routes    map[string]*held
	perSite   map[string]int
	conns     map[net.Conn]struct{}
	listeners map[net.Listener]struct{}
	closing   bool
	stop      chan struct{}
	active    sync.WaitGroup
}

// held is a route a site holds open.
type held struct {
	site   string
	conn   net.Conn
	paired chan pairing
}

type pairing struct {
	client net.Conn
	done   chan struct{}
}

// ErrServerClosed is returned by Serve after Shutdown.
var ErrServerClosed = errors.New("relay: server closed")

func (s *Server) init() {
	if s.routes == nil {
		s.routes = map[string]*held{}
		s.perSite = map[string]int{}
		s.conns = map[net.Conn]struct{}{}
		s.listeners = map[net.Listener]struct{}{}
		s.stop = make(chan struct{})
	}
}

// Serve accepts connections on l, which must already carry the outer TLS,
// until l fails or Shutdown is called.
func (s *Server) Serve(l net.Listener) error {
	s.mu.Lock()
	s.init()
	if s.closing {
		s.mu.Unlock()
		return ErrServerClosed
	}
	s.listeners[l] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.listeners, l)
		s.mu.Unlock()
	}()
	for {
		c, err := l.Accept()
		if err != nil {
			s.mu.Lock()
			closing := s.closing
			s.mu.Unlock()
			if closing {
				return ErrServerClosed
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			return err
		}
		if !s.track(c) {
			// The refusal may need a TLS handshake, so it never blocks
			// the accept loop.
			go func() {
				_ = c.SetDeadline(time.Now().Add(time.Second))
				_ = reply(c, "ERROR "+CodeLimit)
				_ = c.Close()
			}()
			continue
		}
		s.active.Add(1)
		go func() {
			defer s.active.Done()
			defer s.untrack(c)
			s.handle(c)
		}()
	}
}

// Shutdown stops accepting, releases every held route so its site can
// register again elsewhere, and waits for spliced streams to end until ctx
// ends. Then it closes the rest.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.init()
	if !s.closing {
		s.closing = true
		close(s.stop)
	}
	for l := range s.listeners {
		_ = l.Close()
	}
	s.mu.Unlock()
	done := make(chan struct{})
	go func() { s.active.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		s.mu.Lock()
		for c := range s.conns {
			_ = c.Close()
		}
		s.mu.Unlock()
		<-done
		return ctx.Err()
	}
}

func (s *Server) track(c net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || len(s.conns) >= orDefault(s.MaxConns, DefaultMaxConns) {
		return false
	}
	s.conns[c] = struct{}{}
	return true
}

func (s *Server) untrack(c net.Conn) {
	_ = c.Close()
	s.mu.Lock()
	delete(s.conns, c)
	s.mu.Unlock()
}

func (s *Server) handle(c net.Conn) {
	_ = c.SetReadDeadline(time.Now().Add(durationOr(s.PrefaceTimeout, DefaultPrefaceTimeout)))
	line, err := readLine(c)
	if err != nil {
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	fields := strings.Split(line, " ")
	switch {
	case len(fields) == 4 && fields[0] == "REGISTER":
		s.register(c, fields[1], fields[2], fields[3])
	case len(fields) == 2 && fields[0] == "CONNECT":
		s.connect(c, fields[1])
	default:
		_ = reply(c, "ERROR "+CodeBadPreface)
	}
}

func (s *Server) authorized(site, token string) bool {
	if !ValidSite(site) || !tokenPattern.MatchString(token) || s.Tokens == nil {
		return false
	}
	want, ok, err := s.Tokens.Token(site)
	if err != nil {
		s.logger().Error("reading a site's relay token failed", "site", site, "error", err)
		return false
	}
	if !ok {
		return false
	}
	a, b := sha256.Sum256([]byte(token)), sha256.Sum256([]byte(want))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

func (s *Server) register(c net.Conn, site, route, token string) {
	if !s.authorized(site, token) {
		s.logger().Info("refused a site registration", "site", site)
		_ = reply(c, "ERROR "+CodeUnauthorized)
		return
	}
	if !ValidRoute(route) {
		_ = reply(c, "ERROR "+CodeBadPreface)
		return
	}
	h := &held{site: site, conn: c, paired: make(chan pairing, 1)}
	s.mu.Lock()
	switch {
	case s.closing:
		s.mu.Unlock()
		_ = reply(c, "ERROR "+CodeShuttingDown)
		return
	case s.routes[route] != nil:
		s.mu.Unlock()
		_ = reply(c, "ERROR "+CodeRouteExists)
		return
	case len(s.routes) >= orDefault(s.MaxRoutes, DefaultMaxRoutes) || s.perSite[site] >= orDefault(s.MaxRoutesPerSite, DefaultMaxRoutesPerSite):
		s.mu.Unlock()
		_ = reply(c, "ERROR "+CodeLimit)
		return
	}
	s.routes[route] = h
	s.perSite[site]++
	s.mu.Unlock()
	if err := reply(c, "WAIT"); err != nil {
		s.release(route, h)
		return
	}
	// The site sends nothing until it is paired, so a read returns only
	// when the site goes away, breaks the protocol, or is interrupted for a
	// pairing.
	readErr := make(chan error, 1)
	go func() {
		one := make([]byte, 1)
		n, err := c.Read(one)
		if n > 0 && err == nil {
			err = errors.New("site sent data before it was paired")
		}
		readErr <- err
	}()
	select {
	case p := <-h.paired:
		_ = c.SetReadDeadline(time.Now())
		err := <-readErr
		var ne net.Error
		if !errors.As(err, &ne) || !ne.Timeout() {
			_ = p.client.Close()
			close(p.done)
			return
		}
		_ = c.SetReadDeadline(time.Time{})
		s.splice(c, p)
	case <-readErr:
		s.abandon(route, h)
	case <-s.stop:
		_ = reply(c, "ERROR "+CodeShuttingDown)
		_ = c.Close()
		<-readErr
		s.abandon(route, h)
	}
}

// abandon releases a route its site gave up. If a connector claimed it
// first, the connector is closed too.
func (s *Server) abandon(route string, h *held) {
	if s.release(route, h) {
		return
	}
	p := <-h.paired
	_ = p.client.Close()
	close(p.done)
}

// release removes a held route and reports whether it was still held.
func (s *Server) release(route string, h *held) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.routes[route] != h {
		return false
	}
	delete(s.routes, route)
	s.perSite[h.site]--
	if s.perSite[h.site] <= 0 {
		delete(s.perSite, h.site)
	}
	return true
}

func (s *Server) connect(c net.Conn, route string) {
	if !ValidRoute(route) {
		_ = reply(c, "ERROR "+CodeBadPreface)
		return
	}
	s.mu.Lock()
	h := s.routes[route]
	if h != nil {
		delete(s.routes, route)
		s.perSite[h.site]--
		if s.perSite[h.site] <= 0 {
			delete(s.perSite, h.site)
		}
	}
	s.mu.Unlock()
	if h == nil {
		_ = reply(c, "ERROR "+CodeRouteUnavailable)
		return
	}
	p := pairing{client: c, done: make(chan struct{})}
	h.paired <- p
	<-p.done
}

// splice tells both sides they are paired, then copies bytes both ways
// until either side ends.
func (s *Server) splice(site net.Conn, p pairing) {
	defer close(p.done)
	if reply(site, "PAIRED") != nil || reply(p.client, "PAIRED") != nil {
		_ = site.Close()
		_ = p.client.Close()
		return
	}
	var once sync.Once
	closeBoth := func() { _ = site.Close(); _ = p.client.Close() }
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, _ = io.Copy(site, p.client); once.Do(closeBoth) }()
	go func() { defer wg.Done(); _, _ = io.Copy(p.client, site); once.Do(closeBoth) }()
	wg.Wait()
}

// Routes reports the number of routes held.
func (s *Server) Routes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.routes)
}

func (s *Server) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

func orDefault(v, d int) int {
	if v > 0 {
		return v
	}
	return d
}

func durationOr(v, d time.Duration) time.Duration {
	if v > 0 {
		return v
	}
	return d
}
