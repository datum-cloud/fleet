package acceptancevm

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	v2 "go.datum.net/fleet/internal/runtimeproofv2"
	"golang.org/x/crypto/ssh"
)

func TestOwnedCommandCancellationReapsProcess(t *testing.T) {
	executable, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 20; attempt++ {
		ctx, cancel := context.WithCancel(context.Background())
		process, err := startCommand(ctx, executable, []string{"30"}, filepath.Join(t.TempDir(), "process.log"))
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		cancel()
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		err = process.stop(cleanup)
		stop()
		if err != nil {
			t.Fatalf("cleanup %d: %v", attempt, err)
		}
		select {
		case <-process.done:
		default:
			t.Fatal("cleanup did not reap")
		}
	}
}

func TestOwnedCommandExitedLeaderWithSurvivingHelper(t *testing.T) {
	executable, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	process, err := startCommand(context.Background(), executable, []string{"0.2"}, filepath.Join(t.TempDir(), "process.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = process.command.Process.Kill(); <-process.done })
	helper := exec.Command(executable, "30")
	helper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: process.command.Process.Pid}
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = helper.Process.Kill(); _ = helper.Wait() })
	<-process.done
	if process.err != nil {
		t.Fatalf("initializer leader did not exit successfully: %v", process.err)
	}
	cleanup, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := process.stop(cleanup); err == nil {
		t.Fatal("cleanup accepted surviving group member")
	}
	if err := helper.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("cleanup signaled group after leader ownership was lost: %v", err)
	}
	initCleanup, finishInitCleanup := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer finishInitCleanup()
	receipt := filepath.Join(t.TempDir(), "authority-init-cleanup.json")
	if err := completeInitialization(initCleanup, process, receipt); err == nil {
		t.Fatal("initializer accepted surviving helper")
	}
	raw, err := os.ReadFile(receipt)
	var recorded map[string]bool
	if err != nil || json.Unmarshal(raw, &recorded) != nil || recorded["ownedProcessReaped"] {
		t.Fatalf("initializer cleanup not recorded as unknown: %s %v", raw, err)
	}
}

func TestCapacityIncludesDuplicateBootFiles(t *testing.T) {
	sizes := make(map[string]int64)
	for index, role := range artifactNames[:7] {
		sizes[role] = int64(index + 1)
	}
	const required = (12 << 30) + 28 + 14
	for _, available := range []uint64{required - 1, required, required + 1} {
		record, err := checkCapacity(sizes, available)
		if (err != nil) != (available < required) || record.RequiredBytes != required || record.StagedBytes != 28 || record.DuplicateBytes != 14 {
			t.Fatalf("available=%d record=%+v error=%v", available, record, err)
		}
	}
	sizes["kernel"] = -1
	if _, err := checkCapacity(sizes, ^uint64(0)); err == nil {
		t.Fatal("negative artifact size accepted")
	}
	for role := range sizes {
		sizes[role] = 1 << 62
	}
	if _, err := checkCapacity(sizes, ^uint64(0)); err == nil {
		t.Fatal("overflow accepted")
	}
}

func TestSyntheticConfigUsesDedicatedKeysAndDisk(t *testing.T) {
	config, signer, err := syntheticConfig(strings.Repeat("a", 64), "test-vm")
	if err != nil {
		t.Fatal(err)
	}
	if config.Disk != "/dev/disk/by-id/virtio-test-vm" || config.ProofPublicKey == config.ManagementPublicKeys[0] || signer == nil {
		t.Fatal("invalid isolated identity")
	}
	if config.Network.Bindings[0].IPv6.Mode != "Enabled" || config.Network.Bindings[0].IPv6.LinkLocal != "Disabled" {
		t.Fatal("fixture must admit local IPv6 multicast without claiming IPv6 connectivity")
	}
	if len(config.Network.Bindings[0].Addresses) != 1 || config.Network.Bindings[0].Addresses[0] != "10.0.2.15/24" || len(config.Network.Bindings[0].Routes) != 0 {
		t.Fatal("compiled fixture inferred unexpected addresses or routes")
	}
	if _, err := config.Canonical(); err != nil {
		t.Fatal(err)
	}
}

