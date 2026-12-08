package osinstall

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// rangeMirror serves the image with http.ServeContent, which honours Range
// and If-Range, and can cut each response short after a number of body
// bytes.
type rangeMirror struct {
	mu    sync.Mutex
	image []byte
	etag  string
	// cuts[n] is how many body bytes response n carries before the
	// connection is dropped; responses past the list are whole.
	cuts []int
	// cutAll drops every response after that many body bytes.
	cutAll        int
	ignoreRange   bool
	ignoreIfRange bool
	// before runs on request n, before it is answered.
	before   func(n int, m *rangeMirror)
	answer   func(n int) int
	ranges   []string
	ifRanges []string
}

func (m *rangeMirror) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	n := len(m.ranges)
	m.ranges = append(m.ranges, r.Header.Get("Range"))
	m.ifRanges = append(m.ifRanges, r.Header.Get("If-Range"))
	if m.before != nil {
		m.before(n, m)
	}
	image, etag, cut := m.image, m.etag, -1
	if n < len(m.cuts) {
		cut = m.cuts[n]
	}
	if m.cutAll > 0 {
		cut = m.cutAll
	}
	ignoreRange, ignoreIfRange, answer := m.ignoreRange, m.ignoreIfRange, m.answer
	m.mu.Unlock()
	if answer != nil {
		if code := answer(n); code != 0 {
			w.WriteHeader(code)
			return
		}
	}
	if ignoreRange {
		r.Header.Del("Range")
	}
	if ignoreIfRange {
		r.Header.Del("If-Range")
	}
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	out := http.ResponseWriter(w)
	if cut >= 0 {
		out = &cutWriter{ResponseWriter: w, left: cut}
	}
	http.ServeContent(out, r, "", time.Time{}, bytes.NewReader(image))
}

func (m *rangeMirror) requests() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.ranges...)
}

// cutWriter sends left body bytes, then drops the connection.
type cutWriter struct {
	http.ResponseWriter
	left int
}

func (c *cutWriter) Write(p []byte) (int, error) {
	if len(p) <= c.left {
		c.left -= len(p)
		return c.ResponseWriter.Write(p)
	}
	_, _ = c.ResponseWriter.Write(p[:c.left])
	c.ResponseWriter.(http.Flusher).Flush()
	panic(http.ErrAbortHandler)
}

func (f *fixture) rangeMirror() *rangeMirror {
	m := &rangeMirror{image: f.image, etag: `"v1"`}
	f.mirrorHandler = m
	return m
}

// pauses records each wait without waiting.
type pauses struct {
	mu   sync.Mutex
	list []time.Duration
}

func (p *pauses) sleep(_ context.Context, d time.Duration) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.list = append(p.list, d)
	return nil
}

func TestImageResumesAfterACut(t *testing.T) {
	cases := []struct {
		name string
		cuts []int
	}{
		{"one cut", []int{3 << 20}},
		{"several cuts", []int{1000, 70000, 1 << 20, 5, 0}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			m := f.rangeMirror()
			m.cuts = c.cuts
			if err := f.run(); err != nil {
				t.Fatalf("install: %v\n%s", err, f.log.String())
			}
			want := []string{""}
			offset := 0
			for _, cut := range c.cuts {
				offset += cut
				want = append(want, fmt.Sprintf("bytes=%d-", offset))
			}
			if got := m.requests(); fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("ranges %q; want %q", got, want)
			}
			for i, ifRange := range m.ifRanges[1:] {
				if ifRange != `"v1"` {
					t.Fatalf("resume %d sent If-Range %q", i+1, ifRange)
				}
			}
			if !bytes.Equal(f.host.target.data[:len(f.image)], f.image) {
				t.Fatal("the target does not hold the image")
			}
		})
	}
}

