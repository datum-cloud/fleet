package redfishwork

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"golang.org/x/crypto/ssh"
)

func TestRunningHostCommissioning(t *testing.T) {
	for _, scenario := range []string{"pass", "fail", "early", "forged", "missing", "disconnect", "no-off", "delayed-off", "ambiguous-off", "ambiguous-on", "off-unreadable", "refused", "unsupported", "wrong-pin", "wrong-uid", "wrong-digest", "powered-off"} {
		t.Run(scenario, func(t *testing.T) {
			lab := newLab(t)
			lab.power = "On"
			if scenario == "powered-off" {
				lab.power = "Off"
			}
			lab.delayOff = scenario == "delayed-off"
			lab.graceful = scenario != "unsupported"
			lab.ignoreOff = lab.delayOff || scenario == "no-off" || scenario == "ambiguous-on" || scenario == "refused"
			if strings.HasPrefix(scenario, "ambiguous-") {
				lab.gracefulResponse = http.StatusServiceUnavailable
			}
			if scenario == "refused" {
				lab.gracefulResponse = http.StatusUnauthorized
			}
			lab.offReadFailure = scenario == "off-unreadable"
			runner := commissioningRunner(t, lab)
			worker := runner.Kinds["DeviceCommissioning"].(Commissioning)
			worker.PowerOffBound = 500 * time.Millisecond
			var advance atomic.Bool
			worker.Now = func() time.Time {
				if advance.Load() {
					return time.Now().Add(time.Minute)
				}
				return time.Now()
			}
			listen := func() net.Listener {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				return ln
			}
			callback := listen()
			addr := callback.Addr().String()
			callback.Close()
			peer := listen()
			defer peer.Close()
			cert := selfSigned(t)
			signer, err := ssh.NewSignerFromKey(cert.PrivateKey)
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			write := func(name, kind string, data []byte) string {
				path := filepath.Join(dir, name)
				if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: data}), 0600); err != nil {
					t.Fatal(err)
				}
				return path
			}
			der, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
			if err != nil {
				t.Fatal(err)
			}
			key := write("key", "PRIVATE KEY", der)
			certificate := write("cert", "CERTIFICATE", cert.Certificate[0])
			worker.RunningHost = &RunningHost{Device: device, UID: "uid", Endpoint: peer.Addr().String(), HostKey: ssh.FingerprintSHA256(signer.PublicKey()), Signer: func(context.Context) (ssh.Signer, error) { return signer, nil }, Listen: addr, CallbackOrigin: "https://" + addr, CertFile: certificate, TLSKeyFile: key, CAFile: certificate}
			if scenario == "wrong-pin" {
				worker.RunningHost.HostKey = "wrong"
			}
			if scenario == "wrong-uid" {
				worker.RunningHost.UID = "other"
			}
			runner.Kinds["DeviceCommissioning"] = worker
			spec := planSpec(t, func(plan *ops.CommissioningPlanContent) {
				plan.BurnIn.Method = ops.RunningHostSSH
				plan.BurnIn.Image.Digest = workloadDigest()
				if scenario == "wrong-digest" {
					plan.BurnIn.Image.Digest = labBurnIn
				}
			})
			assignment := assignment(lab, "DeviceCommissioning", "synthetic", 1, spec)
			assignment.Snapshot.BootMACAddress = ""
			assignment.Snapshot.Extra = map[string]string{custody.PhysicalDeviceUIDKey: "uid", custody.SnapshotSerialNumber: lab.serial}
			digest, _ := assignment.Digest()
			var executions atomic.Int64
			go func() {
				raw, err := peer.Accept()
				if err != nil {
					return
				}
				defer raw.Close()
				config := &ssh.ServerConfig{PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
					if meta.User() != "root" || !bytes.Equal(key.Marshal(), signer.PublicKey().Marshal()) {
						return nil, fmt.Errorf("wrong credential")
					}
					return nil, nil
				}}
				config.AddHostKey(signer)
				conn, channels, requests, err := ssh.NewServerConn(raw, config)
				if err != nil {
					return
				}
				defer conn.Close()
				go ssh.DiscardRequests(requests)
				for incoming := range channels {
					channel, requests, err := incoming.Accept()
					if err != nil {
						return
					}
					for request := range requests {
						if request.Type != "exec" {
							request.Reply(false, nil)
							continue
						}
						executions.Add(1)
						var invocation struct{ Command string }
						if err := ssh.Unmarshal(request.Payload, &invocation); err != nil || invocation.Command != "exec /usr/bin/python3 -I -c '"+strings.ReplaceAll(runningWorkload, "'", "'\\''")+"'" {
							t.Error("SSH command does not carry the pinned workload")
						}
						request.Reply(true, nil)
						var bootstrap struct {
							Seconds              int
							UUID, Token, URL, CA string
						}
						if err := json.NewDecoder(channel).Decode(&bootstrap); err != nil {
							return
						}
						if bootstrap.Seconds != 60 || bootstrap.UUID != uuid || bootstrap.URL != "https://"+addr+"/commission/"+digest || len(bootstrap.Token) != 64 || bytes.Contains(request.Payload, []byte(bootstrap.Token)) {
							t.Error("incorrect or exposed bootstrap")
						}
						pool := x509.NewCertPool()
						if scenario == "disconnect" {
							return
						}
						if scenario == "missing" {
							channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
							channel.Close()
							return
						}
						pool.AppendCertsFromPEM([]byte(bootstrap.CA))
						client := http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}, Timeout: time.Second}
						defer client.CloseIdleConnections()
						verdict := "passed"
						if scenario == "fail" {
							verdict = "failed"
						}
						if scenario != "early" {
							advance.Store(true)
						}
						req, _ := http.NewRequest("POST", bootstrap.URL, strings.NewReader(verdict))
						if scenario != "forged" {
							req.Header.Set("Authorization", "Bearer "+bootstrap.Token)
						}
						resp, err := client.Do(req)
						if err != nil {
							t.Error(err)
							return
						}
						resp.Body.Close()
						if (resp.StatusCode == 204) != (scenario != "forged") {
							t.Error("unexpected callback status", resp.StatusCode)
						}
						channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
						channel.Close()
						return
					}
				}
			}()
			result, err := runner.Run(context.Background(), assignment)
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "pass", "fail", "ambiguous-off", "delayed-off":
				var evidence ops.CommissioningEvidence
				if err := json.Unmarshal(result.Evidence, &evidence); err != nil {
					t.Fatalf("%+v: %v", result, err)
				}
				operation := &ops.DeviceCommissioning{Spec: spec, Status: ops.OperationStatus{Snapshot: &assignment.Snapshot}}
				if _, err := custody.DeviceCommissioningKind().Evidence(operation, result.Evidence); err != nil {
					t.Fatal(err)
				}
				if result.Phase != ops.PhaseSucceeded || (evidence.Result == ops.CommissioningPassed) != (scenario != "fail") || !evidence.BurnIn.RedfishOff || lab.effectCount() != 1 {
					t.Fatalf("wrong evidence: %+v", evidence)
				}
			case "wrong-uid", "unsupported", "wrong-digest", "powered-off":
				if result.Phase != ops.PhaseFailed || executions.Load() != 0 {
					t.Fatal(result)
				}
			default:
				if result.Phase != ops.PhaseOutcomeUnknown || len(result.Evidence) != 0 {
					t.Fatalf("unproven result: %+v", result)
				}
			}
			before := executions.Load()
			if _, err := runner.Run(context.Background(), assignment); err != nil || executions.Load() != before {
				t.Fatal("assignment resent", err)
			}
			lab.mu.Lock()
			defer lab.mu.Unlock()
			wantPosts := 0
			switch scenario {
			case "pass", "fail", "delayed-off", "ambiguous-off", "ambiguous-on", "no-off", "off-unreadable", "refused":
				wantPosts = 1
			}
			if lab.gracefulPosts != wantPosts || lab.effects != wantPosts {
				t.Fatalf("graceful requests %d, all mutations %d; want %d", lab.gracefulPosts, lab.effects, wantPosts)
			}
		})
	}
}
