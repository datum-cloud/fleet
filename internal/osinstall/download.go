package osinstall

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// imageAttempts bounds the image requests, first tries and resumes
	// together.
	imageAttempts = 8
	// imageBudget bounds the whole download, resumes and pauses included.
	// It is the image client's own timeout, so a resumed download takes
	// no longer than one uninterrupted request could.
	imageBudget = 30 * time.Minute
	// imageIdle is how long a body may send nothing before it counts as
	// cut, so a stalled but open connection is resumed.
	imageIdle = 60 * time.Second
)

// errRedirectRefused is a redirect the clients do not follow.
var errRedirectRefused = errors.New("only up to 5 https redirects are followed")

// dialError is a connection that could not be made. The clients wrap
// every dial failure in it, so a failure to connect is told from one
// after the connection by type.
type dialError struct{ err error }

func (e *dialError) Error() string { return e.err.Error() }
func (e *dialError) Unwrap() error { return e.err }

// transientError is a failed image request that may be retried.
type transientError struct{ err error }

func (e *transientError) Error() string { return e.err.Error() }
func (e *transientError) Unwrap() error { return e.err }

func transient(err error) bool {
	var t *transientError
	return errors.As(err, &t)
}

// bodyCutError is an image body that ended before its length.
type bodyCutError struct{ err error }

func (e *bodyCutError) Error() string { return "the image body was cut short: " + e.err.Error() }
func (e *bodyCutError) Unwrap() error { return e.err }

// imageFetch is one image download and its resumes. Resumes go to the URL
// the first request ended at, after its redirects, so they reach the
// server whose validators were kept; a further redirect from there is
// followed under the same policy.
type imageFetch struct {
	in       *Installer
	url      string
	deadline time.Time
	requests int
	size     int64
	offset   int64
	furthest int64
	etag     string
	modified string
	ifRange  string
	buffer   []byte
	// cancel ends the request whose body is being read.
	cancel context.CancelFunc
}

// first gets the whole image, retrying a transient failure within the
// attempts and the budget. It must answer 200.
func (f *imageFetch) first(ctx context.Context) (*http.Response, error) {
	for {
		response, err := f.get(ctx, nil)
		if err == nil && response.StatusCode != http.StatusOK {
			err = statusRefusal(response)
			f.cancel()
		}
		if err == nil {
			f.url = response.Request.URL.String()
			return response, nil
		}
		if !transient(err) {
			return nil, err
		}
		if stop := f.wait(ctx, err); stop != nil {
			return nil, stop
		}
	}
}

// wait pauses before the next request. It returns the error to report
// instead when the lease is lost or the attempts or the budget are spent.
func (f *imageFetch) wait(ctx context.Context, err error) error {
	if f.size == 0 {
		f.in.logf("image download: %v", err)
	} else {
		f.in.logf("image download: %v; %d of %d bytes staged", err, f.offset, f.size)
	}
	if leaseErr := f.in.checkLease(); leaseErr != nil {
		return leaseErr
	}
	if f.requests >= imageAttempts {
		return err
	}
	pause := imageRetryPause(f.requests)
	if f.in.now().Add(pause).After(f.deadline) || f.in.sleep(ctx, pause) != nil {
		return err
	}
	return nil
}

// statusRefusal refuses an answer other than the one asked for. 408, 429
// and 5xx are transient.
func statusRefusal(response *http.Response) error {
	_ = response.Body.Close()
	err := fmt.Errorf("the image server answered %s", response.Status)
	if code := response.StatusCode; code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500 {
		err = &transientError{err}
	}
	return refuse(CodeImageHTTPStatus, err)
}

// resume asks for the bytes from the offset on. It returns a 206 for
// exactly those bytes of the same object, or a 200 carrying the whole
// object again, from a server that ignored the range or whose object
// changed; the caller restarts on a 200.
func (f *imageFetch) resume(ctx context.Context) (*http.Response, error) {
	header := http.Header{"Range": {"bytes=" + strconv.FormatInt(f.offset, 10) + "-"}}
	if f.ifRange != "" {
		header.Set("If-Range", f.ifRange)
	}
	response, err := f.get(ctx, header)
	if err != nil {
		return nil, err
	}
	switch response.StatusCode {
	case http.StatusPartialContent:
		err = f.checkPartial(response)
	case http.StatusOK:
		if response.ContentLength != f.size {
			err = refuse(CodeImageChanged, fmt.Errorf("the image server sent the image again as %d bytes, not %d", response.ContentLength, f.size))
		}
	case http.StatusRequestedRangeNotSatisfiable:
		err = refuse(CodeImageChanged, fmt.Errorf("the image server answered %s to a range inside the image", response.Status))
	default:
		err = statusRefusal(response)
	}
	if err != nil {
		_ = response.Body.Close()
		f.cancel()
		return nil, err
	}
	return response, nil
}

