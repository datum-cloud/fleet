package acceptancevm

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.datum.net/fleet/internal/guestinstall"
	"go.datum.net/fleet/internal/hostnetwork"
	"go.datum.net/fleet/internal/networkd"
	v2 "go.datum.net/fleet/internal/runtimeproofv2"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

type ExecuteOptions struct {
	Directory        string
	Artifacts        map[string]Artifact
	ServerExecutable string
	QEMUExecutable   string
	NetcatExecutable string
	Timeout          time.Duration
}

func writeEvidence(path string, value any) error {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(append(raw, '\n'))
	return errors.Join(writeErr, file.Sync(), file.Close())
}

func copyArtifact(source Artifact, destination string) (Artifact, error) {
	input, err := os.Open(source.Path)
	if err != nil {
		return Artifact{}, err
	}
	defer input.Close()
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return Artifact{}, err
	}
	hash := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(output, hash), input)
	err = errors.Join(copyErr, output.Sync(), output.Close())
	if err != nil || hex.EncodeToString(hash.Sum(nil)) != source.SHA256 {
		return Artifact{}, errors.New("staged artifact digest mismatch")
	}
	return Artifact{Path: destination, SHA256: source.SHA256}, nil
}

type syntheticSigner struct {
	ssh.Signer
	management ssh.Signer
}

func syntheticConfig(rootfs, serial string) (v2.Config, *syntheticSigner, error) {
	var config v2.Config
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return config, nil, err
	}
	proof, err := ssh.NewSignerFromKey(private)
	if err != nil {
		return config, nil, err
	}
	_, managementPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return config, nil, err
	}
	management, err := ssh.NewSignerFromKey(managementPrivate)
	if err != nil {
		return config, nil, err
	}
	identity := func(name string) hostnetwork.Identity {
		return hostnetwork.Identity{Authority: "https://synthetic.invalid", Project: "disposable", Namespace: "preflight", Name: name, UID: serial + "-" + name, Revision: "1"}
	}
	device, network, allocation := identity("device"), identity("network"), identity("allocation")
	retained, err := hostnetwork.Compile(hostnetwork.Input{
		Device: device, Site: "synthetic", BootInterface: "port0", AllocationBootInterface: "port0",
		Ports: []hostnetwork.Port{{Name: "port0", PermanentMAC: "52:54:00:12:34:56"}},
		Network: hostnetwork.DeviceNetwork{
			SchemaVersion: "v1",
			PhysicalLinks: []hostnetwork.PhysicalLink{{Name: "uplink0", InventoryInterface: "port0", MTU: 1500}},
			Bindings: []hostnetwork.Binding{{Name: "private", Scope: "ProviderHost", Link: hostnetwork.LinkRef{Kind: "Physical", Name: "uplink0"}, Network: &hostnetwork.BindingNetwork{
				PhysicalNetworkRef: hostnetwork.Ref{Name: network.Name}, IPv4: &hostnetwork.AddressPolicy{Mode: "Static"},
				IPv6: &hostnetwork.IPv6Policy{Mode: "Enabled", RouterAdvertisements: "Ignore", LinkLocal: "Disabled", Addresses: []hostnetwork.AddressPolicy{}},
			}}},
		},
		Networks:         []hostnetwork.PhysicalNetwork{{Identity: network, SiteRef: hostnetwork.Ref{Name: "synthetic"}, IPv4: &hostnetwork.Family{Subnet: "10.0.2.0/24", IPAM: hostnetwork.IPAM{ClassName: "synthetic-v4"}}}},
		ExpectedNetworks: []hostnetwork.Identity{network},
		Assignments:      []hostnetwork.Assignment{{Binding: "private", Family: "IPv4", Claim: identity("claim"), Allocation: allocation, BoundAllocationUID: allocation.UID, Phase: "Bound", Ready: true, Address: "10.0.2.15", NetworkUID: network.UID, ClassName: "synthetic-v4", OwnerUID: device.UID, GrantRef: "synthetic-only"}},
	})
	if err != nil {
		return config, nil, err
	}
	resolved := retained.Configuration
	files, err := networkd.Digests(resolved)
	if err != nil {
		return config, nil, err
	}
	networkRaw, err := v2.Canonical(resolved)
	if err != nil {
		return config, nil, err
	}
	config = v2.Config{Schema: v2.ConfigSchema, EvidenceProfile: v2.EvidenceProfile, InstallationIncarnation: "synthetic-" + serial, ImageDigest: "sha256:" + rootfs, Disk: "/dev/disk/by-id/virtio-" + serial, Firmware: "uefi", BootPermanentMAC: "52:54:00:12:34:56", NetworkDigest: v2.Hash(networkRaw), Network: resolved, RendererVersion: v2.RendererVersion, RenderedFiles: files, ManagementPublicKeys: []string{strings.TrimSpace(string(ssh.MarshalAuthorizedKey(management.PublicKey())))}, ProofPublicKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(proof.PublicKey())))}
	_, err = config.Canonical()
	return config, &syntheticSigner{Signer: proof, management: management}, err
}

