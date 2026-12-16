package main

import (
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"time"

	"go.datum.net/datumctl/plugin"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// credentials says where the project's API is and how to authenticate.
type credentials struct {
	// Kubeconfig and Context choose a kubeconfig instead of datumctl.
	Kubeconfig, Context string
	// Project is the Datum Cloud project, from --project.
	Project string
	// Plugin is what datumctl passed to the plugin.
	Plugin plugin.PluginContext
}

// restConfig returns the project API's configuration: the kubeconfig when
// --kubeconfig or --context names one, and otherwise the project's control
// plane with datumctl's credentials. It never falls back to an ambient
// kubeconfig, which may reach some other cluster.
func (c credentials) restConfig() (*rest.Config, error) {
	if c.Kubeconfig == "" && c.Context == "" {
		if c.Plugin.APIHost == "" {
			return nil, errors.New("no MachineManagementSession API: run this as datumctl metal, or pass --kubeconfig")
		}
		return projectConfig(c.Plugin, c.Project)
	}
	if c.Kubeconfig == "" {
		// --context alone would read $KUBECONFIG or ~/.kube/config, which
		// may reach some other cluster.
		return nil, errors.New("--context needs --kubeconfig")
	}
	file, err := clientcmd.LoadFromFile(c.Kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("no MachineManagementSession API: read --kubeconfig: %w", err)
	}
	config, err := clientcmd.NewNonInteractiveClientConfig(*file, c.Context, &clientcmd.ConfigOverrides{}, nil).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("no MachineManagementSession API in --kubeconfig: %w", err)
	}
	config.UserAgent = userAgent()
	return config, nil
}

// projectConfig is the project's control plane, with a token from
// datumctl's credentials helper on every request.
func projectConfig(pc plugin.PluginContext, project string) (*rest.Config, error) {
	if project == "" {
		return nil, errors.New("no project: pass --project, or choose one with datumctl")
	}
	pc.Project = project
	host, err := pc.ControlPlaneURL()
	if err != nil {
		return nil, err
	}
	return datumConfig(host), nil
}

// platformConfig is the platform API, where the service catalog lists
// Services.
func platformConfig(pc plugin.PluginContext) (*rest.Config, error) {
	if pc.APIHost == "" {
		return nil, errors.New("DATUM_API_HOST is not set: run this as datumctl metal")
	}
	host := pc.APIHost
	if !strings.HasPrefix(host, "https://") && !strings.HasPrefix(host, "http://") {
		host = "https://" + host
	}
	return datumConfig(strings.TrimRight(host, "/")), nil
}

func datumConfig(host string) *rest.Config {
	tokens := &helperTokens{}
	return &rest.Config{
		Host:          host,
		UserAgent:     userAgent(),
		WrapTransport: func(next http.RoundTripper) http.RoundTripper { return &bearer{tokens: tokens, next: next} },
	}
}

// userAgent is "datumctl-metal/<version> (<os>/<arch>)": the platform
// attributes a request to a datumctl plugin by its first product token.
func userAgent() string {
	v := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '_', r == '+', r == '-':
			return r
		}
		return -1
	}, version)
	if v == "" {
		v = "dev"
	}
	return fmt.Sprintf("datumctl-%s/%s (%s/%s)", pluginName, v, runtime.GOOS, runtime.GOARCH)
}

// token gets a token from datumctl's credentials helper. Tests replace it.
var token = plugin.Token

// helperTokens reuses a token for a short while: a session makes several
// requests, and datumctl's tokens are short-lived.
type helperTokens struct {
	mu      sync.Mutex
	token   string
	fetched time.Time
}

const tokenReuse = 30 * time.Second

func (t *helperTokens) get() (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.token != "" && time.Since(t.fetched) < tokenReuse {
		return t.token, nil
	}
	got, err := token()
	if err != nil {
		return "", err
	}
	if got == "" {
		return "", errors.New("datumctl auth get-token printed no token")
	}
	t.token, t.fetched = got, time.Now()
	return got, nil
}

type bearer struct {
	tokens *helperTokens
	next   http.RoundTripper
}

func (b *bearer) RoundTrip(request *http.Request) (*http.Response, error) {
	token, err := b.tokens.get()
	if err != nil {
		return nil, err
	}
	request = request.Clone(request.Context())
	request.Header.Set("Authorization", "Bearer "+token)
	return b.next.RoundTrip(request)
}
