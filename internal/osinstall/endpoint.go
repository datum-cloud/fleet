package osinstall

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"time"

	"go.datum.net/fleet/internal/httpsboot"
)

// DialFunc dials a TCP address. Tests route the endpoint's address to a
// local server with it.
type DialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// retryPause is the pause between two posts of a started or failed status.
const retryPause = 3 * time.Second

// configPauses are the pauses between the fetches of the config: the
// schedule of the script that booted the installer, 40 fetches with 185
// seconds of pauses. During a rollout an endpoint process that does not
// hold the window's boot image answers 503 for the config for as long as
// it stays in service, httpsboot.RolloutSkew at most, and the fetches are
// spread over longer than that.
func configPauses() []int { return httpsboot.ScriptRetryPauses() }

// EndpointClient is an HTTPS client that trusts only rootPEM, the boot
// root, and no system CA.
func EndpointClient(rootPEM []byte, dial DialFunc) (*http.Client, error) {
	pool, err := httpsboot.RootPool(rootPEM)
	if err != nil {
		return nil, err
	}
	return newClient(pool, dial, 2*time.Minute), nil
}

// ImageClient is an HTTPS client for the public OS image mirror. It trusts
// the system CA bundle at caFile and follows only https redirects; the
// image's digest, not the mirror, is what the installer accepts.
func ImageClient(caFile string, dial DialFunc) (*http.Client, error) {
	data, err := os.ReadFile(caFile)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		return nil, errors.New(caFile + " holds no certificate")
	}
	return newImageClient(pool, dial, imageBudget, imageHeaderTimeout), nil
}

func WindowImageClient(rootPEM []byte, dial DialFunc) (*http.Client, error) {
	pool, err := httpsboot.RootPool(rootPEM)
	if err != nil {
		return nil, err
	}
	return newImageClient(pool, dial, imageBudget, imageHeaderTimeout), nil
}

// imageHeaderTimeout bounds the wait for a mirror's response headers, so
// a mirror that accepts the connection and never answers costs one
// attempt, not the whole budget.
const imageHeaderTimeout = 60 * time.Second

// newImageClient is newClient with a bound on the wait for headers.
func newImageClient(pool *x509.CertPool, dial DialFunc, timeout, headerTimeout time.Duration) *http.Client {
	client := newClient(pool, dial, timeout)
	client.Transport.(*http.Transport).ResponseHeaderTimeout = headerTimeout
	return client
}

func newClient(pool *x509.CertPool, dial DialFunc, timeout time.Duration) *http.Client {
	if dial == nil {
		dial = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	dialTagged := func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, &dialError{err}
		}
		return conn, nil
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         dialTagged,
			TLSClientConfig:     &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout: 30 * time.Second,
			// A mirror that gzips the image would drop Content-Length, and
			// the digest is over the raw bytes.
			DisableCompression: true,
			ForceAttemptHTTP2:  true,
		},
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			if request.URL.Scheme != "https" || len(via) >= 5 {
				return errRedirectRefused
			}
			return nil
		},
	}
}

// fetchConfigBody reads the window's config.json. It retries when no response
// arrived, when the response was cut before its body ended, and when the
// endpoint answered 408, 429 or 5xx: an endpoint process that cannot answer
// for the window now answers 503 without serving the config, and another
// process, or the same one a moment later, serves it. The endpoint serves
// the config again to this capability from this address until the
// installer's first status, so an answer that was lost on the way costs one
// more fetch. Any other answer is final: once a status was posted the
// config answers 410, and once the window's fetch has ended it answers 404,
// which bounds the fetches by the fetch window. The config's status URL
// must be on the same endpoint and capability as the config URL.
func (in *Installer) fetchConfigBody(ctx context.Context, client *http.Client, configURL string) ([]byte, time.Time, error) {
	var body []byte
	var asked time.Time
	pauses := configPauses()
	for attempt := 1; ; attempt++ {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, configURL, nil)
		if err != nil {
			return nil, asked, err
		}
		asked = in.now()
		response, err := client.Do(request)
		if err == nil {
			code := response.StatusCode
			retry := code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500
			// One byte over the limit is read so the decoder refuses a body
			// that is too long instead of reading a shortened one.
			body, err = io.ReadAll(io.LimitReader(response.Body, httpsboot.MaxBootstrapInstallConfigBytes+1))
			response.Body.Close()
			switch {
			case retry:
				err = fmt.Errorf("the endpoint answered %s", response.Status)
			case code != http.StatusOK:
				return nil, asked, fmt.Errorf("fetch config: the endpoint answered %s", response.Status)
			case err != nil:
				err = fmt.Errorf("the endpoint's answer was cut: %w", err)
			}
			if err == nil {
				break
			}
		}
		if attempt > len(pauses) {
			return nil, asked, fmt.Errorf("fetch config: %w", err)
		}
		in.logf("fetch config: %v; retrying", err)
		if err := in.sleep(ctx, time.Duration(pauses[attempt-1])*time.Second); err != nil {
			return nil, asked, err
		}
	}
	return body, asked, nil
}

func sameWindow(configURL, statusURL string) (*url.URL, error) {
	configLocation, err := url.Parse(configURL)
	if err != nil {
		return nil, err
	}
	statusLocation, err := url.Parse(statusURL)
	if err != nil {
		return nil, err
	}
	configCapability, _, okConfig := httpsboot.ParseWindowPath(configLocation.Path)
	statusCapability, _, okStatus := httpsboot.ParseWindowPath(statusLocation.Path)
	if !okConfig || !okStatus || configCapability != statusCapability || configLocation.Host != statusLocation.Host {
		return nil, errors.New("the config's status URL is not this window's on this endpoint")
	}
	return configLocation, nil
}

