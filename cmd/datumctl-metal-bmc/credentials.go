package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// The environment datumctl sets when it runs a plugin. The plugin reads
// these instead of datumctl's own configuration, so it needs no datumctl
// library.
const (
	envAPIHost           = "DATUM_API_HOST"
	envProject           = "DATUM_PROJECT"
	envCredentialsHelper = "DATUM_CREDENTIALS_HELPER"
	envSession           = "DATUM_SESSION"
)

// credentials says where the project's API is and how to authenticate.
type credentials struct {
	// Kubeconfig and Context choose a kubeconfig instead of the datumctl
	// plugin environment.
	Kubeconfig, Context string
	// Getenv reads the plugin environment.
	Getenv func(string) string
}

// restConfig returns the project API's configuration. Run as a datumctl
// plugin, with no kubeconfig flag, it uses the project datumctl selected and
// datumctl's own credentials helper. Otherwise it uses the kubeconfig.
func (c credentials) restConfig() (*rest.Config, error) {
	if c.Kubeconfig == "" && c.Context == "" && c.Getenv(envAPIHost) != "" {
		return pluginConfig(c.Getenv)
	}
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = c.Kubeconfig
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{CurrentContext: c.Context}).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("no MachineManagementSession API: run this as datumctl metal bmc, or pass --kubeconfig: %w", err)
	}
	return config, nil
}

// pluginConfig is the project control plane datumctl selected, with a
// bearer token from datumctl's credentials helper on every request.
func pluginConfig(getenv func(string) string) (*rest.Config, error) {
	project, helper := getenv(envProject), getenv(envCredentialsHelper)
	if project == "" {
		return nil, errors.New("datumctl selected no project: choose one with datumctl, then run datumctl metal bmc again")
	}
	if helper == "" {
		return nil, fmt.Errorf("%s is not set; run this as datumctl metal bmc", envCredentialsHelper)
	}
	host := strings.TrimRight(getenv(envAPIHost), "/")
	if !strings.HasPrefix(host, "https://") && !strings.HasPrefix(host, "http://") {
		host = "https://" + host
	}
	base, err := url.Parse(host)
	if err != nil || base.Host == "" {
		return nil, fmt.Errorf("%s is not a URL", envAPIHost)
	}
	tokens := &helperTokens{helper: helper, session: getenv(envSession)}
	return &rest.Config{
		Host:          host + "/apis/resourcemanager.miloapis.com/v1alpha1/projects/" + url.PathEscape(project) + "/control-plane",
		WrapTransport: func(next http.RoundTripper) http.RoundTripper { return &bearer{tokens: tokens, next: next} },
	}, nil
}

// helperTokens runs "datumctl auth get-token" for a token, and reuses one
// for a short while: datumctl's tokens are short-lived.
type helperTokens struct {
	helper, session string

	mu      sync.Mutex
	token   string
	fetched time.Time
}

const tokenReuse = 30 * time.Second

func (t *helperTokens) get(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.token != "" && time.Since(t.fetched) < tokenReuse {
		return t.token, nil
	}
	args := []string{"auth", "get-token"}
	if t.session != "" {
		args = append(args, "--session", t.session)
	}
	var stdout, stderr bytes.Buffer
	command := exec.CommandContext(ctx, t.helper, args...)
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		return "", fmt.Errorf("datumctl auth get-token: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	token := strings.TrimSpace(stdout.String())
	if token == "" {
		return "", errors.New("datumctl auth get-token printed no token")
	}
	t.token, t.fetched = token, time.Now()
	return token, nil
}

type bearer struct {
	tokens *helperTokens
	next   http.RoundTripper
}

func (b *bearer) RoundTrip(request *http.Request) (*http.Response, error) {
	token, err := b.tokens.get(request.Context())
	if err != nil {
		return nil, err
	}
	request = request.Clone(request.Context())
	request.Header.Set("Authorization", "Bearer "+token)
	return b.next.RoundTrip(request)
}
