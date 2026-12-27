// Command e2e proves a burn-in end to end without a site worker. It starts
// fleet-boot-https with a built burn-in image, opens a burn-in window through
// the worker's EvidenceClient, fetches the window's loader URL, next script,
// kernel and initrd as firmware and iPXE do, boots what it fetched under
// QEMU with disks attached, and fails unless the endpoint sees started, then
// running, then one passed verdict that VerifyBurnIn accepts, the VM powers
// itself off, and every disk still has its digest.
//
// The endpoint keeps its windows in a Kubernetes API, so this command starts
// one for it: a control plane with no nodes, from the binaries
// KUBEBUILDER_ASSETS names, holding the window kind and one namespace.
//
// It does not run firmware or iPXE: QEMU starts the fetched kernel directly
// with the command line the next script gives, plus a serial console. The VM
// reaches the endpoint through QEMU's user network, so the endpoint sees the
// VM and this command from the same loopback address and the source pin
// tells nothing apart here. hack/burnin/e2e-qemu builds the inputs and runs
// this.
package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"go.datum.net/fleet/internal/envteststart"
	"go.datum.net/fleet/internal/httpsboot"
)

const (
	bootAddress = "192.168.77.1"
	bootMAC     = "52:54:00:be:ef:01"
	systemUUID  = "5f1c6b9a-3d2e-4a7b-9c8d-0e1f2a3b4c5d"
	device      = "lab/burnin-e2e"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "FAIL:", err)
		os.Exit(1)
	}
}

func sum(data []byte) string { digest := sha256.Sum256(data); return hex.EncodeToString(digest[:]) }

func fileSum(path string) (string, error) {
	data, err := os.ReadFile(path)
	return sum(data), err
}

// leaf signs a serving certificate for the boot address under the root.
func leaf(rootPEM, keyPEM []byte, dir string) (certFile, keyFile string, err error) {
	root, err := httpsboot.Root(rootPEM)
	if err != nil {
		return "", "", err
	}
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return "", "", errors.New("the root key is not PEM")
	}
	var signer crypto.Signer
	if key, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		signer, _ = key.(crypto.Signer)
	} else if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		signer = key
	} else if key, err := x509.ParseECPrivateKey(block.Bytes); err == nil {
		signer = key
	}
	if signer == nil {
		return "", "", errors.New("the root key does not parse")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	now := time.Now()
	template := &x509.Certificate{SerialNumber: big.NewInt(now.UnixNano()), Subject: pkix.Name{CommonName: "burn-in e2e endpoint"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IPAddresses: []net.IP{net.ParseIP(bootAddress)}}
	der, err := x509.CreateCertificate(rand.Reader, template, root, &key.PublicKey, signer)
	if err != nil {
		return "", "", err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", "", err
	}
	certFile, keyFile = filepath.Join(dir, "endpoint.crt"), filepath.Join(dir, "endpoint.key")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		return "", "", err
	}
	return certFile, keyFile, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600)
}

// image writes a directory holding a kernel, an initrd and their SHA256SUMS,
// and returns the digest of the SHA256SUMS.
func image(dir, initrd string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	kernel, body := []byte("not a kernel: the e2e boots no installer\n"), []byte("not an initrd\n")
	sums := sum(body) + "  " + initrd + "\n" + sum(kernel) + "  vmlinuz\n"
	for name, data := range map[string][]byte{"vmlinuz": kernel, initrd: body, "SHA256SUMS": []byte(sums)} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			return "", err
		}
	}
	return "sha256:" + sum([]byte(sums)), nil
}

func freePort() (string, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer listener.Close()
	return listener.Addr().String(), nil
}

const windowsNamespace = "fleet-boot-windows"

