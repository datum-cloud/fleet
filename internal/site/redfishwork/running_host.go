package redfishwork

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
	"golang.org/x/crypto/ssh"
)

//go:embed running_host.py
var runningWorkload string

func workloadDigest() string { return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(runningWorkload))) }

type RunningHost struct {
	Device, UID                                                             string
	Endpoint, HostKey, CallbackOrigin, Listen, CertFile, TLSKeyFile, CAFile string
	Signer                                                                  func(context.Context) (ssh.Signer, error)
}

func (worker Commissioning) runningBurnIn(ctx context.Context, work *site.Work, spec ops.DeviceCommissioningSpec) (any, error) {
	journal, err := work.Store().Journal(work.Device)
	if err != nil {
		return nil, err
	}
	for _, entry := range journal {
		if entry.Operation == work.Key() {
			return nil, errors.New("running-host execution already journaled; do not resend")
		}
	}
	evidence, phase, mismatches, err := worker.preflight(ctx, work, spec)
	if err != nil {
		return nil, err
	}
	if len(mismatches) > 0 {
		evidence.Result = ops.CommissioningFailed
		evidence.FailedPhase = phase
		evidence.Mismatches = bound(mismatches)
		return fit(evidence), nil
	}
	before, err := conn(work).Observe(ctx)
	if err != nil {
		return nil, err
	}
	if before.State != "On" {
		return nil, errors.New("running-host commissioning requires a powered-on system")
	}
	var burn ops.BurnInEvidence
	if err := work.Step(ctx, site.Step{Name: "ssh-burnin", Send: func(ctx context.Context) error {
		var err error
		burn, err = worker.RunningHost.execute(ctx, work, spec.Plan.Content.BurnIn.Duration.Duration, worker.now)
		return err
	}}); err != nil {
		return nil, err
	}
	if burn.Result == "" {
		return nil, errors.New("running-host workload result unavailable; do not resend")
	}
	if err := work.Step(ctx, site.Step{Name: "redfish-off", Payload: "GracefulShutdown", Send: func(ctx context.Context) error { return worker.gracefulShutdown(ctx, work) }}); err != nil {
		return nil, err
	}
	final, err := conn(work).Observe(ctx)
	if err != nil || final.State != "Off" {
		return nil, errors.New("final Redfish Off not confirmed")
	}
	burn.RedfishOff = true
	evidence.BurnIn = &burn
	for _, name := range []string{"ssh-burnin", "redfish-off"} {
		at, ok := work.JournaledAt(name)
		if !ok {
			return nil, errors.New("running-host journal incomplete")
		}
		evidence.Steps = append(evidence.Steps, ops.StepEvidence{Name: name, CompletedAt: metaNow(at)})
	}
	after, err := conn(work).BMC.Hardware(ctx, conn(work).System)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(after.UUID, evidence.SystemUUID) || !strings.EqualFold(after.SerialNumber, evidence.SerialNumber) {
		return nil, errors.New("final hardware identity differs")
	}
	evidence.Result = ops.CommissioningPassed
	if !after.Healthy || burn.Result != ops.BurnInPassed {
		evidence.Result = ops.CommissioningFailed
		evidence.FailedPhase = ops.PhaseBurnIn
		evidence.Mismatches = []string{"workload failed or final hardware unhealthy"}
	}
	return fit(evidence), nil
}

func (worker Commissioning) gracefulShutdown(ctx context.Context, work *site.Work) error {
	bound := worker.PowerOffBound
	if bound <= 0 {
		bound = defaultPowerOffBound
	}
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	connection := conn(work)
	power, err := connection.Observe(ctx)
	if err != nil || power.State == "Off" {
		return err
	}
	if power.State != "On" {
		return errors.New("unexpected power state before graceful shutdown")
	}
	err = connection.Reset(ctx, "GracefulShutdown")
	if errors.Is(err, redfish.ErrUnauthorized) || errors.Is(err, redfish.ErrUnsupported) {
		return err
	}
	poll, _, _, _ := worker.durations()
	for {
		power, err = connection.Observe(ctx)
		if err != nil || power.State == "Off" {
			return err
		}
		if err := sleep(ctx, poll); err != nil {
			return err
		}
	}
}