func unusedPort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := listener.Addr().(*net.TCPAddr).Port
	return port, listener.Close()
}

type capacityEvidence struct {
	AvailableBytes uint64 `json:"availableBytes"`
	DiskBytes      uint64 `json:"diskBytes"`
	StagedBytes    uint64 `json:"stagedBytes"`
	DuplicateBytes uint64 `json:"duplicateBytes"`
	ReserveBytes   uint64 `json:"reserveBytes"`
	RequiredBytes  uint64 `json:"requiredBytes"`
}

func checkCapacity(sizes map[string]int64, available uint64) (capacityEvidence, error) {
	evidence := capacityEvidence{AvailableBytes: available, DiskBytes: 8 << 30, ReserveBytes: 4 << 30}
	for _, role := range artifactNames[:7] {
		size, found := sizes[role]
		if !found || size < 0 || uint64(size) > ^uint64(0)-evidence.StagedBytes {
			return evidence, errors.New("invalid artifact capacity accounting")
		}
		evidence.StagedBytes += uint64(size)
	}
	for _, role := range []string{"firmwareVariables", "pxeLoader", "kernel", "initrd"} {
		evidence.DuplicateBytes += uint64(sizes[role])
	}
	for _, size := range []uint64{evidence.DiskBytes, evidence.StagedBytes, evidence.DuplicateBytes, evidence.ReserveBytes} {
		if size > ^uint64(0)-evidence.RequiredBytes {
			return evidence, errors.New("artifact capacity accounting overflow")
		}
		evidence.RequiredBytes += size
	}
	if available < evidence.RequiredBytes {
		return evidence, errors.New("insufficient free space for disposable disk, staged artifacts, duplicate boot files and 4 GiB reserve")
	}
	return evidence, nil
}

func completeInitialization(ctx context.Context, process *ownedCommand, receiptPath string) error {
	stopErr := process.stop(ctx)
	recordErr := writeEvidence(receiptPath, map[string]bool{"ownedProcessReaped": stopErr == nil})
	if stopErr != nil || recordErr != nil {
		return errors.Join(stopErr, recordErr)
	}
	if process.err != nil {
		return errors.New("synthetic authority initialization failed")
	}
	return nil
}

