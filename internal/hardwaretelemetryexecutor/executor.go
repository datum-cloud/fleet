package hardwaretelemetryexecutor

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	"go.datum.net/fleet/internal/hardwaretelemetryadmission"
)

var ErrUnavailable = errors.New("telemetry executor unavailable")

type Config struct {
	Endpoint        string `json:"endpoint"`
	CAFile          string `json:"caFile"`
	CertificateFile string `json:"certificateFile"`
	KeyFile         string `json:"keyFile"`
}

type Client struct {
	endpoint string
	client   *http.Client
}

type command struct {
	PhysicalUUID string `json:"physical_uuid"`
	URL          string `json:"url"`
	Username     string `json:"username"`
	Password     string `json:"password"`
	Pin          string `json:"pin"`
}

type result struct {
	Status int    `json:"status"`
	Body   []byte `json:"body"`
}

func NewClient(config Config) (*Client, error) {
	endpoint, err := url.Parse(config.Endpoint)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") {
		return nil, ErrUnavailable
	}
	ca, err := os.ReadFile(config.CAFile)
	if err != nil {
		return nil, ErrUnavailable
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, ErrUnavailable
	}
	certificate, err := tls.LoadX509KeyPair(config.CertificateFile, config.KeyFile)
	if err != nil {
		return nil, ErrUnavailable
	}
	return &Client{endpoint: strings.TrimRight(config.Endpoint, "/") + "/execute", client: &http.Client{
		Timeout:       50 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return ErrUnavailable },
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, Certificates: []tls.Certificate{certificate}}},
	}}, nil
}

func (client *Client) Execute(physicalUUID, pin string, request *http.Request) (*http.Response, error) {
	if request == nil || request.URL == nil || request.Method != http.MethodGet || request.Body != nil {
		return nil, ErrUnavailable
	}
	username, password, ok := request.BasicAuth()
	if !ok {
		return nil, ErrUnavailable
	}
	body, err := json.Marshal(command{PhysicalUUID: physicalUUID, URL: request.URL.String(), Username: username, Password: password, Pin: pin})
	if err != nil {
		return nil, ErrUnavailable
	}
	rpc, err := http.NewRequestWithContext(request.Context(), http.MethodPost, client.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, ErrUnavailable
	}
	rpc.Header.Set("Content-Type", "application/json")
	response, err := client.client.Do(rpc)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer response.Body.Close()
	var decoded result
	if response.StatusCode != http.StatusOK || decode(response.Body, 3<<20, &decoded) != nil || decoded.Status < 100 || decoded.Status > 599 {
		return nil, ErrUnavailable
	}
	return &http.Response{StatusCode: decoded.Status, Body: io.NopCloser(bytes.NewReader(decoded.Body)), Header: make(http.Header), Request: request}, nil
}

func Handler(store *hardwaretelemetryadmission.Store, managerIdentity string) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if managerIdentity == "" || request.TLS == nil || len(request.TLS.VerifiedChains) == 0 || len(request.TLS.PeerCertificates) == 0 || len(request.TLS.PeerCertificates[0].URIs) != 1 || request.TLS.PeerCertificates[0].URIs[0].String() != managerIdentity {
			http.Error(writer, "executor access denied", http.StatusForbidden)
			return
		}
		if request.Method != http.MethodPost || request.URL.Path != "/execute" || request.URL.RawQuery != "" {
			http.Error(writer, "invalid executor request", http.StatusBadRequest)
			return
		}
		var selected command
		if store == nil || decode(request.Body, 64<<10, &selected) != nil {
			http.Error(writer, "invalid executor request", http.StatusBadRequest)
			return
		}
		response, err := execute(request, store, selected)
		if err != nil {
			http.Error(writer, "telemetry executor unavailable", http.StatusServiceUnavailable)
			return
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err != nil {
			http.Error(writer, "telemetry executor unavailable", http.StatusServiceUnavailable)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(writer).Encode(result{Status: response.StatusCode, Body: body})
	})
}

func execute(parent *http.Request, store *hardwaretelemetryadmission.Store, selected command) (*http.Response, error) {
	endpoint, err := url.Parse(selected.URL)
	if err != nil {
		return nil, ErrUnavailable
	}
	binding := hardwaretelemetryadmission.Binding{ScopeID: selected.PhysicalUUID, PhysicalUUID: selected.PhysicalUUID, BMCOrigin: endpoint.Scheme + "://" + endpoint.Host, SPKISHA256: selected.Pin}
	pin, pinErr := hex.DecodeString(selected.Pin)
	if err != nil || pinErr != nil || len(pin) != sha256.Size || !binding.Valid() || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" || endpoint.RawPath != "" || strings.ContainsAny(selected.URL, "\\%#") || path.Clean(endpoint.Path) != strings.TrimSuffix(endpoint.Path, "/") || !strings.HasPrefix(endpoint.Path, "/redfish/v1/") || selected.Username == "" || selected.Password == "" || strings.ContainsAny(selected.Username, ":\r\n") {
		return nil, ErrUnavailable
	}
	transport := &http.Transport{DisableCompression: true, TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS12, InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return ErrUnavailable
			}
			certificate := state.PeerCertificates[0]
			digest := sha256.Sum256(certificate.RawSubjectPublicKeyInfo)
			now := time.Now()
			if subtle.ConstantTimeCompare(pin, digest[:]) != 1 || now.Before(certificate.NotBefore) || !now.Before(certificate.NotAfter) {
				return ErrUnavailable
			}
			return nil
		},
	}, MaxResponseHeaderBytes: 16 << 10}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(parent.Context(), http.MethodGet, selected.URL, nil)
	if err != nil {
		return nil, ErrUnavailable
	}
	request.SetBasicAuth(selected.Username, selected.Password)
	request.Header.Set("Accept", "application/json")
	inputs, _ := json.Marshal(selected)
	digest := sha256.Sum256(inputs)
	return store.Do(binding, hex.EncodeToString(digest[:]), &http.Client{Transport: transport, Timeout: 45 * time.Second}, request)
}

func decode(reader io.Reader, maximum int64, output any) error {
	body, err := io.ReadAll(io.LimitReader(reader, maximum+1))
	if err != nil || int64(len(body)) > maximum {
		return ErrUnavailable
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if decoder.Decode(output) != nil || decoder.Decode(new(any)) != io.EOF {
		return ErrUnavailable
	}
	return nil
}