func installConfig(body []byte, configURL string) (httpsboot.InstallConfig, error) {
	config, err := httpsboot.DecodeInstallConfig(bytes.NewReader(body))
	if err != nil {
		return httpsboot.InstallConfig{}, err
	}
	configLocation, err := sameWindow(configURL, config.Status.URL)
	if err != nil {
		return httpsboot.InstallConfig{}, err
	}
	configCapability, _, _ := httpsboot.ParseWindowPath(configLocation.Path)
	imageLocation, err := url.Parse(config.Image.URL)
	if err != nil {
		return httpsboot.InstallConfig{}, err
	}
	if imageCapability, file, ok := httpsboot.ParseWindowPath(imageLocation.Path); ok && file == httpsboot.WindowOSImage && (imageCapability != configCapability || imageLocation.Host != configLocation.Host) {
		return httpsboot.InstallConfig{}, errors.New("the config's image URL is another window's or on another endpoint")
	}
	return config, nil
}

// retryPolicy is how often, and how far apart, a status is posted. Each
// post gets at most perAttempt, and all of them together at most total.
type retryPolicy struct {
	attempts   int
	pause      func(attempt int) time.Duration
	perAttempt time.Duration
	total      time.Duration
}

var (
	// shortRetry is for started and failed: five tries of at most 15s,
	// 3s apart, under 90s in all.
	shortRetry = retryPolicy{attempts: 5, pause: func(int) time.Duration { return retryPause }, perAttempt: 15 * time.Second, total: 90 * time.Second}
	// writtenRetry is for written, after the disk holds a finished
	// install: tries of at most 15s with backoff from 2s, capped at 30s,
	// and 5 minutes in all, well inside the report window.
	writtenRetry = retryPolicy{attempts: 14, pause: func(attempt int) time.Duration {
		return min(2*time.Second<<(attempt-1), 30*time.Second)
	}, perAttempt: 15 * time.Second, total: 5 * time.Minute}
)

// errStatusRefused is a status the endpoint refused for good: a 4xx other
// than 408 or 429.
var errStatusRefused = errors.New("the endpoint refused the status")

var errStatusInvalid = errors.New("the endpoint does not know what the status says")

var errStatusConflict = errors.New("the endpoint holds a final state or an accepted report")

// postDetailed posts the first of statuses the endpoint takes. They say the
// same thing with less and less detail, so an endpoint that does not know a
// detail still learns how the install ended.
func (in *Installer) postDetailed(ctx context.Context, client *http.Client, statusURL string, statuses []httpsboot.InstallerStatus, policy retryPolicy) error {
	var err error
	for _, status := range statuses {
		err = in.postStatus(ctx, client, statusURL, status, policy)
		if !errors.Is(err, errStatusRefused) || errors.Is(err, errStatusConflict) {
			return err
		}
	}
	return err
}

func lessDetail(statuses []httpsboot.InstallerStatus, next httpsboot.InstallerStatus) []httpsboot.InstallerStatus {
	if next.Equal(statuses[len(statuses)-1]) {
		return statuses
	}
	return append(statuses, next)
}

func failedStatuses(code string, conflict httpsboot.DiskConflict) []httpsboot.InstallerStatus {
	status := httpsboot.InstallerStatus{State: httpsboot.InstallerFailed, Code: code, Conflict: conflict}
	statuses := []httpsboot.InstallerStatus{status}
	if status.Conflict.Reason = ""; status.Conflict.ValidateFor(code) == nil {
		statuses = lessDetail(statuses, status)
	}
	status.Conflict = httpsboot.DiskConflict{}
	return lessDetail(statuses, status)
}

func writtenStatuses(status httpsboot.InstallerStatus) []httpsboot.InstallerStatus {
	statuses := []httpsboot.InstallerStatus{status}
	status.Overwritten = slices.Clone(status.Overwritten)
	for i := range status.Overwritten {
		status.Overwritten[i].PartnerAbsent = false
	}
	statuses = lessDetail(statuses, status)
	status.Overwritten = nil
	return lessDetail(statuses, status)
}

// postStatus posts the installer's state under policy. It retries only
// when no answer arrived or the endpoint answered 408, 429 or 5xx.
func (in *Installer) postStatus(ctx context.Context, client *http.Client, statusURL string, status httpsboot.InstallerStatus, policy retryPolicy) error {
	if err := status.Validate(); err != nil {
		return fmt.Errorf("%w: %w", errStatusRefused, err)
	}
	body, err := json.Marshal(status)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, policy.total)
	defer cancel()
	var last error
	for attempt := 1; attempt <= policy.attempts; attempt++ {
		code, err := postOnce(ctx, client, statusURL, body, policy.perAttempt)
		if err == nil {
			switch {
			case code >= 200 && code < 300:
				return nil
			case code == http.StatusConflict:
				return fmt.Errorf("%w: %w: %d %s", errStatusRefused, errStatusConflict, code, http.StatusText(code))
			case code >= 400 && code < 500 && code != http.StatusRequestTimeout && code != http.StatusTooManyRequests:
				return fmt.Errorf("%w: %d %s", errStatusRefused, code, http.StatusText(code))
			}
			err = fmt.Errorf("the endpoint answered %d %s", code, http.StatusText(code))
		}
		last = err
		in.logf("post status %s: %v", status.State, err)
		if attempt < policy.attempts {
			if err := in.sleep(ctx, policy.pause(attempt)); err != nil {
				return fmt.Errorf("%w (last: %v)", err, last)
			}
		}
	}
	return last
}

// postOnce posts body to url within timeout and returns the answer's
// status code.
func postOnce(ctx context.Context, client *http.Client, url string, body []byte, timeout time.Duration) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	return response.StatusCode, nil
}