func Execute(ctx context.Context, options ExecuteOptions) (evidence Evidence, resultErr error) {
	evidence = Evidence{Schema: "fleet-acceptance-evidence/v3", Outcome: "unknown"}
	if !safePath(options.Directory) || options.Timeout < time.Second || options.Timeout > time.Hour || len(options.Artifacts) != 7 {
		return evidence, errors.New("fresh safe directory, seven pinned public artifacts and bounded timeout required")
	}
	for _, executable := range []string{options.ServerExecutable, options.QEMUExecutable, options.NetcatExecutable} {
		if !safePath(executable) || strings.ContainsAny(executable, " \t'\"\\`$;&|<>(){}[]*?!") {
			return evidence, errors.New("safe absolute executable paths required")
		}
		info, err := os.Stat(executable)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
			return evidence, errors.New("executable unavailable")
		}
	}
	sizes := make(map[string]int64)
	for _, role := range artifactNames[:7] {
		artifact := options.Artifacts[role]
		if err := verifyArtifact(role, artifact, ""); err != nil {
			return evidence, err
		}
		info, err := os.Stat(artifact.Path)
		if err != nil {
			return evidence, err
		}
		sizes[role] = info.Size()
	}
	parent := filepath.Dir(options.Directory)
	resolved, err := filepath.EvalSymlinks(parent)
	if err != nil || parent != resolved {
		return evidence, errors.New("symlink-free output parent required")
	}
	var capacity unix.Statfs_t
	if err := unix.Statfs(parent, &capacity); err != nil {
		return evidence, errors.New("capacity check failed")
	}
	available := uint64(capacity.Bavail) * uint64(capacity.Bsize)
	capacityRecord, err := checkCapacity(sizes, available)
	if err != nil {
		return evidence, err
	}
	if err := os.Mkdir(options.Directory, 0700); err != nil {
		return evidence, errors.New("fresh output directory creation failed")
	}
	defer func() {
		err := writeEvidence(filepath.Join(options.Directory, "result.json"), struct {
			Schema   string   `json:"schema"`
			Evidence Evidence `json:"evidence"`
			Failure  string   `json:"failure,omitempty"`
		}{"fleet-acceptance-result/v3", evidence, failureText(resultErr)})
		resultErr = errors.Join(resultErr, err)
	}()
	if err := writeEvidence(filepath.Join(options.Directory, "capacity.json"), capacityRecord); err != nil {
		return evidence, err
	}
	ctx, cancel := context.WithTimeout(ctx, options.Timeout)
	defer cancel()
	staged := map[string]Artifact{}
	for _, role := range artifactNames[:7] {
		artifact, err := copyArtifact(options.Artifacts[role], filepath.Join(options.Directory, role))
		if err != nil {
			return evidence, err
		}
		staged[role] = artifact
	}
	nonce, err := v2.NewNonce()
	if err != nil {
		return evidence, err
	}
	serial := "fleet-" + nonce[:12]
	config, signer, err := syntheticConfig(staged["rootfs"].SHA256, serial)
	if err != nil {
		return evidence, err
	}
	configPath := filepath.Join(options.Directory, "config.json")
	if err := writeEvidence(configPath, config); err != nil {
		return evidence, err
	}
	operation := "synthetic-vm-" + nonce[:16]
	port, err := unusedPort()
	if err != nil {
		return evidence, err
	}
	state := filepath.Join(options.Directory, "authority")
	origin := fmt.Sprintf("https://10.0.2.100:%d", port)
	initialize, err := startCommand(ctx, options.ServerExecutable, []string{"init", "--state", state, "--config", configPath, "--rootfs", staged["rootfs"].Path, "--operation", operation, "--fence", "1", "--origin", origin, "--ttl", "1h"}, filepath.Join(options.Directory, "authority-init.log"))
	if err != nil {
		return evidence, err
	}
	<-initialize.done
	initCleanup, finishInitCleanup := context.WithTimeout(context.Background(), 5*time.Second)
	err = completeInitialization(initCleanup, initialize, filepath.Join(options.Directory, "authority-init-cleanup.json"))
	finishInitCleanup()
	if err != nil {
		return evidence, err
	}
	server, err := startCommand(ctx, options.ServerExecutable, []string{"serve", "--state", state, "--listen", fmt.Sprintf("127.0.0.1:%d", port)}, filepath.Join(options.Directory, "authority-serve.log"))
	if err != nil {
		return evidence, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		stopErr := server.stop(cleanup)
		recordErr := writeEvidence(filepath.Join(options.Directory, "authority-cleanup.json"), map[string]bool{"ownedProcessReaped": stopErr == nil})
		if err := errors.Join(stopErr, recordErr); err != nil {
			evidence.CleanupComplete = false
			resultErr = errors.Join(resultErr, err)
		}
	}()
	raw, err := os.ReadFile(filepath.Join(state, "document.json"))
	if err != nil {
		return evidence, err
	}
	var document guestinstall.Document
	if guestinstall.Decode(raw, &document) != nil || document.Schema != "fleet-runtime-install/v3" || config.Validate(document.Expected) != nil || document.Expected.OperationUID != operation || document.Expected.Fence != "1" || document.EnrollmentURL != origin+"/runtime-enroll-v3/"+strings.TrimPrefix(v2.Hash([]byte(operation)), "sha256:")[:16] {
		return evidence, errors.New("synthetic authority identity mismatch")
	}
	key := strings.TrimPrefix(v2.Hash([]byte(operation)), "sha256:")[:16]
	medium, err := os.ReadFile(filepath.Join(state, "medium.bin"))
	if err != nil {
		return evidence, err
	}
	staged["privateOptical"] = Artifact{Path: filepath.Join(state, "medium.bin"), SHA256: strings.TrimPrefix(v2.Hash(medium), "sha256:")}
	manifest := Config{OperationKey: key, ProofNonce: nonce, OutputDirectory: filepath.Join(options.Directory, "vm"), DiskBytes: 8 << 30, DiskSerial: serial, TimeoutSeconds: int(options.Timeout / time.Second), Topology: "usernet-smoke", Artifacts: staged}
	if err := writeEvidence(filepath.Join(options.Directory, "manifest.json"), manifest); err != nil {
		return evidence, err
	}
	store, err := v2.NewFileStore(filepath.Join(state, "receipts"))
	if err != nil {
		return evidence, err
	}
	backend := &qemuBackend{options: options, config: config, signer: signer, expected: document.Expected, store: store, privatePort: port, server: server}
	defer func() {
		if backend.http != nil {
			closeErr := backend.http.Close()
			recordErr := writeEvidence(filepath.Join(options.Directory, "http-cleanup.json"), map[string]bool{"publicListenerClosed": closeErr == nil})
			if err := errors.Join(closeErr, recordErr); err != nil {
				evidence.CleanupComplete = false
				resultErr = errors.Join(resultErr, err)
			}
		}
	}()
	return Run(ctx, manifest, backend)
}