// windowStore starts an API server that holds the window kind and the
// namespace the endpoint keeps its windows in, and returns a kubeconfig file
// that reaches it and what stops it.
func windowStore(crd, work string) (kubeconfig string, stop func(), err error) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		return "", nil, errors.New("KUBEBUILDER_ASSETS is required: the endpoint keeps its windows in a Kubernetes API, and this run starts one")
	}
	environment := &envtest.Environment{CRDInstallOptions: envtest.CRDInstallOptions{Paths: []string{crd}, ErrorIfPathMissing: true}}
	config, err := envteststart.Start(environment)
	if err != nil {
		return "", nil, err
	}
	stop = func() { _ = environment.Stop() }
	clients, err := kubernetes.NewForConfig(config)
	if err == nil {
		_, err = clients.CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: windowsNamespace}}, metav1.CreateOptions{})
	}
	var admin *envtest.AuthenticatedUser
	if err == nil {
		admin, err = environment.AddUser(envtest.User{Name: "system:serviceaccount:fleet-boot-https:fleet-boot-https", Groups: []string{"system:masters"}}, nil)
	}
	var data []byte
	if err == nil {
		data, err = admin.KubeConfig()
	}
	kubeconfig = filepath.Join(work, "kubeconfig")
	if err == nil {
		err = os.WriteFile(kubeconfig, data, 0o600)
	}
	if err != nil {
		stop()
		return "", nil, err
	}
	return kubeconfig, stop, nil
}