func TestOwnedCommandConcurrentStop(t *testing.T) {
	executable, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	process, err := startCommand(ctx, executable, []string{"30"}, filepath.Join(t.TempDir(), "process.log"))
	if err != nil {
		t.Fatal(err)
	}
	cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	var callers sync.WaitGroup
	for attempt := 0; attempt < 8; attempt++ {
		callers.Add(1)
		go func() {
			defer callers.Done()
			if err := process.stop(cleanup); err != nil {
				t.Error(err)
			}
		}()
	}
	cancel()
	callers.Wait()
	select {
	case <-process.done:
	default:
		t.Fatal("concurrent cleanup did not reap")
	}
}

func TestDiskBootHasNoPrivateOrPXEDelivery(t *testing.T) {
	config := fixture(t)
	plan, err := BuildPlan(config)
	if err != nil {
		t.Fatal(err)
	}
	backend := &qemuBackend{options: ExecuteOptions{NetcatExecutable: "/usr/bin/nc"}, publicPort: 18080, privatePort: 18443, sshPort: 12222}
	install := strings.Join(backend.arguments(plan, plan.Phases[0]), " ")
	if !strings.Contains(install, "restrict=on") || !strings.Contains(install, "readonly=on,media=cdrom") || !strings.Contains(install, "-S -qmp") {
		t.Fatal("install not isolated")
	}
	runtime := strings.Join(backend.arguments(plan, plan.Phases[1]), " ")
	for _, forbidden := range []string{"guestfwd", "tftp=", "bootfile=", "media=cdrom", config.Artifacts["privateOptical"].Path} {
		if strings.Contains(runtime, forbidden) {
			t.Fatalf("runtime retained %s", forbidden)
		}
	}
	if !strings.Contains(runtime, "romfile=") || !strings.Contains(runtime, "order=c,strict=on") || !strings.Contains(runtime, "hostfwd=tcp:127.0.0.1:12222-10.0.2.15:22") {
		t.Fatal("disk-only or loopback forwarding missing")
	}
}