func failureText(err error) string {
	if err != nil {
		return "disposable preflight incomplete; inspect private phase evidence"
	}
	return ""
}

type qemuBackend struct {
	options     ExecuteOptions
	config      v2.Config
	signer      *syntheticSigner
	expected    v2.Expected
	store       *v2.FileStore
	privatePort int
	server      *ownedCommand
	http        *http.Server
	publicPort  int
	sshPort     int
	accepted    v2.Accepted
}

func (backend *qemuBackend) Start(ctx context.Context, plan Plan, phase Phase) (Process, error) {
	if phase.Name != "install" && phase.Name != "disk-boot" {
		return nil, errors.New("unsupported phase")
	}
	directory := plan.Config.OutputDirectory
	if phase.Name == "install" {
		if _, err := PrepareOutput(directory, plan.Config.DiskBytes); err != nil {
			return nil, err
		}
		if _, err := copyArtifact(plan.Config.Artifacts["firmwareVariables"], plan.VariablesPath); err != nil {
			return nil, err
		}
		public := filepath.Join(directory, "pxe")
		if err := os.Mkdir(public, 0700); err != nil {
			return nil, err
		}
		for name, role := range map[string]string{"bootx64.efi": "pxeLoader", "vmlinuz": "kernel", "initrd": "initrd"} {
			if _, err := copyArtifact(plan.Config.Artifacts[role], filepath.Join(public, name)); err != nil {
				return nil, err
			}
		}
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		backend.publicPort = listener.Addr().(*net.TCPAddr).Port
		backend.http = &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.Method != http.MethodGet || request.URL.Path != "/filesystem.squashfs" || request.URL.RawPath != "" || request.URL.RawQuery != "" {
				http.NotFound(writer, request)
				return
			}
			http.ServeFile(writer, request, plan.Config.Artifacts["liveFilesystem"].Path)
		})}
		go backend.http.Serve(listener)
		grub := fmt.Sprintf("set timeout=0\nset default=0\nmenuentry 'Disposable Go v3 installer' {\nlinux (tftp,10.0.2.2)/vmlinuz boot=live components noeject nopersistence console=ttyS0,115200n8 live-config.noautologin ip=dhcp fetch=http://10.0.2.100:%d/filesystem.squashfs\ninitrd (tftp,10.0.2.2)/initrd\n}\n", backend.publicPort)
		if err := os.WriteFile(filepath.Join(public, "grub.cfg"), []byte(grub), 0600); err != nil {
			return nil, err
		}
	}
	port, err := unusedPort()
	if err != nil {
		return nil, err
	}
	backend.sshPort = port
	args := backend.arguments(plan, phase)
	if err := writeEvidence(filepath.Join(directory, phase.Name+"-command.json"), args); err != nil {
		return nil, err
	}
	command, err := startCommand(ctx, backend.options.QEMUExecutable, args, filepath.Join(directory, phase.Name+"-qemu.log"))
	if err != nil {
		return nil, err
	}
	process := &qemuProcess{backend: backend, plan: plan, phase: phase, command: command}
	qmp, err := connectQMP(ctx, filepath.Join(directory, phase.Name+".qmp"), command, filepath.Join(directory, phase.Name+"-qmp.jsonl"))
	process.qmp = qmp
	return process, err
}