// checkPartial refuses a 206 that is not the rest of the same object.
func (f *imageFetch) checkPartial(response *http.Response) error {
	want := fmt.Sprintf("bytes %d-%d/%d", f.offset, f.size-1, f.size)
	if got := response.Header.Get("Content-Range"); got != want {
		return refuse(CodeImageChanged, fmt.Errorf("the image server sent the range %q; want %q", got, want))
	}
	if etag := response.Header.Get("ETag"); f.etag != "" && etag != "" && etag != f.etag {
		return refuse(CodeImageChanged, fmt.Errorf("the image's ETag changed from %s to %s", f.etag, etag))
	}
	if modified := response.Header.Get("Last-Modified"); f.modified != "" && modified != "" && modified != f.modified {
		return refuse(CodeImageChanged, fmt.Errorf("the image's Last-Modified changed from %s to %s", f.modified, modified))
	}
	return nil
}

// keepValidators records the validators of a response carrying the whole
// image. If-Range takes a strong ETag, or else a Last-Modified at least a
// second older than the response's Date, which RFC 9110 counts as strong.
func (f *imageFetch) keepValidators(response *http.Response) {
	f.etag, f.modified, f.ifRange = "", "", ""
	if etag := response.Header.Get("ETag"); etag != "" && !strings.HasPrefix(etag, "W/") {
		f.etag, f.ifRange = etag, etag
	}
	f.modified = response.Header.Get("Last-Modified")
	if f.ifRange != "" || f.modified == "" {
		return
	}
	modified, errModified := http.ParseTime(f.modified)
	date, errDate := http.ParseTime(response.Header.Get("Date"))
	if errModified == nil && errDate == nil && date.Sub(modified) >= time.Second {
		f.ifRange = f.modified
	}
}

// copyBody stages the response's body from the offset on and closes it.
// A body that ends early, fails to read, or sends nothing for imageIdle is
// a bodyCutError; the offset and sum then hold exactly the bytes staged.
// A 200 is never longer than size, since its length was checked, so only
// a 206 can overrun.
func (f *imageFetch) copyBody(response *http.Response, file io.WriterAt, sum hash.Hash) error {
	cancel := f.cancel
	if cancel == nil {
		cancel = func() {}
	}
	defer func() {
		_ = response.Body.Close()
		cancel()
	}()
	if f.buffer == nil {
		f.buffer = make([]byte, 1<<20)
	}
	var stalled atomic.Bool
	stall := func() {
		stalled.Store(true)
		cancel()
	}
	body := io.LimitReader(response.Body, f.size-f.offset+1)
	for {
		stop := f.in.afterFunc(imageIdle, stall)
		n, err := body.Read(f.buffer)
		stop()
		if err != nil && err != io.EOF && stalled.Load() {
			err = fmt.Errorf("no data for %v", imageIdle)
		}
		if n > 0 {
			if f.offset+int64(n) > f.size {
				return refuse(CodeImageChanged, fmt.Errorf("the image server sent more than %d bytes", f.size))
			}
			if _, err := file.WriteAt(f.buffer[:n], f.offset); err != nil {
				return refuse(CodeImageStage, err)
			}
			sum.Write(f.buffer[:n])
			f.offset += int64(n)
			f.furthest = max(f.furthest, f.offset)
		}
		switch {
		case err == io.EOF && f.offset == f.size:
			return nil
		case err == io.EOF:
			err = io.ErrUnexpectedEOF
			fallthrough
		case err != nil:
			return &bodyCutError{err}
		}
	}
}

