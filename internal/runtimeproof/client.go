package runtimeproof

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type ClientConfig struct {
	Endpoint string   `json:"endpoint"`
	Token    string   `json:"token"`
	CAPEM    string   `json:"caPEM"`
	Expected Expected `json:"expected"`
}

func ReadClientConfig(path string) (ClientConfig, error) {
	var config ClientConfig
	raw, err := PrivateFile(path, 65536)
	if err != nil {
		return config, err
	}
	err = decode(raw, &config)
	return config, err
}

func Enroll(ctx context.Context, config ClientConfig, raw []byte) error {
	if _, err := ParseReceipt(config.Expected, raw); err != nil {
		return err
	}
	endpoint, err := url.Parse(config.Endpoint)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || endpoint.Path == "" || endpoint.Path == "/" || config.Token == "" || strings.ContainsAny(config.Token, "\r\n") {
		return errors.New("invalid enrollment configuration")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(config.CAPEM)) {
		return errors.New("explicit enrollment CA required")
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}, MaxResponseHeaderBytes: MaxBytes, DisableCompression: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("enrollment redirects forbidden") }}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, config.Endpoint, bytes.NewReader(raw))
	if err != nil {
		return errors.New("invalid enrollment request")
	}
	request.Header.Set("Authorization", "Bearer "+config.Token)
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return errors.New("enrollment transport failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return errors.New("enrollment was not accepted")
	}
	responseBytes, err := io.ReadAll(io.LimitReader(response.Body, MaxBytes+1))
	if err != nil || len(responseBytes) > MaxBytes {
		return errors.New("invalid enrollment acknowledgement")
	}
	var ack Ack
	if decode(responseBytes, &ack) != nil || ack.Schema != "fleet-enrollment-ack/v1" || !ack.Durable || ack.OperationUID != config.Expected.OperationUID || ack.InstallationIncarnation != config.Expected.InstallationIncarnation || ack.ReceiptSHA256 != Hash(raw) {
		return errors.New("durable exact receipt not acknowledged")
	}
	return nil
}