func TestQMPNegotiationPrecedesResumeAndCapturesGuestEvent(t *testing.T) {
	directory, err := os.MkdirTemp("", "aq-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(directory)
	path := filepath.Join(directory, "qmp")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	finish := make(chan struct{})
	defer close(finish)
	commands := make(chan string, 2)
	go func() {
		connection, err := listener.Accept()
		if err != nil {
			return
		}
		defer connection.Close()
		connection.Write([]byte("{\"QMP\":{}}\n"))
		scanner := bufio.NewScanner(connection)
		if !scanner.Scan() {
			return
		}
		commands <- string(scanner.Bytes())
		connection.Write([]byte("{\"return\":{},\"id\":\"capabilities\"}\n"))
		if !scanner.Scan() {
			return
		}
		commands <- string(scanner.Bytes())
		connection.Write([]byte("{\"event\":\"SHUTDOWN\",\"data\":{\"guest\":true,\"reason\":\"guest-shutdown\"}}\n"))
		<-finish
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	session, err := connectQMP(ctx, path, &ownedCommand{done: make(chan struct{})}, filepath.Join(directory, "events"))
	if err != nil {
		t.Fatal(err)
	}
	defer session.connection.Close()
	for _, expected := range []string{"qmp_capabilities", "cont"} {
		select {
		case command := <-commands:
			if !strings.Contains(command, expected) {
				t.Fatalf("expected %s", expected)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	select {
	case event := <-session.events:
		if event != PowerGuestShutdown {
			t.Fatal(event)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestStagingRechecksBytes(t *testing.T) {
	directory := t.TempDir()
	source := filepath.Join(directory, "source")
	if err := os.WriteFile(source, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := copyArtifact(Artifact{Path: source, SHA256: strings.Repeat("a", 64)}, filepath.Join(directory, "copy")); err == nil {
		t.Fatal("staging accepted changed bytes")
	}
}

func TestForwardedProofPinsHostAndNonce(t *testing.T) {
	for _, scenario := range []string{"valid", "replayed-nonce", "wrong-host"} {
		t.Run(scenario, func(t *testing.T) {
			config, signer, err := syntheticConfig(strings.Repeat("a", 64), "test-vm")
			if err != nil {
				t.Fatal(err)
			}
			_, private, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			host, err := ssh.NewSignerFromKey(private)
			if err != nil {
				t.Fatal(err)
			}
			canonical, _ := config.Canonical()
			expected := v2.Expected{OperationUID: "synthetic-test", Fence: "1", InstallationIncarnation: config.InstallationIncarnation, ImageDigest: config.ImageDigest, ConfigDigest: v2.Hash(canonical), Disk: config.Disk, BootPermanentMAC: config.BootPermanentMAC, Firmware: config.Firmware}
			receipt := v2.Receipt{Schema: "fleet-installer-receipt/v3", InstallationIncarnation: config.InstallationIncarnation, ImageDigest: config.ImageDigest, ConfigDigest: expected.ConfigDigest, HostPublicKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(host.PublicKey()))), RootUUID: "12345678-1234-1234-1234-123456789abc", Disk: config.Disk, BootPermanentMAC: config.BootPermanentMAC, Firmware: config.Firmware, Installation: "flushed-unmounted", NextPowerAction: "Off"}
			raw, _ := json.Marshal(receipt)
			accepted := v2.Accepted{Expected: expected, Receipt: receipt, RawReceipt: raw, ReceiptSHA256: v2.Hash(raw)}
			nonce := strings.Repeat("a", 64)
			proof := v2.Proof{Schema: "fleet-runtime-proof/v3", Nonce: nonce, InstallationIncarnation: config.InstallationIncarnation, ImageDigest: config.ImageDigest, ConfigDigest: expected.ConfigDigest, BootID: "12345678-1234-1234-1234-123456789def", InstalledDisk: config.Disk, EvidenceProfile: config.EvidenceProfile, OSID: "debian", OSVersionID: "12", Architecture: "x86_64", Firmware: "uefi", NetworkQualified: false, LocalConnectionAddress: "10.0.2.15"}
			proof.Root.Source = "/dev/vda3"
			proof.Root.UUID = receipt.RootUUID
			proof.Root.FSType = "ext4"
			proof.Root.Options = "rw,relatime"
			if scenario == "replayed-nonce" {
				proof.Nonce = strings.Repeat("b", 64)
			}
			if scenario == "wrong-host" {
				_, key, _ := ed25519.GenerateKey(rand.Reader)
				host, _ = ssh.NewSignerFromKey(key)
			}
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			done := make(chan struct{})
			go func() {
				defer close(done)
				connection, err := listener.Accept()
				if err != nil {
					return
				}
				defer connection.Close()
				connection.SetDeadline(time.Now().Add(3 * time.Second))
				serverConfig := &ssh.ServerConfig{PublicKeyCallback: func(metadata ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
					if string(key.Marshal()) != string(signer.PublicKey().Marshal()) {
						return nil, os.ErrPermission
					}
					return nil, nil
				}}
				serverConfig.AddHostKey(host)
				server, channels, requests, err := ssh.NewServerConn(connection, serverConfig)
				if err != nil {
					return
				}
				defer server.Close()
				go ssh.DiscardRequests(requests)
				channelRequest, ok := <-channels
				if !ok {
					return
				}
				channel, requests, err := channelRequest.Accept()
				if err != nil {
					return
				}
				defer channel.Close()
				for request := range requests {
					if request.Type != "exec" {
						request.Reply(false, nil)
						continue
					}
					var payload struct{ Command string }
					if ssh.Unmarshal(request.Payload, &payload) != nil || payload.Command != "fleet-runtime-proof-v3 "+nonce {
						request.Reply(false, nil)
						return
					}
					request.Reply(true, nil)
					json.NewEncoder(channel).Encode(proof)
					channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
					return
				}
			}()
			_, err = verifyForwardedProof(context.Background(), accepted, config, signer, listener.Addr().String(), nonce)
			if (scenario == "valid") != (err == nil) {
				t.Fatalf("unexpected verification result: %v", err)
			}
			<-done
		})
	}
}
