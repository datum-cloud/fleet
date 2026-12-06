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
	"time"

	"go.datum.net/fleet/internal/httpsboot"
)

// DialFunc dials a TCP address. Tests route the endpoint's address to a
// local server with it.
type DialFunc func(ctx context.Context, network, address string) (net.Conn, error)

const (
	configAttempts = 10
	statusAttempts = 5
	retryPause     = 3 * time.Second
)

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
	return newClient(pool, dial, 30*time.Minute), nil
}

func newClient(pool *x509.CertPool, dial DialFunc, timeout time.Duration) *http.Client {
	if dial == nil {
		dial = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         dial,
			TLSClientConfig:     &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout: 30 * time.Second,
			ForceAttemptHTTP2:   true,
		},
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			if request.URL.Scheme != "https" || len(via) >= 5 {
				return errors.New("only up to 5 https redirects are followed")
			}
			return nil
		},
	}
}

// fetchConfig reads the window's single-use config.json. It retries only
// when no response arrived, since a served config answers 410 afterwards.
// The config's status URL must be on the same endpoint and capability as
// the config URL.
func (in *Installer) fetchConfig(ctx context.Context, client *http.Client, configURL string) (httpsboot.InstallConfig, error) {
	var response *http.Response
	for attempt := 1; ; attempt++ {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, configURL, nil)
		if err != nil {
			return httpsboot.InstallConfig{}, err
		}
		response, err = client.Do(request)
		if err == nil {
			break
		}
		if attempt == configAttempts {
			return httpsboot.InstallConfig{}, fmt.Errorf("fetch config: %w", err)
		}
		in.logf("fetch config: %v; retrying", err)
		if err := in.sleep(ctx, retryPause); err != nil {
			return httpsboot.InstallConfig{}, err
		}
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return httpsboot.InstallConfig{}, fmt.Errorf("fetch config: the endpoint answered %s", response.Status)
	}
	config, err := httpsboot.DecodeInstallConfig(response.Body)
	if err != nil {
		return httpsboot.InstallConfig{}, err
	}
	configLocation, err := url.Parse(configURL)
	if err != nil {
		return httpsboot.InstallConfig{}, err
	}
	statusLocation, err := url.Parse(config.Status.URL)
	if err != nil {
		return httpsboot.InstallConfig{}, err
	}
	configCapability, _, okConfig := httpsboot.ParseWindowPath(configLocation.Path)
	statusCapability, _, okStatus := httpsboot.ParseWindowPath(statusLocation.Path)
	if !okConfig || !okStatus || configCapability != statusCapability || configLocation.Host != statusLocation.Host {
		return httpsboot.InstallConfig{}, errors.New("the config's status URL is not this window's on this endpoint")
	}
	return config, nil
}

// postStatus posts the installer's state, retrying a few times.
func (in *Installer) postStatus(ctx context.Context, client *http.Client, config httpsboot.InstallConfig, status httpsboot.InstallerStatus) error {
	if err := status.Validate(); err != nil {
		return err
	}
	body, err := json.Marshal(status)
	if err != nil {
		return err
	}
	var last error
	for attempt := 1; attempt <= statusAttempts; attempt++ {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, config.Status.URL, bytes.NewReader(body))
		if err != nil {
			return err
		}
		request.Header.Set("Content-Type", "application/json")
		response, err := client.Do(request)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
			response.Body.Close()
			if response.StatusCode >= 200 && response.StatusCode < 300 {
				return nil
			}
			err = fmt.Errorf("the endpoint answered %s", response.Status)
		}
		last = err
		in.logf("post status %s: %v", status.State, err)
		if attempt < statusAttempts {
			if err := in.sleep(ctx, retryPause); err != nil {
				return err
			}
		}
	}
	return last
}
