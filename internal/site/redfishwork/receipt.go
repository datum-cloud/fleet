package redfishwork

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/site"
)

type ReceiptReader func(context.Context, *site.Work, Boot) (ops.BurnInResult, error)

type receiptQuery struct {
	Challenge  string `json:"challenge"`
	Device     string `json:"device"`
	UUID       string `json:"systemUUID"`
	Assignment string `json:"assignmentDigest"`
	Receipt    string `json:"receipt"`
}
type receiptReply struct {
	Query receiptQuery `json:"query"`
	State string       `json:"state"`
}

func OpenReceiptReader(origin, pki string) (ReceiptReader, error) {
	endpoint, err := url.Parse(origin)
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.Path != "" || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" || !filepath.IsAbs(pki) {
		return nil, errors.New("physical receipt reader needs an HTTPS origin and absolute PKI directory")
	}
	cert, err := tls.LoadX509KeyPair(filepath.Join(pki, "tls.crt"), filepath.Join(pki, "tls.key"))
	if err != nil {
		return nil, errors.New("missing or invalid receipt client identity")
	}
	pem, err := os.ReadFile(filepath.Join(pki, "ca.crt"))
	pool := x509.NewCertPool()
	if err != nil || !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("missing or invalid receipt authority")
	}
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return receiptReader(client, origin+"/v1/burn-in/observation"), nil
}

func receiptReader(client *http.Client, endpoint string) ReceiptReader {
	return func(ctx context.Context, work *site.Work, boot Boot) (ops.BurnInResult, error) {
		digest, err := work.Digest()
		if err != nil {
			return "", err
		}
		challenge := make([]byte, 32)
		if _, err := rand.Read(challenge); err != nil {
			return "", err
		}
		query := receiptQuery{hex.EncodeToString(challenge), work.Device, work.Snapshot.SystemUUID, digest, boot.Receipt}
		body, err := json.Marshal(query)
		if err != nil {
			return "", err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			return "", errors.New("authenticated receipt source unavailable")
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			return "", errors.New("receipt source did not confirm observation")
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, 4097))
		var reply receiptReply
		if err != nil || len(data) > 4096 || json.Unmarshal(data, &reply) != nil || reply.Query != query {
			return "", errors.New("invalid receipt observation binding")
		}
		switch reply.State {
		case "absent":
			return "", nil
		case "passed":
			return ops.BurnInPassed, nil
		case "failed":
			return ops.BurnInFailed, nil
		default:
			return "", errors.New("receipt source cannot prove a unique observation")
		}
	}
}