func TestImageRestartsWhenTheServerIgnoresTheRange(t *testing.T) {
	f := newFixture(t)
	m := f.rangeMirror()
	m.cuts = []int{2 << 20}
	m.ignoreRange = true
	if err := f.run(); err != nil {
		t.Fatalf("install: %v\n%s", err, f.log.String())
	}
	if got := m.requests(); len(got) != 2 {
		t.Fatalf("requests %q; want the first and one restart", got)
	}
	if !strings.Contains(f.log.String(), "restarting from the first byte") {
		t.Fatalf("no restart logged:\n%s", f.log.String())
	}
	if !bytes.Equal(f.host.target.data[:len(f.image)], f.image) {
		t.Fatal("the target does not hold the image")
	}
}

func changedImage(image []byte) []byte {
	changed := append([]byte(nil), image...)
	changed[len(changed)-sectorBytes] ^= 0xff
	return changed
}

func TestImageThatChangesBetweenAttemptsIsNotSpliced(t *testing.T) {
	cases := []struct {
		name    string
		setup   func(*rangeMirror)
		code    string
		restart bool
	}{
		{"If-Range answered with the new object", func(m *rangeMirror) {}, CodeImageDigest, true},
		{"206 under another ETag", func(m *rangeMirror) { m.ignoreIfRange = true }, CodeImageChanged, false},
		{"no validators, so only the digest catches the splice", func(m *rangeMirror) { m.etag = "" }, CodeImageDigest, false},
		{"restarted object of another size", func(m *rangeMirror) {
			m.before = func(n int, m *rangeMirror) {
				if n == 1 {
					m.image = append(changedImage(m.image), 0)
					m.etag = `"v2"`
				}
			}
		}, CodeImageChanged, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			m := f.rangeMirror()
			m.cuts = []int{1 << 20}
			m.before = func(n int, m *rangeMirror) {
				if n == 1 {
					m.image = changedImage(m.image)
					if m.etag != "" {
						m.etag = `"v2"`
					}
				}
			}
			c.setup(m)
			err := f.run()
			f.assertFailed(err, c.code)
			f.assertNoWrite()
			if restarted := strings.Contains(f.log.String(), "restarting from the first byte"); restarted != c.restart {
				t.Fatalf("restarted %v; want %v\n%s", restarted, c.restart, f.log.String())
			}
		})
	}
}

func TestImageCutOnEveryAttemptReportsItsQuarter(t *testing.T) {
	cases := []struct {
		cut  int
		code string
	}{
		{1 << 10, CodeImageCut[0]},
		{300 << 10, CodeImageCut[1]},
		{600 << 10, CodeImageCut[2]},
		{1000 << 10, CodeImageCut[3]},
	}
	for _, c := range cases {
		t.Run(c.code, func(t *testing.T) {
			f := newFixture(t)
			m := f.rangeMirror()
			m.cutAll = c.cut
			in := f.installer()
			var waited pauses
			in.Sleep = waited.sleep
			err := in.Install(t.Context(), f.cmdline())
			if c.cut*imageAttempts >= len(f.image) {
				t.Fatalf("the test's cut %d reaches the end of the %d-byte image", c.cut, len(f.image))
			}
			f.assertFailed(err, c.code)
			f.assertNoWrite()
			if got := len(m.requests()); got != imageAttempts {
				t.Fatalf("sent %d requests; want %d", got, imageAttempts)
			}
			want := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second, 30 * time.Second}
			if fmt.Sprint(waited.list) != fmt.Sprint(want) {
				t.Fatalf("paused %v; want %v", waited.list, want)
			}
		})
	}
}

func TestImageDownloadStopsAtItsTimeBudget(t *testing.T) {
	f := newFixture(t)
	m := f.rangeMirror()
	m.cutAll = 1 << 10
	in := f.installer()
	now := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	in.Now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	in.Sleep = func(_ context.Context, d time.Duration) error {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(10 * time.Minute)
		return nil
	}
	err := in.Install(t.Context(), f.cmdline())
	f.assertFailed(err, CodeImageCut[0])
	if got := len(m.requests()); got != 4 {
		t.Fatalf("sent %d requests; want 4, the last pause crossing the 30-minute budget", got)
	}
}