func (backend *qemuBackend) arguments(plan Plan, phase Phase) []string {
	directory := plan.Config.OutputDirectory
	args := []string{"-accel", "tcg", "-machine", "q35", "-m", "4096", "-smp", "2", "-nodefaults", "-display", "none", "-monitor", "none", "-no-reboot", "-no-shutdown", "-S", "-qmp", "unix:" + filepath.Join(directory, phase.Name+".qmp") + ",server=on,wait=off",
		"-drive", "if=pflash,format=raw,readonly=on,file=" + plan.Config.Artifacts["firmwareCode"].Path,
		"-drive", "if=pflash,format=raw,file=" + plan.VariablesPath,
		"-drive", "if=none,id=target,format=raw,file=" + plan.DiskPath,
		"-device", "virtio-blk-pci,drive=target,serial=" + plan.Config.DiskSerial + ",bootindex=2",
		"-serial", "file:" + filepath.Join(directory, phase.Name+"-console.log")}
	network := "user,id=proof,restrict=on,ipv6=off,dhcpstart=10.0.2.15"
	device := "virtio-net-pci,netdev=proof,mac=52:54:00:12:34:56"
	if phase.Name == "install" {
		network += fmt.Sprintf(",tftp=%s,bootfile=bootx64.efi,guestfwd=tcp:10.0.2.100:%d-cmd:%s 127.0.0.1 %d,guestfwd=tcp:10.0.2.100:%d-cmd:%s 127.0.0.1 %d", filepath.Join(directory, "pxe"), backend.publicPort, backend.options.NetcatExecutable, backend.publicPort, backend.privatePort, backend.options.NetcatExecutable, backend.privatePort)
		device += ",bootindex=1"
		args = append(args, "-drive", "if=none,id=private,format=raw,readonly=on,media=cdrom,file="+plan.Config.Artifacts["privateOptical"].Path, "-device", "ide-cd,drive=private", "-boot", "order=n,strict=on")
	} else {
		network += fmt.Sprintf(",hostfwd=tcp:127.0.0.1:%d-10.0.2.15:22", backend.sshPort)
		device += ",romfile="
		args = append(args, "-boot", "order=c,strict=on")
	}
	return append(args, "-netdev", network, "-device", device)
}

type qemuProcess struct {
	backend *qemuBackend
	plan    Plan
	phase   Phase
	command *ownedCommand
	qmp     *qmpSession
}

