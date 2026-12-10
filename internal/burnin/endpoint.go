package burnin

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"go.datum.net/fleet/internal/httpsboot"
)

// DialFunc dials a TCP address. Tests route the endpoint's address to a
// local server with it.
type DialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// endpointClient is an HTTPS client that trusts only rootPEM, the boot root,
// and no system CA, and follows no redirect.
func endpointClient(rootPEM []byte, dial DialFunc) (*http.Client, error) {
	pool, err := httpsboot.RootPool(rootPEM)
	if err != nil {
		return nil, err
	}
	if dial == nil {
		dial = (&net.Dialer{Timeout: requestTimeout, KeepAlive: 30 * time.Second}).DialContext
	}
	return &http.Client{
		Transport: &http.Transport{Proxy: nil, DialContext: dial, TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, TLSHandshakeTimeout: requestTimeout},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

// endpoint is the boot endpoint as one run reaches it.
type endpoint struct {
	runner *Runner
	client *http.Client
	config httpsboot.BurnInConfig
}

// fetchConfig reads the window's config.json. It retries when no response
// arrived, when the response was cut before its body ended, and when the
// endpoint answered 408, 425, 429 or 5xx: an endpoint process that cannot
// answer for the window now answers 503 without serving the config. The
// endpoint serves the config again to this capability from this address
// until the image's first status, so an answer that was lost on the way
// costs one more fetch. Any other answer is final: once a status was posted
// the config answers 410, and once the window's fetch has ended it answers
// 404, which bounds the fetches by the fetch window. The config's status
// URL must be on the same endpoint and capability as the config URL.
//
// The pauses between the fetches are the schedule of the script that booted
// the image, 40 fetches with 185 seconds of pauses: during a rollout an
// endpoint process that does not hold the window's boot image answers 503
// for the config for as long as it stays in service, httpsboot.RolloutSkew
// at most, and the fetches are spread over longer than that.
func (e *endpoint) fetchConfig(ctx context.Context, configURL string) (httpsboot.BurnInConfig, error) {
	var body []byte
	pauses := httpsboot.ScriptRetryPauses()
	for attempt := 1; ; attempt++ {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, configURL, nil)
		if err != nil {
			return httpsboot.BurnInConfig{}, fmt.Errorf("fetch config: %w", withoutURL(err))
		}
		response, err := e.client.Do(request)
		if err == nil {
			// One byte over the limit is read so the decoder refuses a body
			// that is too long instead of reading a shortened one.
			body, err = io.ReadAll(io.LimitReader(response.Body, httpsboot.MaxBurnInConfigBytes+1))
			response.Body.Close()
			switch {
			case retryable(response.StatusCode):
				err = fmt.Errorf("the endpoint answered %s", response.Status)
			case response.StatusCode != http.StatusOK:
				return httpsboot.BurnInConfig{}, fmt.Errorf("fetch config: the endpoint answered %s", response.Status)
			case err != nil:
				err = errors.New("the endpoint's answer was cut")
			}
			if err == nil {
				break
			}
		}
		err = withoutURL(err)
		if attempt > len(pauses) {
			return httpsboot.BurnInConfig{}, fmt.Errorf("fetch config: %w", err)
		}
		e.runner.logf("fetch config: %v; retrying", err)
		if err := e.runner.sleep(ctx, time.Duration(pauses[attempt-1])*time.Second); err != nil {
			return httpsboot.BurnInConfig{}, err
		}
	}
	config, err := httpsboot.DecodeBurnInConfig(bytes.NewReader(body))
	if err != nil {
		return httpsboot.BurnInConfig{}, err
	}
	configLocation, err := url.Parse(configURL)
	if err != nil {
		return httpsboot.BurnInConfig{}, err
	}
	statusLocation, err := url.Parse(config.Status.URL)
	if err != nil {
		return httpsboot.BurnInConfig{}, err
	}
	configCapability, _, okConfig := httpsboot.ParseWindowPath(configLocation.Path)
	statusCapability, _, okStatus := httpsboot.ParseWindowPath(statusLocation.Path)
	if !okConfig || !okStatus || configCapability != statusCapability || configLocation.Host != statusLocation.Host {
		return httpsboot.BurnInConfig{}, errors.New("the config's status URL is not this window's on this endpoint")
	}
	return config, nil
}

// withoutURL drops the URL a client error carries. Every URL the run
// requests holds the window's capability, and the console the error is
// logged to is readable over the BMC.
func withoutURL(err error) error {
	var request *url.Error
	if errors.As(err, &request) {
		return request.Err
	}
	return err
}

// post posts body once and returns the answer's status code.
func (e *endpoint) post(ctx context.Context, target string, body []byte) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return 0, withoutURL(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := e.client.Do(request)
	if err != nil {
		return 0, withoutURL(err)
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	return response.StatusCode, nil
}

func gone(code int) bool { return code == http.StatusNotFound || code == http.StatusConflict }

// retryable reports whether an answer says nothing final: 425 is the
// endpoint not taking the verdict yet, and 503 a process that cannot answer
// for the window now.
func retryable(code int) bool {
	return code == http.StatusRequestTimeout || code == http.StatusTooEarly || code == http.StatusTooManyRequests || code >= 500
}

// postStatus posts the run's state up to attempts times. It retries only
// when no answer arrived or the endpoint answered 408, 425, 429 or 5xx, and
// returns ErrWindowGone for 404 or 409.
func (e *endpoint) postStatus(ctx context.Context, status httpsboot.InstallerStatus, attempts int) error {
	if err := httpsboot.ValidateBurnInStatus(status); err != nil {
		return err
	}
	body, err := json.Marshal(status)
	if err != nil {
		return err
	}
	var last error
	for attempt := 1; attempt <= attempts; attempt++ {
		code, err := e.post(ctx, e.config.Status.URL, body)
		switch {
		case err == nil && code >= 200 && code < 300:
			return nil
		case err == nil && gone(code):
			return fmt.Errorf("post status %s: %w: %d %s", status.State, ErrWindowGone, code, http.StatusText(code))
		case err == nil && !retryable(code):
			return fmt.Errorf("post status %s: the endpoint answered %d %s", status.State, code, http.StatusText(code))
		case err == nil:
			err = fmt.Errorf("the endpoint answered %d %s", code, http.StatusText(code))
		}
		last = fmt.Errorf("post status %s: %w", status.State, err)
		e.runner.logf("%v", last)
		if attempt < attempts {
			if err := e.runner.sleep(ctx, retryPause); err != nil {
				return err
			}
		}
	}
	return last
}

// refused posts the refusal's code with a failed status and returns the
// refusal.
func (e *endpoint) refused(ctx context.Context, cause error) error {
	code := "internal"
	var known *refusal
	if errors.As(cause, &known) {
		code = known.code
	}
	if err := e.postStatus(ctx, httpsboot.InstallerStatus{State: httpsboot.InstallerFailed, Code: code}, statusAttempts); err != nil {
		e.runner.logf("%v", err)
	}
	return cause
}

// heartbeat posts running every httpsboot.BurnInHeartbeatInterval until ctx
// ends, and then returns nil. It returns ErrWindowGone when the endpoint
// answers 404 or 409, and ErrSelfDeadline once the run has outlived its
// duration by httpsboot.BurnInSelfDeadlineMargin. A heartbeat the endpoint
// did not answer is only logged.
func (e *endpoint) heartbeat(ctx context.Context, began time.Time) error {
	deadline := e.config.Duration() + httpsboot.BurnInSelfDeadlineMargin
	for {
		if err := e.runner.sleep(ctx, httpsboot.BurnInHeartbeatInterval); err != nil {
			return nil
		}
		if e.runner.now().Sub(began) >= deadline {
			return ErrSelfDeadline
		}
		err := e.postStatus(ctx, httpsboot.InstallerStatus{State: httpsboot.BurnInRunning}, 1)
		switch {
		case ctx.Err() != nil:
			return nil
		case errors.Is(err, ErrWindowGone):
			return err
		}
	}
}

// postReport posts the verdict every httpsboot.BurnInReportRetryInterval
// for up to httpsboot.BurnInReportRetryLimit. Accepted and repeated both
// succeed. It retries only when no answer arrived or the endpoint answered
// 408, 425, 429 or 5xx; any other answer is final.
func (e *endpoint) postReport(ctx context.Context, report httpsboot.BurnInReport) error {
	if err := report.Validate(); err != nil {
		return err
	}
	body, err := json.Marshal(report)
	if err != nil {
		return err
	}
	began := e.runner.now()
	for {
		code, err := e.post(ctx, e.config.Report.URL, body)
		switch {
		case err == nil && code == http.StatusOK:
			return nil
		case err == nil && !retryable(code):
			return fmt.Errorf("post verdict: the endpoint answered %d %s", code, http.StatusText(code))
		case err == nil:
			err = fmt.Errorf("the endpoint answered %d %s", code, http.StatusText(code))
		}
		e.runner.logf("post verdict: %v", err)
		if e.runner.now().Sub(began)+httpsboot.BurnInReportRetryInterval > httpsboot.BurnInReportRetryLimit {
			return fmt.Errorf("post verdict: gave up after %s: %w", httpsboot.BurnInReportRetryLimit, err)
		}
		if err := e.runner.sleep(ctx, httpsboot.BurnInReportRetryInterval); err != nil {
			return err
		}
	}
}
