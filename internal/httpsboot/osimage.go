package httpsboot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"
)

const (
	GCSBaseURL        = "https://storage.googleapis.com"
	MetadataTokenURL  = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"
	imageWriteTimeout = 31 * time.Minute
	tokenEarly        = time.Minute

	OSImageDroppedMessage = "the window store dropped the window's OS image location: apply the BootWindow CRD that carries spec.osImage before opening a window for a private image"
)

type ImageStore interface {
	Holds(location string) bool
	Get(ctx context.Context, location string, header http.Header) (*http.Response, error)
}

type GCSImages struct {
	Buckets []string
	BaseURL string
	Client  *http.Client
	Token   func(context.Context) (string, error)
}

func NewGCSImages(buckets []string) *GCSImages {
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, DisableCompression: true, ResponseHeaderTimeout: time.Minute, ForceAttemptHTTP2: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	token := &MetadataToken{URL: MetadataTokenURL, Client: &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil}}}
	return &GCSImages{Buckets: slices.Clone(buckets), BaseURL: GCSBaseURL, Client: client, Token: token.Token}
}

func (g *GCSImages) Holds(location string) bool {
	bucket, _, ok := ParseStoreImage(location)
	return ok && slices.Contains(g.Buckets, bucket)
}

func (g *GCSImages) Get(ctx context.Context, location string, header http.Header) (*http.Response, error) {
	bucket, object, ok := ParseStoreImage(location)
	if !ok || !slices.Contains(g.Buckets, bucket) {
		return nil, errors.New("httpsboot: the image is not in a bucket the endpoint reads")
	}
	token, err := g.Token(ctx)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, g.BaseURL+"/"+bucket+"/"+object, nil)
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"Range", "If-Range"} {
		if value := header.Get(name); value != "" {
			request.Header.Set(name, value)
		}
	}
	request.Header.Set("Authorization", "Bearer "+token)
	return g.Client.Do(request)
}

type MetadataToken struct {
	URL    string
	Client *http.Client
	Now    func() time.Time

	mu      sync.Mutex
	token   string
	expires time.Time
}

func (m *MetadataToken) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *MetadataToken) Token(ctx context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.token != "" && m.now().Before(m.expires) {
		return m.token, nil
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, m.URL, nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("Metadata-Flavor", "Google")
	response, err := m.Client.Do(request)
	if err != nil {
		return "", fmt.Errorf("httpsboot: the metadata server: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("httpsboot: the metadata server answered %s", response.Status)
	}
	var answer struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
		TokenType   string `json:"token_type"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&answer); err != nil {
		return "", fmt.Errorf("httpsboot: the metadata server's token: %w", err)
	}
	if answer.AccessToken == "" || answer.TokenType != "Bearer" || answer.ExpiresIn <= 0 {
		return "", errors.New("httpsboot: the metadata server sent no bearer token")
	}
	m.token, m.expires = answer.AccessToken, m.now().Add(time.Duration(answer.ExpiresIn)*time.Second-tokenEarly)
	return m.token, nil
}