func (process *qemuProcess) Observe(ctx context.Context) (observation Observation, resultErr error) {
	observation = Observation{OperationKey: process.plan.Config.OperationKey, DiskSerial: process.plan.Config.DiskSerial, RootfsSHA256: process.plan.Config.Artifacts["rootfs"].SHA256}
	defer func() {
		resultErr = errors.Join(resultErr, writeEvidence(filepath.Join(process.plan.Config.OutputDirectory, process.phase.Name+"-observation.json"), observation))
	}()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return observation, ctx.Err()
		case <-process.backend.server.done:
			return observation, errors.New("private authority stopped")
		case <-process.command.done:
			observation.ProcessExit = true
			return observation, errors.New("QEMU stopped without complete observation")
		case event := <-process.qmp.events:
			if event == PowerGuestReset {
				observation.GuestReset = true
				return observation, errors.New("guest reset refused")
			}
			if event == PowerHostShutdown {
				return observation, errors.New("host shutdown is not guest evidence")
			}
			if event == PowerGuestShutdown {
				observation.GuestPoweroff = true
			}
		case <-process.qmp.done:
			return observation, errors.New("QMP observation stream ended")
		case <-ticker.C:
			if err := process.qmp.failure(); err != nil {
				return observation, err
			}
			if process.phase.Name == "install" {
				accepted, err := process.backend.store.Load(ctx, process.backend.expected.OperationUID)
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil || accepted.Expected != process.backend.expected {
					return observation, errors.New("durable receipt identity mismatch")
				}
				process.backend.accepted = accepted
				observation.BootstrapAccepted = true
				observation.InstallerReportedCompletion = accepted.Receipt.Installation == v2.InstallationFlushedUnmounted
				observation.EnrollmentRecorded = true
				if observation.GuestPoweroff {
					return observation, nil
				}
			} else {
				if observation.GuestPoweroff {
					return observation, errors.New("runtime powered off before proof")
				}
				proof, err := verifyForwardedProof(ctx, process.backend.accepted, process.backend.config, process.backend.signer, fmt.Sprintf("127.0.0.1:%d", process.backend.sshPort), process.plan.Config.ProofNonce)
				if err != nil {
					if errors.Is(err, errProofUnavailable) {
						continue
					}
					diagnosticErr := collectDiagnostics(ctx, process.backend.accepted, process.backend.config, process.backend.signer.management, fmt.Sprintf("127.0.0.1:%d", process.backend.sshPort), process.plan.Config.OutputDirectory)
					reason := "proof-validation-rejected"
					if err.Error() == "proof command failed" {
						reason = "guest-proof-command-failed"
					}
					if err.Error() == "proof session unavailable" {
						reason = "authenticated-session-unavailable"
					}
					recordErr := writeEvidence(filepath.Join(process.plan.Config.OutputDirectory, "runtime-rejection.json"), map[string]any{"reason": reason, "diagnosticsCollected": diagnosticErr == nil})
					if recordErr != nil {
						return observation, recordErr
					}
					return observation, errors.New("authenticated runtime proof rejected; challenge is not reused")
				}
				if err := writeEvidence(filepath.Join(process.plan.Config.OutputDirectory, "runtime-proof.json"), proof); err != nil {
					return observation, err
				}
				observation.ProofNonce = proof.Nonce
				observation.RuntimeProofVerified = true
				observation.InstalledDiskBootVerified = true
				if err := verifyManagementAccess(ctx, process.backend.accepted, process.backend.config, process.backend.signer.management, fmt.Sprintf("127.0.0.1:%d", process.backend.sshPort)); err != nil {
					return observation, errors.New("separate management access challenge failed")
				}
				observation.ManagementAccessVerified = true
				return observation, nil
			}
		}
	}
}

func (process *qemuProcess) Stop(ctx context.Context) error {
	err := process.command.stop(ctx)
	if process.qmp != nil {
		process.qmp.connection.Close()
		select {
		case <-process.qmp.done:
		case <-ctx.Done():
			err = errors.Join(err, ctx.Err())
		}
	}
	return errors.Join(err, writeEvidence(filepath.Join(process.plan.Config.OutputDirectory, process.phase.Name+"-cleanup.json"), map[string]bool{"ownedProcessReapedAndQMPClosed": err == nil}))
}
