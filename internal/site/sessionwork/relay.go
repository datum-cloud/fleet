package sessionwork

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"

	"go.datum.net/fleet/internal/bmcsession/relay"
	"go.datum.net/fleet/internal/site"
)

// RelayConfig is how a site reaches the BMC session relay.
type RelayConfig struct {
	// Address is the relay's host:port. The site connects out to it.
	Address string
	// CAFile holds the PEM roots that trust the relay's certificate. Empty
	// uses the system roots.
	CAFile string
	// Site is the name the relay knows this site by: the name of its token
	// file at the relay.
	Site string
	// TokenFile holds the site's relay token. It is read on every
	// registration, so a rotated token applies without a restart.
	TokenFile string
	// Endpoint is the relay's public https URL, which the site reports for
	// connectors. Empty reports none.
	Endpoint string
}

// Enabled reports whether any relay setting is given.
func (c RelayConfig) Enabled() bool {
	return c.Address != "" || c.CAFile != "" || c.TokenFile != "" || c.Endpoint != ""
}

// Listener checks the configuration and returns the site's relay listener.
func (c RelayConfig) Listener() (relay.Listener, error) {
	host, _, err := net.SplitHostPort(c.Address)
	switch {
	case err != nil || host == "":
		return nil, errors.New("the BMC session relay address must be host:port")
	case !relay.ValidSite(c.Site):
		return nil, errors.New("the site's relay name must be a DNS label")
	case c.TokenFile == "":
		return nil, errors.New("the BMC session relay needs the site's token file")
	case c.Endpoint == "":
		return nil, errors.New("the BMC session relay needs the public endpoint the site reports")
	}
	if err := site.ValidRelayEndpoint(c.Endpoint); err != nil {
		return nil, err
	}
	var roots *x509.CertPool
	if c.CAFile != "" {
		data, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, fmt.Errorf("the BMC session relay CA: %w", err)
		}
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM(data) {
			return nil, errors.New("the BMC session relay CA holds no PEM certificate")
		}
	}
	if _, err := readToken(c.TokenFile); err != nil {
		return nil, err
	}
	return fileRelay{client: relay.Client{Address: c.Address, TLS: relay.ClientTLS(host, roots), Site: c.Site}, tokenFile: c.TokenFile}, nil
}

// fileRelay registers routes as the site, with the token its file holds
// at the time.
type fileRelay struct {
	client    relay.Client
	tokenFile string
}

func (f fileRelay) Listen(ctx context.Context, routeID string) (relay.Route, error) {
	token, err := readToken(f.tokenFile)
	if err != nil {
		return nil, err
	}
	client := f.client
	client.Token = token
	return client.Listen(ctx, routeID)
}

const maxTokenBytes = 4096

func readToken(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("the BMC session relay token: %w", err)
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		return "", errors.New("the BMC session relay token must be a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxTokenBytes+1))
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if len(data) > maxTokenBytes || token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", errors.New("the BMC session relay token file holds one nonempty token")
	}
	return token, nil
}