func (host RunningHost) execute(ctx context.Context, work *site.Work, duration time.Duration, now func() time.Time) (ops.BurnInEvidence, error) {
	var evidence ops.BurnInEvidence
	if work.Device != host.Device || host.UID == "" || work.Snapshot.Extra[custody.PhysicalDeviceUIDKey] != host.UID {
		return evidence, errors.New("SSH enrollment differs from admitted Device lifetime")
	}
	origin, err := url.Parse(host.CallbackOrigin)
	if err != nil || origin.Scheme != "https" || origin.Host == "" || origin.Path != "" || origin.User != nil || origin.RawQuery != "" || origin.Fragment != "" {
		return evidence, errors.New("invalid callback HTTPS origin")
	}
	if host.Signer == nil {
		return evidence, errors.New("SSH identity unavailable")
	}
	signer, err := host.Signer(ctx)
	if err != nil {
		return evidence, errors.New("invalid SSH identity")
	}
	conf := &ssh.ClientConfig{User: "root", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
		if ssh.FingerprintSHA256(key) != host.HostKey {
			return errors.New("SSH host key mismatch")
		}
		return nil
	}}
	dialer := net.Dialer{Timeout: 10 * time.Second}
	raw, err := dialer.DialContext(ctx, "tcp", host.Endpoint)
	if err != nil {
		return evidence, errors.New("SSH endpoint unavailable")
	}
	defer raw.Close()
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	raw.SetDeadline(time.Now().Add(15 * time.Second))
	network, channels, requests, err := ssh.NewClientConn(raw, host.Endpoint, conf)
	if err != nil {
		return evidence, errors.New("pinned SSH authentication failed")
	}
	raw.SetDeadline(time.Time{})
	client := ssh.NewClient(network, channels, requests)
	defer client.Close()
	session, err := client.NewSession()
	if err != nil {
		return evidence, errors.New("SSH session unavailable")
	}
	defer session.Close()
	cert, err := tls.LoadX509KeyPair(host.CertFile, host.TLSKeyFile)
	if err != nil {
		return evidence, errors.New("invalid callback server identity")
	}
	ca, err := os.ReadFile(host.CAFile)
	if err != nil {
		return evidence, errors.New("callback CA unavailable")
	}
	listener, err := net.Listen("tcp", host.Listen)
	if err != nil {
		return evidence, errors.New("callback listener unavailable")
	}
	defer listener.Close()
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return evidence, err
	}
	token := hex.EncodeToString(secret[:])
	assignment, err := work.Assignment.Digest()
	if err != nil {
		return evidence, err
	}
	path := "/commission/" + assignment
	type receipt struct {
		result ops.BurnInResult
		at     time.Time
	}
	receipts := make(chan receipt, 1)
	server := &http.Server{ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, MaxHeaderBytes: 8192, Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != "POST" || request.URL.RequestURI() != path || subtle.ConstantTimeCompare([]byte(request.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			writer.WriteHeader(403)
			return
		}
		body, err := io.ReadAll(io.LimitReader(request.Body, 7))
		result := ops.BurnInPassed
		if string(body) == "failed" {
			result = ops.BurnInFailed
		} else if string(body) != "passed" {
			err = errors.New("invalid verdict")
		}
		if err != nil {
			writer.WriteHeader(400)
			return
		}
		select {
		case receipts <- receipt{result, now()}:
			writer.WriteHeader(204)
		default:
			writer.WriteHeader(409)
		}
	})}
	defer server.Close()
	go server.Serve(tls.NewListener(listener, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}))
	input, _ := json.Marshal(map[string]any{"seconds": int(duration / time.Second), "ca": string(ca), "url": host.CallbackOrigin + path, "token": token, "uuid": work.Snapshot.SystemUUID})
	session.Stdin = strings.NewReader(string(input))
	start := now()
	command := "exec /usr/bin/python3 -I -c '" + strings.ReplaceAll(runningWorkload, "'", "'\\''") + "'"
	if err := session.Run(command); err != nil {
		return evidence, errors.New("running-host workload did not confirm completion")
	}
	select {
	case got := <-receipts:
		if got.result == ops.BurnInPassed && got.at.Sub(start) < duration {
			return evidence, errors.New("callback arrived before admitted duration")
		}
		return ops.BurnInEvidence{Method: ops.RunningHostSSH, WorkloadDigest: workloadDigest(), Result: got.result, StartedAt: metaNow(start), CompletedAt: metaNow(got.at)}, nil
	default:
		return evidence, errors.New("missing authenticated workload callback")
	}
}