func run() error {
	burnInDir := flag.String("burnin-dir", "", "the built burn-in image: vmlinuz, burnin.cpio.gz and SHA256SUMS")
	rootFile := flag.String("root", "", "the boot root baked into that image")
	rootKeyFile := flag.String("root-key", "", "the root's key, to sign the endpoint's certificate")
	endpointBinary := flag.String("endpoint", "", "a fleet-boot-https binary for this host")
	crd := flag.String("window-crd", "config/components/boot-windows/crd.yaml", "the packaged window kind")
	work := flag.String("work", "", "an empty directory for this run's files")
	seconds := flag.Int("duration", httpsboot.MinBurnInSeconds, "the workload's duration in seconds")
	qemu := flag.String("qemu", "qemu-system-x86_64", "the QEMU binary")
	accel := flag.String("accel", "tcg", "the QEMU accelerator")
	memory := flag.Int("memory", 768, "the VM's memory in MiB")
	cpus := flag.Int("cpus", 2, "the VM's CPUs")
	flag.Parse()
	for name, value := range map[string]string{"-burnin-dir": *burnInDir, "-root": *rootFile, "-root-key": *rootKeyFile, "-endpoint": *endpointBinary, "-work": *work} {
		if value == "" {
			return errors.New(name + " is required")
		}
	}
	// The endpoint takes absolute image directories.
	for _, dir := range []*string{burnInDir, work} {
		absolute, err := filepath.Abs(*dir)
		if err != nil {
			return err
		}
		*dir = absolute
	}
	if err := os.MkdirAll(*work, 0o700); err != nil {
		return err
	}
	rootPEM, err := os.ReadFile(*rootFile)
	if err != nil {
		return err
	}
	rootKey, err := os.ReadFile(*rootKeyFile)
	if err != nil {
		return err
	}
	certFile, keyFile, err := leaf(rootPEM, rootKey, *work)
	if err != nil {
		return err
	}
	sums, err := os.ReadFile(filepath.Join(*burnInDir, httpsboot.BurnInSumsFile))
	if err != nil {
		return err
	}
	burnInDigest := "sha256:" + sum(sums)
	installerDigest, err := image(filepath.Join(*work, "installer"), httpsboot.InstallerInitrdFile)
	if err != nil {
		return err
	}
	loader := []byte("not a loader: the e2e runs no firmware\n")
	token, err := httpsboot.NewSecret()
	if err != nil {
		return err
	}
	files := map[string][]byte{"ipxe.efi": loader, "evidence.token": []byte(token)}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(*work, name), data, 0o600); err != nil {
			return err
		}
	}
	bootListen, err := freePort()
	if err != nil {
		return err
	}
	evidenceListen, err := freePort()
	if err != nil {
		return err
	}

	kubeconfig, stopStore, err := windowStore(*crd, *work)
	if err != nil {
		return fmt.Errorf("start the endpoint's window store: %w", err)
	}
	defer stopStore()
	endpointLog, err := os.Create(filepath.Join(*work, "endpoint.log"))
	if err != nil {
		return err
	}
	defer endpointLog.Close()
	health := filepath.Join(*work, "health")
	endpoint := exec.Command(*endpointBinary, "-loader", filepath.Join(*work, "ipxe.efi"), "-loader-digest", "sha256:"+sum(loader), "-root", *rootFile, "-boot-address", bootAddress,
		"-tls-cert", certFile, "-tls-key", keyFile, "-listen", bootListen, "-evidence-listen", evidenceListen, "-evidence-token-file", filepath.Join(*work, "evidence.token"), "-health-file", health,
		"-installer-dir", filepath.Join(*work, "installer"), "-installer-digest", installerDigest, "-burnin-dir", *burnInDir, "-burnin-digest", burnInDigest, "-windows-namespace", windowsNamespace)
	endpoint.Env = append(os.Environ(), "KUBECONFIG="+kubeconfig)
	endpoint.Stdout, endpoint.Stderr = endpointLog, endpointLog
	if err := endpoint.Start(); err != nil {
		return err
	}
	defer func() {
		endpoint.Process.Kill()
		endpoint.Wait()
	}()
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		// Ready as the Deployment's probe reads it, so with its windows loaded.
		if exec.Command(*endpointBinary, "probe", "-health-file", health).Run() == nil {
			break
		}
		if time.Now().After(deadline) {
			return errors.New("the endpoint did not become ready; see endpoint.log")
		}
	}
	fmt.Printf("endpoint: serving burn-in image %s on %s\n", burnInDigest, bootListen)

	ctx := context.Background()
	worker, err := httpsboot.NewEvidenceClient("https://"+evidenceListen, netip.MustParseAddr(bootAddress), rootPEM, filepath.Join(*work, "evidence.token"), 10*time.Second)
	if err != nil {
		return err
	}
	suffix, err := httpsboot.NewSecret()
	if err != nil {
		return err
	}
	reportToken, err := httpsboot.NewSecret()
	if err != nil {
		return err
	}
	operation := "burnin-e2e." + suffix[:12]
	key := httpsboot.WindowKey(operation)
	now := time.Now()
	request := httpsboot.OpenRequest{Device: device, Operation: operation, Fence: 1, MACs: []string{bootMAC}, Kind: httpsboot.WindowKindBurnIn, LoaderDigest: "sha256:" + sum(loader), ImageDigest: burnInDigest,
		FetchExpires: now.Add(httpsboot.InstallFetchWindow), ReportExpires: now.Add(httpsboot.MaxReportWindow),
		BurnIn: &httpsboot.BurnInConfig{Version: httpsboot.BurnInConfigVersion, Operation: key, SystemUUID: systemUUID, DurationSeconds: *seconds,
			Report: httpsboot.ReportConfig{URL: httpsboot.ReportURL(netip.MustParseAddr(bootAddress), key), Token: reportToken}, TrustPEM: string(rootPEM)}}
	opened, err := worker.OpenWindow(ctx, key, request)
	if err != nil {
		return fmt.Errorf("open the burn-in window: %w", err)
	}
	defer worker.CloseWindow(ctx, key)
	fmt.Printf("worker: opened burn-in window %s for %d seconds\n", key, *seconds)

	roots, err := httpsboot.RootPool(rootPEM)
	if err != nil {
		return err
	}
	firmware := &http.Client{Timeout: 5 * time.Minute, Transport: &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: bootAddress},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, bootListen)
		}}}
	get := func(target string) ([]byte, error) {
		response, err := firmware.Get(target)
		if err != nil {
			return nil, err
		}
		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("GET %s: %s %v", strings.ReplaceAll(target, opened.BootSecret, "<boot secret>"), response.Status, err)
		}
		return data, nil
	}
	if _, err := get("https://" + bootAddress + httpsboot.NextPath(bootMAC)); err == nil {
		return errors.New("the endpoint answered the MAC before the boot secret pinned the window")
	}
	bootURL := httpsboot.BootURL{Addr: netip.MustParseAddr(bootAddress)}
	if served, err := get(bootURL.WindowURL(opened.BootSecret)); err != nil || !bytes.Equal(served, loader) {
		return fmt.Errorf("the window's loader URL: %v", err)
	}
	script, err := get("https://" + bootAddress + httpsboot.NextPath(bootMAC))
	if err != nil {
		return err
	}
	// Each fetch is written out several times, for the retries; the first
	// attempt at each names the file.
	kernel := regexp.MustCompile(`(?m)\A#!ipxe\nkernel --timeout \d+ (\S+) (.+) && goto kernel_loaded \|\|$`).FindSubmatch(script)
	initrd := regexp.MustCompile(`(?m)^:kernel_loaded\ninitrd --timeout \d+ (\S+) && goto initrd_loaded \|\|$`).FindSubmatch(script)
	if kernel == nil || initrd == nil || !bytes.HasSuffix(script, []byte("\n:initrd_loaded\nboot\n")) {
		return errors.New("the next script does not chain a kernel and an initrd")
	}
	kernelURL, cmdline, initrdURL := string(kernel[1]), string(kernel[2]), string(initrd[1])
	if !strings.HasSuffix(initrdURL, "/"+httpsboot.WindowBurnInInitrd) || !strings.Contains(cmdline, httpsboot.CmdlineConfig+"=") || !strings.Contains(cmdline, httpsboot.CmdlineMAC+"="+bootMAC) {
		return errors.New("the next script does not chain the burn-in initrd with fleet.config and fleet.mac")
	}
	fetched := map[string]string{}
	for name, target := range map[string]string{httpsboot.BurnInKernelFile: kernelURL, httpsboot.BurnInInitrdFile: initrdURL} {
		data, err := get(target)
		if err != nil {
			return err
		}
		if !strings.Contains(string(sums), sum(data)+"  "+name+"\n") {
			return fmt.Errorf("the endpoint served a %s that SHA256SUMS does not list", name)
		}
		fetched[name] = filepath.Join(*work, name)
		if err := os.WriteFile(fetched[name], data, 0o600); err != nil {
			return err
		}
	}
	fmt.Println("boot: pinned the window by its loader URL, then fetched the next script, the kernel and the initrd it chains")

	disks := map[string]string{"nvme": "", "virtio-blk": "", "sata": ""}
	for name := range disks {
		content := make([]byte, 32<<20)
		if _, err := rand.Read(content); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(*work, name+".img"), content, 0o600); err != nil {
			return err
		}
		disks[name] = sum(content)
	}
	console := filepath.Join(*work, "console.log")
	vm := exec.Command(*qemu, "-machine", "q35", "-accel", *accel, "-cpu", "max", "-smp", fmt.Sprint(*cpus), "-m", fmt.Sprint(*memory), "-display", "none", "-monitor", "none", "-no-reboot",
		"-serial", "file:"+console, "-uuid", systemUUID, "-kernel", fetched[httpsboot.BurnInKernelFile], "-initrd", fetched[httpsboot.BurnInInitrdFile], "-append", cmdline+" console=ttyS0",
		"-netdev", "user,id=boot,restrict=on,net=192.168.77.0/24,host=192.168.77.2,dns=192.168.77.3,dhcpstart=192.168.77.15,guestfwd=tcp:"+bootAddress+":443-cmd:nc "+strings.Replace(bootListen, ":", " ", 1),
		"-device", "virtio-net-pci,netdev=boot,mac="+bootMAC,
		"-drive", "if=none,id=nvme,format=raw,file="+filepath.Join(*work, "nvme.img"), "-device", "nvme,drive=nvme,serial=E2ENVME0001",
		"-drive", "if=none,id=vblk,format=raw,file="+filepath.Join(*work, "virtio-blk.img"), "-device", "virtio-blk-pci,drive=vblk",
		"-drive", "if=none,id=sata,format=raw,file="+filepath.Join(*work, "sata.img"), "-device", "ide-hd,drive=sata")
	var vmErrors bytes.Buffer
	vm.Stderr = &vmErrors
	booted := time.Now()
	if err := vm.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- vm.Wait() }()
	defer vm.Process.Kill()

	limit := time.After(time.Duration(*seconds)*time.Second + 20*time.Minute)
	var seen []string
	var status httpsboot.WindowStatus
	observe := func() error {
		var found bool
		if status, found, err = worker.Window(ctx, key); err != nil || !found || status.BurnIn == nil {
			return fmt.Errorf("read the window: found %v: %v", found, err)
		}
		state := status.BurnIn.State
		if status.BurnIn.Report != nil {
			state = "report " + status.BurnIn.Report.Result
		}
		if state != "" && (len(seen) == 0 || seen[len(seen)-1] != state) {
			seen = append(seen, state)
			fmt.Printf("endpoint: %s, %.0fs after the VM started\n", state, time.Since(booted).Seconds())
		}
		return nil
	}
	for running := true; running; {
		select {
		case err := <-exited:
			if err != nil {
				return fmt.Errorf("QEMU: %v: %s", err, vmErrors.String())
			}
			running = false
		case <-limit:
			return errors.New("the VM did not power off; see console.log")
		case <-time.After(time.Second):
		}
		if err := observe(); err != nil {
			return err
		}
	}
	poweredOff := time.Since(booted)
	if len(seen) > 0 && seen[0] == httpsboot.InstallerStarted {
		seen = seen[1:]
	}
	if want := []string{httpsboot.BurnInRunning, "report " + httpsboot.BurnInPassed}; strings.Join(seen, ",") != strings.Join(want, ",") {
		return fmt.Errorf("the endpoint saw %v, want %v", seen, want)
	}
	events, err := os.ReadFile(filepath.Join(*work, "endpoint.log"))
	if err != nil {
		return err
	}
	if !strings.Contains(string(events), `"event":"burnin-status","state":"started"`) {
		return errors.New("the endpoint logged no started status")
	}
	verdict, err := status.VerifyBurnIn(httpsboot.BurnInExpectation{SystemUUID: systemUUID, Duration: request.BurnIn.Duration(), MinCPUs: *cpus, MinTestedBytes: int64(*memory) << 20 / 8})
	if err != nil {
		return err
	}
	burnIn := status.BurnIn
	switch {
	case verdict.Result != httpsboot.BurnInPassed || verdict.CPUs != *cpus:
		return fmt.Errorf("the verdict: %+v", verdict)
	case status.BootSecretSHA256 != opened.BootSecretSHA256 || status.Rejected != 0:
		return fmt.Errorf("the window: %+v", status)
	case burnIn.ReportReceivedAt.Sub(*burnIn.LastStatusAt) > httpsboot.BurnInHeartbeatInterval+30*time.Second:
		return fmt.Errorf("the last status came %s before the verdict", burnIn.ReportReceivedAt.Sub(*burnIn.LastStatusAt))
	}
	for name, before := range disks {
		after, err := fileSum(filepath.Join(*work, name+".img"))
		if err != nil || after != before {
			return fmt.Errorf("the %s disk changed: %v", name, err)
		}
	}
	log, err := os.ReadFile(console)
	if err != nil || !bytes.Contains(log, []byte("fleet-burnin: the kernel lists no block device")) {
		return errors.New("the console does not show that the image saw no disk")
	}
	fmt.Printf("verdict: %s on %d CPUs, %d bytes, %d passes, from %s\n", verdict.Result, verdict.CPUs, verdict.TestedBytes, verdict.Passes, burnIn.From)
	fmt.Printf("endpoint clock: running at %s, verdict %s later, for a %s workload\n", burnIn.RunStartedAt.Format(time.RFC3339), burnIn.ReportReceivedAt.Sub(*burnIn.RunStartedAt).Round(time.Second), request.BurnIn.Duration())
	fmt.Printf("boot_to_running_seconds=%.0f\n", burnIn.RunStartedAt.Sub(booted).Seconds())
	fmt.Printf("powered_off_seconds=%.0f\n", poweredOff.Seconds())
	fmt.Println("OK: started, running, one passed verdict, the VM powered itself off, and the NVMe, virtio-blk and SATA disks are unchanged")
	return nil
}
