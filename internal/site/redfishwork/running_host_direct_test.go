package redfishwork

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
	"golang.org/x/crypto/ssh"
)

// forwardedPort is the loopback port the test host's sshd says it bound.
const forwardedPort = 42424

// TestRunningHostDirectSite covers a host enrolled at a site the coordinator
// reaches directly: it is bound by its system UUID, and its workload reports
// to a loopback port the host's sshd forwards over the worker's connection.
func TestRunningHostDirectSite(t *testing.T) {
	for _, scenario := range []string{"pass", "wrong-system", "physical-route", "forged"} {
		t.Run(scenario, func(t *testing.T) {
			lab := newLab(t)
			lab.power, lab.graceful = "On", true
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
			peer, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			signer, err := ssh.NewSignerFromKey(selfSigned(t).PrivateKey)
			if err != nil {
				t.Fatal(err)
			}
			system := uuid
			if scenario == "wrong-system" {
				system = "00000000-0000-4000-8000-0000000000ff"
			}
			worker.RunningHost = &RunningHost{Device: device, SystemUUID: strings.ToUpper(system), Endpoint: peer.Addr().String(), HostKey: ssh.FingerprintSHA256(signer.PublicKey()), Signer: func(context.Context) (ssh.Signer, error) { return signer, nil }}
			runner.Kinds["DeviceCommissioning"] = worker
			spec := planSpec(t, func(plan *ops.CommissioningPlanContent) {
				plan.BurnIn.Method = ops.RunningHostSSH
				plan.BurnIn.Image.Digest = workloadDigest()
			})
			assignment := assignment(lab, "DeviceCommissioning", "synthetic", 1, spec)
			assignment.Snapshot.BootMACAddress = ""
			assignment.Snapshot.Extra = map[string]string{custody.SnapshotSerialNumber: lab.serial}
			if scenario == "physical-route" {
				assignment.Snapshot.Extra[custody.PhysicalRouteKey] = "route"
			}
			digest, _ := assignment.Digest()
			var executions atomic.Int64
			go serveForwardingHost(t, peer, signer, func(conn *ssh.ServerConn, channel ssh.Channel, payload []byte) {
				executions.Add(1)
				var bootstrap struct {
					Seconds              int
					UUID, Token, URL, CA string
				}
				if err := json.NewDecoder(channel).Decode(&bootstrap); err != nil {
					return
				}
				want := "https://127.0.0.1:" + strconv.Itoa(forwardedPort) + "/commission/" + digest
				if bootstrap.Seconds != 60 || bootstrap.UUID != uuid || bootstrap.URL != want || len(bootstrap.Token) != 64 || bytes.Contains(payload, []byte(bootstrap.Token)) {
					t.Errorf("incorrect or exposed bootstrap: %s", bootstrap.URL)
				}
				pool := x509.NewCertPool()
				pool.AppendCertsFromPEM([]byte(bootstrap.CA))
				target, _ := url.Parse(bootstrap.URL)
				// The host's connection to its own loopback port reaches the
				// worker as a forwarded channel on the same SSH connection.
				client := http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: target.Hostname()}, DialContext: func(context.Context, string, string) (net.Conn, error) {
					forwarded, requests, err := conn.OpenChannel("forwarded-tcpip", ssh.Marshal(struct {
						Address    string
						Port       uint32
						Originator string
						OriginPort uint32
					}{"127.0.0.1", forwardedPort, "127.0.0.1", 50000}))
					if err != nil {
						return nil, err
					}
					go ssh.DiscardRequests(requests)
					return channelConn{forwarded}, nil
				}}}
				defer client.CloseIdleConnections()
				advance.Store(true)
				request, _ := http.NewRequest("POST", bootstrap.URL, strings.NewReader("passed"))
				if scenario != "forged" {
					request.Header.Set("Authorization", "Bearer "+bootstrap.Token)
				}
				response, err := client.Do(request)
				if err != nil {
					t.Error(err)
					return
				}
				response.Body.Close()
				if (response.StatusCode == 204) != (scenario != "forged") {
					t.Error("unexpected callback status", response.StatusCode)
				}
			})
			result, err := runner.Run(context.Background(), assignment)
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "pass":
				var evidence ops.CommissioningEvidence
				if err := json.Unmarshal(result.Evidence, &evidence); err != nil {
					t.Fatalf("%+v: %v", result, err)
				}
				operation := &ops.DeviceCommissioning{Spec: spec, Status: ops.OperationStatus{Snapshot: &assignment.Snapshot}}
				if _, err := custody.DeviceCommissioningKind().Evidence(operation, result.Evidence); err != nil {
					t.Fatal(err)
				}
				if result.Phase != ops.PhaseSucceeded || evidence.Result != ops.CommissioningPassed || !evidence.BurnIn.RedfishOff || lab.effectCount() != 1 {
					t.Fatalf("wrong evidence: %+v", evidence)
				}
			case "forged":
				if result.Phase != ops.PhaseOutcomeUnknown || len(result.Evidence) != 0 {
					t.Fatalf("unproven result: %+v", result)
				}
			default:
				if result.Phase != ops.PhaseFailed || executions.Load() != 0 || lab.effectCount() != 0 {
					t.Fatalf("an unenrolled assignment ran: %+v", result)
				}
			}
		})
	}
}

// serveForwardingHost is a host's sshd for one connection: it authenticates
// root's enrolled key, grants one loopback forward and hands each exec to run.
func serveForwardingHost(t *testing.T, listener net.Listener, signer ssh.Signer, run func(*ssh.ServerConn, ssh.Channel, []byte)) {
	raw, err := listener.Accept()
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
	go func() {
		for request := range requests {
			var forward struct {
				Address string
				Port    uint32
			}
			if request.Type != "tcpip-forward" || ssh.Unmarshal(request.Payload, &forward) != nil || forward.Address != "127.0.0.1" || forward.Port != 0 {
				if request.Type == "tcpip-forward" {
					t.Errorf("the worker asked to listen on %s:%d", forward.Address, forward.Port)
				}
				request.Reply(request.Type == "cancel-tcpip-forward", nil)
				continue
			}
			request.Reply(true, ssh.Marshal(struct{ Port uint32 }{forwardedPort}))
		}
	}()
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
			request.Reply(true, nil)
			run(conn, channel, request.Payload)
			channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
			channel.Close()
			return
		}
	}
}

// channelConn is an SSH channel as the connection the host's HTTP client
// holds to its loopback port.
type channelConn struct{ ssh.Channel }

func (channelConn) LocalAddr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }
func (channelConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: forwardedPort}
}
func (channelConn) SetDeadline(time.Time) error      { return nil }
func (channelConn) SetReadDeadline(time.Time) error  { return nil }
func (channelConn) SetWriteDeadline(time.Time) error { return nil }

// A cell member with no callback origin refuses its own Device: it must not
// fall back to the port a direct site forwards.
func TestRunningHostCellMemberNeedsItsOrigin(t *testing.T) {
	work := &site.Work{}
	work.Device = "default/server-example-001"
	work.Snapshot.Extra = map[string]string{custody.PhysicalDeviceUIDKey: "uid"}
	host := &RunningHost{Device: work.Device, UID: "uid"}
	if host.admits(work) {
		t.Fatal("a cell member without a callback origin was admitted")
	}
	host.CallbackOrigin = "https://callback.example.test"
	if !host.admits(work) {
		t.Fatal("a cell member with its origin was refused")
	}
}