// get sends one GET for the image and, when it fails, refuses with the
// code of the step that failed.
func (f *imageFetch) get(ctx context.Context, header http.Header) (*http.Response, error) {
	f.requests++
	var steps handshakes
	ctx, cancel := context.WithCancel(ctx)
	request, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, steps.trace()), http.MethodGet, f.url, nil)
	if err != nil {
		cancel()
		return nil, refuse(CodeImageRequest, err)
	}
	for name, values := range header {
		request.Header[name] = values
	}
	client := f.in.Image
	if f.in.windowImage != nil {
		client = f.in.windowImage
	}
	response, err := client.Do(request)
	if err != nil {
		cancel()
		return nil, requestRefusal(err, &steps)
	}
	f.cancel = cancel
	return response, nil
}

// requestRefusal names the step a failed request failed at: following a
// redirect, resolving, connecting, the TLS handshake, or after the
// connection was made. A refused redirect and a certificate or alert the
// handshake rejected are final; the rest may be retried.
func requestRefusal(err error, steps *handshakes) error {
	var (
		dns          *net.DNSError
		dial         *dialError
		verification *tls.CertificateVerificationError
		authority    x509.UnknownAuthorityError
		hostname     x509.HostnameError
		alert        tls.AlertError
		record       tls.RecordHeaderError
	)
	switch {
	case errors.Is(err, errRedirectRefused):
		return refuse(CodeImageRedirect, err)
	case errors.As(err, &dns) && dns.IsNotFound:
		return refuse(CodeImageDNS, err)
	case errors.As(err, &dns):
		return refuse(CodeImageDNS, &transientError{err})
	case errors.As(err, &dial):
		return refuse(CodeImageConnect, &transientError{err})
	case errors.As(err, &verification), errors.As(err, &authority), errors.As(err, &hostname),
		errors.As(err, &alert), errors.As(err, &record):
		return refuse(CodeImageTLS, err)
	case steps.failed():
		return refuse(CodeImageTLS, &transientError{err})
	}
	return refuse(CodeImageRequest, &transientError{err})
}

// handshakes records whether a TLS handshake was begun and not completed.
// The transport may call it from its dialing goroutine.
type handshakes struct {
	mu     sync.Mutex
	open   bool
	broken bool
}

func (h *handshakes) trace() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		TLSHandshakeStart: func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.open = true
		},
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.open = false
			h.broken = h.broken || err != nil
		},
	}
}

func (h *handshakes) failed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.open || h.broken
}

// checkResolver refuses an image host that is a name when resolvConf
// names no nameserver: Go would then ask 127.0.0.1:53, where nothing
// answers in the installer. The boot DHCP lease is the only source of
// resolvers. An empty resolvConf skips the check.
func checkResolver(resolvConf, imageURL string) error {
	if resolvConf == "" {
		return nil
	}
	location, err := url.Parse(imageURL)
	if err != nil {
		return refuse(CodeImageRequest, err)
	}
	if net.ParseIP(location.Hostname()) != nil {
		return nil
	}
	data, _ := os.ReadFile(resolvConf)
	for _, line := range strings.Split(string(data), "\n") {
		if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "nameserver" {
			return nil
		}
	}
	return refuse(CodeImageNoResolver, fmt.Errorf("the image host is a name and %s lists no nameserver: the boot DHCP lease carried no DNS servers", resolvConf))
}

// checkLease refuses once the DHCP hook has marked the boot NIC's lease
// lost. The hook keeps the address, so the failed status still leaves
// from the source the window is pinned to.
func (in *Installer) checkLease() error {
	if in.LeaseLost == "" {
		return nil
	}
	data, err := os.ReadFile(in.LeaseLost)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return refuse(CodeLeaseLost, err)
	}
	event := strings.TrimSpace(string(data))
	if len(event) > 64 {
		event = event[:64]
	}
	return refuse(CodeLeaseLost, fmt.Errorf("the boot NIC's DHCP lease was lost (%s)", event))
}

// afterFunc runs fn after d unless the returned stop is called first.
func (in *Installer) afterFunc(d time.Duration, fn func()) (stop func() bool) {
	if in.AfterFunc != nil {
		return in.AfterFunc(d, fn)
	}
	return time.AfterFunc(d, fn).Stop
}

// leaseOr returns the lost lease in place of err, since a download that
// failed after the lease was lost most likely failed because of it.
func (in *Installer) leaseOr(err error) error {
	if RefusalCode(err) == CodeLeaseLost {
		return err
	}
	if leaseErr := in.checkLease(); leaseErr != nil {
		return fmt.Errorf("%w; after: %v", leaseErr, err)
	}
	return err
}
