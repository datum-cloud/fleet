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
	"reflect"
	"time"
	"unicode/utf8"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/site"
	strictjson "sigs.k8s.io/json"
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

type receiptObservation struct {
	Assignment string
	Receipt    string
	Verdict    ops.BurnInResult
	Conflict   bool
	Pending    bool
}

const records = "burnin-verdicts"

func (Commissioning) Unresolved(work *site.Work) (bool, error) {
	var record receiptObservation
	found, err := work.Store().GetRecord(work.Device, records, work.Key(), &record)
	if err != nil || !found {
		return false, err
	}
	digest, err := work.Digest()
	return record.Pending || record.Conflict || record.Assignment != digest, err
}

func (config Config) retainedReceipt(ctx context.Context, work *site.Work, boot Boot) (ops.BurnInResult, error) {
	digest, err := work.Digest()
	if err != nil {
		return "", err
	}
	var record receiptObservation
	found, err := work.Store().GetRecord(work.Device, records, work.Key(), &record)
	if err != nil {
		return "", err
	}
	if found && (record.Pending || record.Conflict || record.Assignment != digest || record.Receipt != boot.Receipt || (record.Verdict != "" && record.Verdict != ops.BurnInPassed && record.Verdict != ops.BurnInFailed)) {
		return "", errors.New("inconsistent retained burn-in observation")
	}
	record.Assignment, record.Receipt, record.Pending = digest, boot.Receipt, true
	if err := work.Store().PutRecord(work.Device, work.Fence, records, work.Key(), record); err != nil {
		return "", err
	}
	verdict, err := config.BurnInReceipt(ctx, work, boot)
	if cause := context.Cause(ctx); cause != nil {
		return "", cause
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return "", context.DeadlineExceeded
	}
	if err != nil {
		return "", err
	}
	record.Pending = false
	if record.Verdict != "" && verdict != record.Verdict {
		record.Conflict = true
		if err := work.Store().PutRecord(work.Device, work.Fence, records, work.Key(), record); err != nil {
			return "", err
		}
		return "", errors.New("burn-in observations disagree")
	}
	if verdict != "" && verdict != ops.BurnInPassed && verdict != ops.BurnInFailed {
		return "", errors.New("invalid burn-in verdict")
	}
	record.Verdict = verdict
	if verdict != "" {
		journaled, err := journaledBurnIn(work)
		if err != nil {
			return "", err
		}
		record.Conflict = !journaled
	}
	if err := work.Store().PutRecord(work.Device, work.Fence, records, work.Key(), record); err != nil {
		return "", err
	}
	if record.Conflict {
		return "", errors.New("burn-in verdict without journaled boot")
	}
	return verdict, nil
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
		if err != nil || len(data) > 4096 || !utf8.Valid(data) {
			return "", errors.New("invalid receipt observation binding")
		}
		var wire struct {
			Query map[string]any `json:"query"`
			State string         `json:"state"`
		}
		strictErrors, err := strictjson.UnmarshalStrict(data, &wire)
		var bindings map[string]any
		if err != nil || len(strictErrors) != 0 || json.Unmarshal(body, &bindings) != nil || !reflect.DeepEqual(wire.Query, bindings) {
			return "", errors.New("invalid receipt observation binding")
		}
		switch wire.State {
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