func TestImageResumeRetriesATransientAnswer(t *testing.T) {
	f := newFixture(t)
	m := f.rangeMirror()
	m.cuts = []int{1 << 20}
	m.answer = func(n int) int {
		if n == 1 {
			return http.StatusServiceUnavailable
		}
		return 0
	}
	if err := f.run(); err != nil {
		t.Fatalf("install: %v\n%s", err, f.log.String())
	}
	if got := m.requests(); fmt.Sprint(got) != fmt.Sprint([]string{"", "bytes=1048576-", "bytes=1048576-"}) {
		t.Fatalf("ranges %q", got)
	}
}

func TestImageResumeRefusedForGood(t *testing.T) {
	f := newFixture(t)
	m := f.rangeMirror()
	m.cuts = []int{1 << 20}
	m.answer = func(n int) int {
		if n == 1 {
			return http.StatusForbidden
		}
		return 0
	}
	f.assertFailed(f.run(), CodeImageHTTPStatus)
	if got := len(m.requests()); got != 2 {
		t.Fatalf("sent %d requests; want no retry after a 403", got)
	}
}

func TestImageRequestFailuresHaveTheirOwnCodes(t *testing.T) {
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := closed.Addr().String()
	_ = closed.Close()
	cases := []struct {
		name  string
		code  string
		setup func(*fixture, *Installer)
	}{
		{"no resolver", CodeImageNoResolver, func(f *fixture, _ *Installer) {
			if err := os.WriteFile(f.resolvConf, []byte("search example\n# nameserver 192.0.2.53\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{"no resolver file", CodeImageNoResolver, func(f *fixture, _ *Installer) { _ = os.Remove(f.resolvConf) }},
		{"DNS lookup", CodeImageDNS, func(f *fixture, in *Installer) {
			in.Image = newClient(f.mirror.pool, func(ctx context.Context, network, address string) (net.Conn, error) {
				return nil, &net.OpError{Op: "dial", Net: network, Err: &net.DNSError{Err: "no such host", Name: imageHost, IsNotFound: true}}
			}, time.Minute)
		}},
		{"connection refused", CodeImageConnect, func(f *fixture, in *Installer) {
			in.Image = newClient(f.mirror.pool, func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, closedAddr)
			}, time.Minute)
		}},
		{"untrusted certificate", CodeImageTLS, func(f *fixture, in *Installer) {
			in.Image = newClient(newPKI(t, nil, nil).pool, f.dial, time.Minute)
		}},
		{"not found", CodeImageHTTPStatus, func(f *fixture, _ *Installer) {
			f.mirrorHandler = http.NotFoundHandler()
		}},
		{"connection dropped before an answer", CodeImageRequest, func(f *fixture, _ *Installer) {
			f.mirrorHandler = http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
		}},
		{"redirect to http", CodeImageRedirect, func(f *fixture, _ *Installer) {
			f.mirrorHandler = http.RedirectHandler("http://"+imageHost+"/images/debian.raw", http.StatusFound)
		}},
		{"lease lost before the download", CodeLeaseLost, func(f *fixture, _ *Installer) {
			if err := os.WriteFile(f.leaseLost, []byte("deconfig\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			in := f.installer()
			c.setup(f, in)
			err := in.Install(t.Context(), f.cmdline())
			f.assertFailed(err, c.code)
			f.assertNoWrite()
			if MayHaveWritten(c.code) {
				t.Fatalf("%s is classed as after the write", c.code)
			}
			if (c.code == CodeImageNoResolver || c.code == CodeLeaseLost) && f.imageGets != 0 {
				t.Fatalf("fetched the image %d times before refusing", f.imageGets)
			}
		})
	}
}

func TestResolverCheckSkipsAnAddressHost(t *testing.T) {
	empty := t.TempDir() + "/resolv.conf"
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, location := range []string{"https://192.0.2.7/os.raw", "https://[2001:db8::7]:8443/os.raw"} {
		if err := checkResolver(empty, location); err != nil {
			t.Errorf("%s: %v", location, err)
		}
	}
	if err := checkResolver(empty, "https://images.example/os.raw"); RefusalCode(err) != CodeImageNoResolver {
		t.Errorf("a name with no resolver: %v", err)
	}
}

func TestLeaseLostDuringTheDownloadWritesNothing(t *testing.T) {
	cases := []struct {
		name string
		cuts []int
	}{
		{"download completes", nil},
		{"download cut", []int{1 << 20}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			m := f.rangeMirror()
			m.cuts = c.cuts
			m.before = func(n int, _ *rangeMirror) {
				if n == 0 {
					if err := os.WriteFile(f.leaseLost, []byte("deconfig\n"), 0o644); err != nil {
						t.Error(err)
					}
				}
			}
			f.assertFailed(f.run(), CodeLeaseLost)
			f.assertNoWrite()
			if got := len(m.requests()); got != 1 {
				t.Fatalf("sent %d requests; want no resume once the lease is lost", got)
			}
		})
	}
}

// failingStage fails every write.
type failingStage struct{}

func (failingStage) WriteAt([]byte, int64) (int, error) {
	return 0, errors.New("no space left on device")
}
func (failingStage) Truncate(int64) error { return nil }

func TestImageStageWriteFailureIsNotRetried(t *testing.T) {
	fetch := &imageFetch{in: &Installer{}, deadline: time.Now().Add(time.Hour)}
	body := bytes.Repeat([]byte{1}, 4096)
	response := &http.Response{StatusCode: http.StatusOK, ContentLength: int64(len(body)), Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body))}
	err := fetch.receive(t.Context(), response, failingStage{}, sha256.New(), int64(len(body)))
	if RefusalCode(err) != CodeImageStage {
		t.Fatalf("receive returned %v; want %s", err, CodeImageStage)
	}
}

func TestIfRangeTakesOnlyAStrongValidator(t *testing.T) {
	cases := []struct {
		header http.Header
		want   string
	}{
		{http.Header{"Etag": {`"a"`}}, `"a"`},
		{http.Header{"Etag": {`W/"a"`}}, ""},
		{http.Header{"Etag": {`W/"a"`}, "Last-Modified": {"Mon, 30 Nov 2026 10:00:00 GMT"}, "Date": {"Mon, 07 Dec 2026 10:00:00 GMT"}}, "Mon, 30 Nov 2026 10:00:00 GMT"},
		{http.Header{"Last-Modified": {"Mon, 07 Dec 2026 10:00:00 GMT"}, "Date": {"Mon, 07 Dec 2026 10:00:00 GMT"}}, ""},
		{http.Header{"Last-Modified": {"Mon, 30 Nov 2026 10:00:00 GMT"}}, ""},
	}
	for _, c := range cases {
		var fetch imageFetch
		fetch.keepValidators(&http.Response{Header: c.header})
		if fetch.ifRange != c.want {
			t.Errorf("%v: If-Range %q; want %q", c.header, fetch.ifRange, c.want)
		}
	}
}

func TestImageChangedOnTheLastAttemptReportsTheChange(t *testing.T) {
	f := newFixture(t)
	m := f.rangeMirror()
	m.cutAll = 1 << 10
	m.ignoreIfRange = true
	m.before = func(n int, m *rangeMirror) {
		if n == imageAttempts-1 {
			m.etag = `"v2"`
		}
	}
	f.assertFailed(f.run(), CodeImageChanged)
	if got := len(m.requests()); got != imageAttempts {
		t.Fatalf("sent %d requests; want %d", got, imageAttempts)
	}
}
