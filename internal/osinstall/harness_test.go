package osinstall

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/httpsboot/protocoltest"
)

const (
	endpointIP   = "192.0.2.10"
	imageHost    = "images.example"
	otherMirror  = "mirror-b.example"
	testUUID     = "0e1d2c3b-4a59-4687-9a8b-7c6d5e4f3021"
	targetSerial = "S5XXNA0R123456"
	otherSerial  = "S5XXNA0R999999"
	bootMAC      = "aa:bb:cc:dd:ee:01"
	operation    = "0123456789abcdef"
	diskBytes    = 64 << 20
	espGUID      = "cba67272-74cd-46bc-83db-d77e2c14c29f"
	rootGUID     = "9dfddfe7-cafb-436d-ab33-e461373f95dd"
	diskGUID     = "cfb43971-f74f-4e84-9012-d2534cefcc8d"
	rootFSUUID   = "10c28254-a130-4226-88ed-48af09feda79"
	espSerial    = "9FD7-B211"
	espNumber    = 15
	rootNumber   = 1
)

var capability = strings.Repeat("c", 64)

// pki is a throwaway CA and a server certificate it signed.
type pki struct {
	rootPEM []byte
	pool    *x509.CertPool
	leaf    tls.Certificate
}

func newPKI(t *testing.T, ips []net.IP, names []string) pki {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	caTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test root"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTemplate := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "test leaf"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		IPAddresses: ips, DNSNames: names, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, ca, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return pki{
		rootPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		pool:    pool,
		leaf:    tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey},
	}
}

func startTLS(t *testing.T, handler http.Handler, cert tls.Certificate) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

// buildImage is a small GPT disk image laid out like Debian's generic
// image: root ext4 as partition 1, BIOS boot as 14, the FAT16 ESP as 15.
func buildImage(t *testing.T) []byte {
	t.Helper()
	const sectors = 16384
	image := make([]byte, sectors*sectorBytes)
	for i := 34 * sectorBytes; i < len(image); i++ {
		image[i] = byte(0xa5 ^ i/sectorBytes)
	}
	image[510], image[511] = 0x55, 0xaa
	entries := make([]byte, 128*128)
	entry := func(n int, kind, unique string, first, last uint64) {
		e := entries[(n-1)*128 : n*128]
		copy(e[0:16], guidBytes(t, kind))
		copy(e[16:32], guidBytes(t, unique))
		binary.LittleEndian.PutUint64(e[32:40], first)
		binary.LittleEndian.PutUint64(e[40:48], last)
	}
	entry(rootNumber, typeRootX86_64, rootGUID, 4096, sectors-34)
	entry(14, "21686148-6449-6e6f-744e-656564454649", "5343a807-728a-4b2c-a473-b28ecc7612a6", 34, 2047)
	entry(espNumber, typeESP, espGUID, 2048, 4095)
	copy(image[2*sectorBytes:], entries)
	header := image[sectorBytes : 2*sectorBytes]
	copy(header[0:8], "EFI PART")
	binary.LittleEndian.PutUint32(header[8:12], 0x00010000)
	binary.LittleEndian.PutUint32(header[12:16], 92)
	binary.LittleEndian.PutUint64(header[24:32], 1)
	binary.LittleEndian.PutUint64(header[32:40], sectors-1)
	binary.LittleEndian.PutUint64(header[40:48], 34)
	binary.LittleEndian.PutUint64(header[48:56], sectors-34)
	copy(header[56:72], guidBytes(t, diskGUID))
	binary.LittleEndian.PutUint64(header[72:80], 2)
	binary.LittleEndian.PutUint32(header[80:84], 128)
	binary.LittleEndian.PutUint32(header[84:88], 128)
	binary.LittleEndian.PutUint32(header[88:92], crc32.ChecksumIEEE(entries))
	binary.LittleEndian.PutUint32(header[16:20], crc32.ChecksumIEEE(header[:92]))
	esp := image[2048*sectorBytes:]
	copy(esp[0x36:0x3e], "FAT16   ")
	binary.LittleEndian.PutUint32(esp[0x27:0x2b], 0x9fd7b211)
	esp[510], esp[511] = 0x55, 0xaa
	super := image[4096*sectorBytes+1024:]
	binary.LittleEndian.PutUint16(super[0x38:0x3a], 0xef53)
	uuid, _ := hex.DecodeString(strings.ReplaceAll(rootFSUUID, "-", ""))
	copy(super[0x68:0x78], uuid)
	return image
}

func guidBytes(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(s, "-", ""))
	if err != nil || len(b) != 16 {
		t.Fatalf("bad GUID %s", s)
	}
	return []byte{b[3], b[2], b[1], b[0], b[5], b[4], b[7], b[6], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15]}
}

func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// memTarget is a disk in memory.
type memTarget struct {
	mu         sync.Mutex
	data       []byte
	writes     int
	synced     bool
	flushed    bool
	reread     bool
	closed     bool
	tamperAt   int
	dev        string
	size       int64
	writeErr   error
	onReread   func()
	onWrite    func(offset int64)
	onRead     func(offset int64)
	dropWrites bool
}

// writeCount is how many writes the disk took so far.
func (m *memTarget) writeCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.writes
}

func (m *memTarget) ReadAt(p []byte, off int64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.onRead != nil {
		m.onRead(off)
	}
	if off >= int64(len(m.data)) {
		return 0, io.EOF
	}
	n := copy(p, m.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (m *memTarget) WriteAt(p []byte, off int64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.writes++
	if m.onWrite != nil {
		m.onWrite(off)
	}
	if m.writeErr != nil {
		return 0, m.writeErr
	}
	if m.dropWrites {
		return len(p), nil
	}
	n := copy(m.data[off:], p)
	if m.tamperAt > 0 && off <= int64(m.tamperAt) && int64(m.tamperAt) < off+int64(n) {
		m.data[m.tamperAt] ^= 0xff
	}
	return n, nil
}

func (m *memTarget) Size() (int64, error) {
	if m.size != 0 {
		return m.size, nil
	}
	return int64(len(m.data)), nil
}
func (m *memTarget) Device() (string, error) { return m.dev, nil }
func (m *memTarget) Sync() error             { m.synced = true; return nil }
func (m *memTarget) FlushBuffers() error     { m.flushed = true; return nil }
func (m *memTarget) RereadPartitions() error {
	m.reread = true
	if m.onReread != nil {
		m.onReread()
	}
	return nil
}
func (m *memTarget) Close() error { m.closed = true; return nil }

type fakeHost struct {
	// mu serializes the host's calls, which a release wipe's disks make
	// at once.
	mu sync.Mutex
	// drives answers NVMe Identify by controller device number. A
	// controller it does not name is one healthy drive: namespace
	// management, no unallocated capacity, and namespace 1 alone.
	drives     map[string]*fakeDrive
	identified []string
	admin      []string
	beforeOpen func(path string)
	nodes      []string
	opened     []string
	targets    map[string]*memTarget
	target     *memTarget
	openErr    error
	poweroff   int
	synced     int
}

func (h *fakeHost) OpenTarget(path string) (Target, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.opened = append(h.opened, path)
	if h.beforeOpen != nil {
		h.beforeOpen(path)
	}
	if h.openErr != nil {
		return nil, h.openErr
	}
	if target, ok := h.targets[path]; ok {
		return target, nil
	}
	if number, ok := strings.CutPrefix(path, "/dev/block/"); ok {
		for _, target := range h.targets {
			if target.dev == number {
				return target, nil
			}
		}
		return nil, fmt.Errorf("no block device %s", number)
	}
	return h.target, nil
}
func (h *fakeHost) BlockNode(dev string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nodes = append(h.nodes, dev)
	return "/dev/block/" + dev, nil
}

// fakeDrive is what one NVMe controller answers to admin commands.
type fakeDrive struct {
	management         bool
	total, unallocated uint64
	active, allocated  []uint32
	err                error

	// noBlockErase clears BES in SANICAP, and dlfeat is DLFEAT.
	noBlockErase bool
	dlfeat       byte
	// log is the Sanitize Status log. A sanitize runs for runFor reads
	// of it, then ends failed when failSanitize is set, and otherwise
	// done with target filled with the value dlfeat names, unless
	// keepData is set.
	log          sanitizeStatus
	runFor       int
	failSanitize bool
	keepData     bool
	sanitizeErr  error
	sanitized    int
	target       *memTarget
	// afterErase, when set, changes the target once the sanitize filled
	// it, given what it held before.
	afterErase func(before, after []byte)
}

func healthyDrive() *fakeDrive {
	return &fakeDrive{management: true, total: 1 << 40, active: []uint32{1}, allocated: []uint32{1}, dlfeat: 1, runFor: 2}
}

func (d *fakeDrive) page(cns uint8) []byte {
	page := make([]byte, identifyPageBytes)
	list := func(ids []uint32) {
		for i, id := range ids {
			binary.LittleEndian.PutUint32(page[4*i:], id)
		}
	}
	switch cns {
	case IdentifyController:
		if d.management {
			binary.LittleEndian.PutUint16(page[256:], oacsNamespaceManagement)
		}
		binary.LittleEndian.PutUint64(page[280:], d.total)
		binary.LittleEndian.PutUint64(page[296:], d.unallocated)
		if !d.noBlockErase {
			binary.LittleEndian.PutUint32(page[328:], sanicapBlockErase)
		}
	case IdentifyNamespace:
		page[33] = d.dlfeat
	case IdentifyActiveNamespaces:
		list(d.active)
	case IdentifyAllocatedNamespaces:
		list(d.allocated)
	}
	return page
}

func (d *fakeDrive) readLog() []byte {
	if d.log.State == sanitizeRunning {
		if d.runFor--; d.runFor <= 0 {
			d.log.State, d.log.Progress = sanitizeDone, 0
			if d.failSanitize {
				d.log.State = sanitizeFailed
			} else if d.target != nil && !d.keepData {
				value, _ := erasedValue(d.page(IdentifyNamespace))
				d.target.mu.Lock()
				before := slices.Clone(d.target.data)
				for i := range d.target.data {
					d.target.data[i] = value
				}
				if d.afterErase != nil {
					d.afterErase(before, d.target.data)
				}
				d.target.mu.Unlock()
			}
		} else {
			d.log.Progress += 0x4000
		}
	}
	page := make([]byte, sanitizeLogBytes)
	binary.LittleEndian.PutUint16(page[0:], d.log.Progress)
	binary.LittleEndian.PutUint16(page[2:], uint16(d.log.State))
	binary.LittleEndian.PutUint32(page[4:], uint32(d.log.Action))
	return page
}

// drive is the controller's fake, a healthy drive until a test sets one.
func (h *fakeHost) drive(dev string) *fakeDrive {
	if h.drives == nil {
		h.drives = map[string]*fakeDrive{}
	}
	drive, ok := h.drives[dev]
	if !ok {
		drive = healthyDrive()
		h.drives[dev] = drive
	}
	return drive
}

func (h *fakeHost) NVMeAdmin(dev string, command AdminCommand) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	drive := h.drive(dev)
	switch command.Opcode {
	case nvmeOpcodeIdentify:
		h.identified = append(h.identified, fmt.Sprintf("%s/%02x", dev, command.CDW10))
		if drive.err != nil {
			return nil, drive.err
		}
		return drive.page(uint8(command.CDW10)), nil
	case nvmeOpcodeGetLogPage:
		if command.CDW10&0xFF != logSanitizeStatus || command.DataLen != sanitizeLogBytes {
			return nil, &NVMeStatusError{Status: 0x2}
		}
		return drive.readLog(), nil
	case nvmeOpcodeSanitize:
		h.admin = append(h.admin, fmt.Sprintf("%s/sanitize/%x", dev, command.CDW10))
		switch {
		case drive.sanitizeErr != nil:
			return nil, drive.sanitizeErr
		case drive.log.State == sanitizeRunning:
			return nil, &NVMeStatusError{Status: 0x1D}
		}
		drive.sanitized++
		drive.log = sanitizeStatus{State: sanitizeRunning, Action: uint8(command.CDW10 & sanitizeActionMask)}
		return nil, nil
	}
	return nil, &NVMeStatusError{Status: 0x1}
}

func (h *fakeHost) Sync() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.synced++
}

func (h *fakeHost) PowerOff() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.poweroff++
	return nil
}

// fakeRunner answers the commands the installer runs and records them.
type fakeRunner struct {
	sys        fstest.MapFS
	calls      [][]string
	lsblk      map[string]string
	lsblkFunc  func(path string) (string, bool)
	blkid      string
	probe      map[string]probeAnswer
	wipefs     map[string]string
	efi        efiFake
	failOn     string
	fail       func(call []string) bool
	efiCreate  string
	efiEntry   string
	efiOrder   string
	efiDisks   string
	efiCapture string
	// efiOld are entries present before the install, by number, as
	// efibootmgr -v prints them after the number. efiOldNext is a BootNext
	// naming one of them, and efiKeep the numbers a delete leaves.
	efiOld      map[string]string
	efiOldNext  string
	efiKeep     map[string]bool
	keepOnErase map[string]string
}

// probeAnswer is what blkid -p prints for one device and its exit code.
type probeAnswer struct {
	out    string
	code   int
	stderr string
}

type efiFake struct {
	created bool
	next    bool
}

func (r *fakeRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, append([]string{name}, args...))
	if (r.failOn != "" && name == r.failOn) || (r.fail != nil && r.fail(append([]string{name}, args...))) {
		return nil, &ExitError{Name: name, Code: 1}
	}
	if len(args) > 0 && (name == "wipefs" || name == "blkid") {
		args = append(slices.Clone(args[:len(args)-1]), r.kernelName(args[len(args)-1]))
	}
	switch name {
	case "lsblk":
		out, ok := r.lsblk[args[len(args)-1]]
		if r.lsblkFunc != nil {
			out, ok = r.lsblkFunc(args[len(args)-1])
		}
		if !ok {
			return nil, &ExitError{Name: name, Code: 32}
		}
		return []byte(out), nil
	case "wipefs":
		dev := args[len(args)-1]
		if args[0] == "--all" {
			return []byte(r.erase(dev)), nil
		}
		return []byte(r.wipefs[dev]), nil
	case "blkid":
		if args[0] == "-p" {
			answer, ok := r.probe[args[len(args)-1]]
			if !ok {
				answer.code = 2
			}
			if answer.code != 0 {
				return []byte(answer.out), &ExitError{Name: name, Code: answer.code, Stderr: answer.stderr}
			}
			return []byte(answer.out), nil
		}
		if r.blkid == "" {
			return nil, &ExitError{Name: name, Code: 2}
		}
		return []byte(r.blkid), nil
	case "efibootmgr":
		if len(args) > 0 && args[0] == "--create" {
			r.efi.created = true
			r.efiCreate = strings.Join(args, " ")
		}
		if len(args) == 3 && args[0] == "--bootnum" && args[2] == "--delete-bootnum" && !r.efiKeep[args[1]] {
			if _, old := r.efiOld[args[1]]; old {
				delete(r.efiOld, args[1])
			} else if args[1] == "0004" {
				r.efi.created = false
			}
		}
		if len(args) == 1 && args[0] == "--delete-bootnext" {
			r.efi.next = false
			r.efiOldNext = ""
		}
		if len(args) > 0 && args[0] == "--bootnext" {
			if args[1] != "0004" {
				return nil, &ExitError{Name: name, Code: 1}
			}
			r.efi.next = true
		}
		return []byte(r.efiOutput()), nil
	case "mount", "umount", "sgdisk":
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected command %s", name)
}

type devLinks struct{ fstest.MapFS }

func (d devLinks) resolve(name string) string {
	rest, ok := strings.CutPrefix(name, "sys/dev/block/")
	if !ok {
		return name
	}
	number, below, _ := strings.Cut(rest, "/")
	for file, data := range d.MapFS {
		parts := strings.Split(file, "/")
		if len(parts) == 4 && parts[0] == "sys" && parts[1] == "block" && parts[3] == "dev" && strings.TrimSpace(string(data.Data)) == number {
			return path.Join("sys/block", parts[2], below)
		}
	}
	return name
}

func (d devLinks) Open(name string) (fs.File, error)      { return d.MapFS.Open(d.resolve(name)) }
func (d devLinks) ReadLink(name string) (string, error)   { return d.MapFS.ReadLink(d.resolve(name)) }
func (d devLinks) Lstat(name string) (fs.FileInfo, error) { return d.MapFS.Lstat(d.resolve(name)) }
func (d devLinks) Stat(name string) (fs.FileInfo, error)  { return d.MapFS.Stat(d.resolve(name)) }
func (d devLinks) ReadFile(name string) ([]byte, error)   { return d.MapFS.ReadFile(d.resolve(name)) }
func (d devLinks) ReadDir(name string) ([]fs.DirEntry, error) {
	return d.MapFS.ReadDir(d.resolve(name))
}

func (r *fakeRunner) kernelName(node string) string {
	number, ok := strings.CutPrefix(node, "/dev/block/")
	if !ok {
		return node
	}
	for name, file := range r.sys {
		if strings.HasPrefix(name, "sys/block/") && path.Base(name) == "dev" && strings.TrimSpace(string(file.Data)) == number {
			return "/dev/" + path.Base(path.Dir(name))
		}
	}
	return "/dev/missing-" + number
}

func (r *fakeRunner) efiOutput() string {
	if r.efiCapture != "" {
		return r.efiCapture
	}
	var b strings.Builder
	b.WriteString("BootCurrent: 0001\nTimeout: 1 seconds\n")
	if r.efi.next {
		b.WriteString("BootNext: 0004\n")
	} else if r.efiOldNext != "" {
		b.WriteString("BootNext: " + r.efiOldNext + "\n")
	}
	old := slices.Sorted(maps.Keys(r.efiOld))
	switch {
	case len(r.efiOld) > 0:
		order := old
		if r.efi.created {
			order = append([]string{"0004"}, order...)
		}
		b.WriteString("BootOrder: " + strings.Join(append(order, "0001", "0000"), ",") + "\n")
	case r.efi.created:
		b.WriteString("BootOrder: 0004,0001,0000\n")
	case r.efiOrder != "":
		b.WriteString("BootOrder: " + r.efiOrder + "\n")
	default:
		b.WriteString("BootOrder: 0001,0000\n")
	}
	b.WriteString("Boot0000* UiApp\tFvVol(7cb8bdc9-f8eb-4f34-aaea-3ee4af6516a1)/FvFile(462caa21-7614-4503-836e-8ab6f4662331)\n")
	b.WriteString("Boot0001* UEFI HTTPv4 (MAC:AABBCCDDEE01)\tPciRoot(0x0)/Pci(0x1,0x0)/MAC(aabbccddee01,1)/IPv4(0.0.0.0,0,DHCP,0.0.0.0,0.0.0.0,0.0.0.0)/Uri()\n")
	b.WriteString(r.efiDisks)
	for _, number := range old {
		fmt.Fprintf(&b, "Boot%s* %s\n", number, r.efiOld[number])
	}
	if r.efi.created && r.efiEntry != "" {
		b.WriteString(r.efiEntry)
	} else if r.efi.created {
		fmt.Fprintf(&b, "Boot0004* %s\tHD(%d,GPT,%s,0x800,0x800)/File(\\EFI\\debian\\shimx64.efi)\n", BootLabel, espNumber, espGUID)
	}
	return b.String()
}

// writeCommands are the commands that change a disk, NVRAM or the
// machine's power.
var writeCommands = map[string]bool{"wipefs --all": true, "sgdisk": true, "dd": true, "efibootmgr --create": true, "efibootmgr --bootnext": true, "efibootmgr --bootnum": true, "efibootmgr --delete-bootnext": true, "poweroff": true}

func (r *fakeRunner) erase(dev string) string {
	var out strings.Builder
	for _, kind := range strings.Fields(r.wipefs[dev]) {
		fmt.Fprintf(&out, "%s: 8 bytes were erased at offset 0x00000200 (%s): 45 46 49 20 50 41 52 54\n", dev, kind)
	}
	if r.keepOnErase[dev] == "" {
		delete(r.wipefs, dev)
		delete(r.probe, dev)
	} else {
		r.wipefs[dev] = r.keepOnErase[dev]
	}
	var kept []string
	for _, record := range strings.Split(r.blkid, "\n\n") {
		if !strings.HasPrefix(strings.TrimSpace(record), "DEVNAME="+dev+"\n") && strings.TrimSpace(record) != "" {
			kept = append(kept, strings.Trim(record, "\n"))
		}
	}
	r.blkid = strings.Join(kept, "\n\n")
	if r.blkid != "" {
		r.blkid += "\n"
	}
	return out.String()
}

func (r *fakeRunner) wrote() []string {
	var out []string
	for _, call := range r.calls {
		key := call[0]
		if key == "wipefs" && len(call) > 1 && call[1] == "--all" {
			key += " --all"
		}
		if key == "efibootmgr" && len(call) > 1 {
			key += " " + call[1]
		}
		if writeCommands[key] {
			out = append(out, strings.Join(call, " "))
		}
		if call[0] == "mount" && !(len(call) > 2 && call[2] == "tmpfs") {
			out = append(out, strings.Join(call, " "))
		}
	}
	return out
}

// controllerDev is the fake character device number of the controller of
// namespace name, such as 238:nvme0 for nvme0n1.
func controllerDev(name string) string {
	controller, _, _ := strings.Cut(name[len("nvme"):], "n")
	return "238:nvme" + controller
}

func lsblkJSON(path string, children ...string) string {
	childJSON := ""
	if len(children) > 0 {
		childJSON = `,"children":[` + strings.Join(children, ",") + `]`
	}
	return `{"blockdevices":[{"path":"` + path + `","type":"disk","mountpoints":[null]` + childJSON + `}]}`
}

func nvme(fsys fstest.MapFS, name, serial string, sectors int64, logical int) {
	dir := "sys/block/" + name
	fsys[dir+"/device/serial"] = &fstest.MapFile{Data: []byte(serial + "        \n")}
	fsys[dir+"/size"] = &fstest.MapFile{Data: []byte(strconv.FormatInt(sectors, 10) + "\n")}
	fsys[dir+"/queue/logical_block_size"] = &fstest.MapFile{Data: []byte(strconv.Itoa(logical) + "\n")}
	fsys[dir+"/ro"] = &fstest.MapFile{Data: []byte("0\n")}
	fsys[dir+"/dev"] = &fstest.MapFile{Data: []byte("259:" + name + "\n")}
	fsys[dir+"/nsid"] = &fstest.MapFile{Data: []byte("1\n")}
	fsys[dir+"/device/dev"] = &fstest.MapFile{Data: []byte(controllerDev(name) + "\n")}
	fsys["dev/"+name] = &fstest.MapFile{}
}

// fixture is one install against fakes: an endpoint, an image mirror, a
// server with two NVMe disks, and the commands the installer runs.
type fixture struct {
	windowImage   []byte
	windowGets    int
	imageGzip     bool
	runErr        string
	statusAnswers []int
	window        *windowModel
	erase         func(w http.ResponseWriter, body []byte)
	hangWritten   bool
	hungPosts     atomic.Int32
	t             *testing.T
	endpoint      pki
	mirror        pki
	image         []byte
	config        httpsboot.InstallConfig
	rawConfig     []byte
	onConfig      func()
	sys           fstest.MapFS
	runner        *fakeRunner
	host          *fakeHost
	target        string
	esp           string
	stage         string
	statuses      []httpsboot.InstallerStatus
	configGets    int
	// cutConfigs is how many more config answers are cut part way.
	cutConfigs int
	// refusedConfigs is how many more config fetches are answered 503, as
	// an endpoint process that does not hold the window's installer does.
	refusedConfigs int
	// requests is every request the endpoint was sent, as a protocol line.
	requests      []string
	imageGets     int
	imageLength   string
	mirrorHandler http.Handler
	mu            sync.Mutex
	dial          DialFunc
	log           bytes.Buffer
	resolvConf    string
	leaseLost     string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, image: buildImage(t)}
	f.endpoint = newPKI(t, []net.IP{net.ParseIP(endpointIP)}, nil)
	f.mirror = newPKI(t, nil, []string{imageHost, otherMirror})
	f.config = httpsboot.InstallConfig{
		Version:    httpsboot.InstallConfigVersion,
		Operation:  operation,
		SystemUUID: testUUID,
		TargetDisk: httpsboot.TargetDiskConfig{Serial: targetSerial, MinBytes: 16 << 20},
		Image:      httpsboot.ImageConfig{URL: "https://" + imageHost + "/images/debian.raw", Digest: digestOf(f.image)},
		Status:     &httpsboot.StatusConfig{URL: "https://" + endpointIP + httpsboot.WindowPath(capability, httpsboot.WindowStatusFile)},
		Report:     httpsboot.ReportConfig{URL: "https://" + endpointIP + httpsboot.ReportPath(operation), Token: strings.Repeat("ab", 32)},
		TrustPEM:   string(f.endpoint.rootPEM),
	}
	if err := f.config.Validate(); err != nil {
		t.Fatalf("fixture config does not validate: %v", err)
	}
	endpointServer := startTLS(t, http.HandlerFunc(f.serveEndpoint), f.endpoint.leaf)
	mirrorServer := startTLS(t, http.HandlerFunc(f.serveImage), f.mirror.leaf)
	routes := map[string]string{
		endpointIP + ":443":  endpointServer.Listener.Addr().String(),
		imageHost + ":443":   mirrorServer.Listener.Addr().String(),
		otherMirror + ":443": mirrorServer.Listener.Addr().String(),
	}
	f.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		local, ok := routes[address]
		if !ok {
			return nil, fmt.Errorf("no route to %s", address)
		}
		return (&net.Dialer{}).DialContext(ctx, network, local)
	}
	f.sys = fstest.MapFS{
		"sys/class/dmi/id/product_uuid": {Data: []byte(strings.ToUpper(testUUID) + "\n")},
		"sys/firmware/efi/efivars":      {Mode: 0o755 | fs.ModeDir},
		"proc/meminfo":                  {Data: []byte("MemTotal: 8000000 kB\nMemAvailable: 4000000 kB\n")},
		"sys/block/nvme0n1/nvme0n1p1":   {Mode: 0o755 | fs.ModeDir},
		"sys/block/nvme0n1/nvme0n1p15":  {Mode: 0o755 | fs.ModeDir},
		"dev/nvme0n1p1":                 {},
		"dev/nvme0n1p15":                {},
	}
	nvme(f.sys, "nvme0n1", targetSerial, diskBytes/512, 512)
	nvme(f.sys, "nvme1n1", otherSerial, diskBytes/512, 512)
	f.runner = &fakeRunner{lsblk: map[string]string{
		"/dev/nvme0n1": lsblkJSON("/dev/nvme0n1", `{"path":"/dev/nvme0n1p1","type":"part","mountpoints":[null]}`),
		"/dev/nvme1n1": lsblkJSON("/dev/nvme1n1"),
	}}
	f.runner.sys = f.sys
	f.runner.blkid = "DEVNAME=/dev/nvme1n1p1\nUUID=3f1c0e8e-1111-2222-3333-444455556666\nTYPE=xfs\nPARTUUID=aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee\n\n" +
		"DEVNAME=/dev/nvme1n1\nPTUUID=11111111-2222-3333-4444-555555555555\nPTTYPE=gpt\n\n" +
		"DEVNAME=/dev/nvme0n1p1\nUUID=" + rootFSUUID + "\nTYPE=ext4\nPARTUUID=" + rootGUID + "\n"
	f.runner.probe = map[string]probeAnswer{
		"/dev/nvme0n1":   {out: "DEVNAME=/dev/nvme0n1\nPTUUID=0f0e0d0c-1111-2222-3333-444455556666\nPTTYPE=gpt\n"},
		"/dev/nvme0n1p1": {out: "DEVNAME=/dev/nvme0n1p1\nUUID=" + rootFSUUID + "\nTYPE=ext4\nUSAGE=filesystem\nPART_ENTRY_NUMBER=1\n"},
	}
	f.runner.wipefs = map[string]string{
		"/dev/nvme0n1":   "gpt\ngpt\nPMBR\n",
		"/dev/nvme0n1p1": "ext4\n",
	}
	f.host = &fakeHost{target: &memTarget{data: make([]byte, diskBytes), dev: "259:nvme0n1"}}
	f.target = t.TempDir()
	if err := os.MkdirAll(filepath.Join(f.target, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.target, "etc/debian_version"), []byte("12.12\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.esp = t.TempDir()
	if err := os.MkdirAll(filepath.Join(f.esp, "EFI/debian"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.esp, "EFI/debian/shimx64.efi"), []byte("MZ"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.stage = filepath.Join(t.TempDir(), "stage")
	f.resolvConf = filepath.Join(t.TempDir(), "resolv.conf")
	if err := os.WriteFile(f.resolvConf, []byte("nameserver 192.0.2.53\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.leaseLost = filepath.Join(t.TempDir(), "lost")
	return f
}

func (f *fixture) serveEndpoint(w http.ResponseWriter, r *http.Request) {
	if f.hangWritten && r.Method == http.MethodPost {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if status, err := httpsboot.DecodeInstallerStatus(bytes.NewReader(body)); err == nil && status.State == httpsboot.InstallerWritten {
			f.hungPosts.Add(1)
			<-r.Context().Done()
			// Returning here would answer 200, and a client that is
			// hanging up can still read it and take the post as accepted.
			panic(http.ErrAbortHandler)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	sent, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(sent))
	f.requests = append(f.requests, protocoltest.Request(f.t, r.Method, r.URL.Path, r.Header.Get("Content-Type"), sent))
	switch {
	case r.Method == http.MethodGet && r.URL.Path == httpsboot.WindowPath(capability, httpsboot.WindowConfig):
		// As the endpoint does, the config is served again until the
		// installer's first status and is gone after it.
		f.configGets++
		if f.onConfig != nil {
			f.onConfig()
		}
		if f.refusedConfigs > 0 {
			f.refusedConfigs--
			w.Header().Set("Connection", "close")
			http.Error(w, "this endpoint process does not hold the window's boot image", http.StatusServiceUnavailable)
			return
		}
		if f.configGets > 1 && len(f.statuses) > 0 {
			http.Error(w, "gone", http.StatusGone)
			return
		}
		body := f.rawConfig
		if body == nil {
			body, _ = json.Marshal(f.config)
		}
		if f.cutConfigs > 0 {
			f.cutConfigs--
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			_, _ = w.Write(body[:len(body)/2])
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		_, _ = w.Write(body)
	case r.Method == http.MethodGet && r.URL.Path == httpsboot.WindowPath(capability, httpsboot.WindowOSImage) && f.windowImage != nil:
		f.windowGets++
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(f.windowImage))
	case r.Method == http.MethodPost && r.URL.Path == httpsboot.WindowPath(capability, httpsboot.WindowStatusFile):
		if f.erase != nil {
			f.erase(w, sent)
			return
		}
		decode := httpsboot.DecodeInstallerStatus
		if f.rawConfig != nil {
			if version, _ := httpsboot.ConfigVersion(f.rawConfig); version == httpsboot.WipeConfigVersion {
				decode = httpsboot.DecodeWipeStatus
			}
		}
		status, err := decode(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.statuses = append(f.statuses, status)
		if f.window != nil {
			f.window.answer(w, status)
			return
		}
		if len(f.statusAnswers) > 0 {
			code := f.statusAnswers[0]
			f.statusAnswers = f.statusAnswers[1:]
			w.WriteHeader(code)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

func (f *fixture) serveImage(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.imageGets++
	length := f.imageLength
	f.mu.Unlock()
	if f.mirrorHandler != nil {
		f.mirrorHandler.ServeHTTP(w, r)
		return
	}
	if r.URL.Path != "/images/debian.raw" {
		http.NotFound(w, r)
		return
	}
	if f.imageGzip && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		w.Header().Set("Content-Encoding", "gzip")
		zw := gzip.NewWriter(w)
		_, _ = zw.Write(f.image)
		_ = zw.Close()
		return
	}
	if length == "" {
		length = strconv.Itoa(len(f.image))
	}
	if length != "none" {
		w.Header().Set("Content-Length", length)
	} else {
		w.Header().Set("Transfer-Encoding", "chunked")
		flusher := w.(http.Flusher)
		_, _ = w.Write(f.image[:1])
		flusher.Flush()
		_, _ = w.Write(f.image[1:])
		return
	}
	_, _ = w.Write(f.image)
}

func (f *fixture) installer() *Installer {
	image := newImageClient(f.mirror.pool, f.dial, time.Minute, imageHeaderTimeout)
	return &Installer{
		Sys:        devLinks{f.sys},
		Run:        f.runner,
		Host:       f.host,
		BootRoot:   f.endpoint.rootPEM,
		Dial:       f.dial,
		Image:      image,
		ResolvConf: f.resolvConf,
		LeaseLost:  f.leaseLost,
		StageDir:   f.stage,
		TargetDir:  f.target,
		ESPDir:     f.esp,
		Log:        &f.log,
		Sleep:      func(context.Context, time.Duration) error { return nil },
	}
}

func (f *fixture) cmdline() string {
	return "initrd=installer.cpio.gz fleet.config=https://" + endpointIP + httpsboot.WindowPath(capability, httpsboot.WindowConfig) + " fleet.mac=" + bootMAC + " console=tty0 quiet"
}

func (f *fixture) run() error {
	return f.installer().Install(context.Background(), f.cmdline())
}

// assertNoWrite fails unless the install never opened the target, wrote
// a disk or NVRAM, mounted anything but its tmpfs, or powered off.
func (f *fixture) assertNoWrite() {
	f.t.Helper()
	if len(f.host.opened) != 0 || f.host.target.writes != 0 {
		f.t.Errorf("opened %v and wrote %d times; want no write", f.host.opened, f.host.target.writes)
	}
	if wrote := f.runner.wrote(); len(wrote) != 0 {
		f.t.Errorf("ran %v; want no writing command", wrote)
	}
	if f.host.poweroff != 0 {
		f.t.Errorf("powered off %d times", f.host.poweroff)
	}
	if !bytes.Equal(f.host.target.data, make([]byte, diskBytes)) {
		f.t.Error("the target's bytes changed")
	}
}

func (f *fixture) assertFailed(err error, code string) {
	f.t.Helper()
	if err == nil {
		f.t.Fatalf("install succeeded; want %s", code)
	}
	if got := RefusalCode(err); got != code {
		f.t.Fatalf("refused %s (%v); want %s", got, err, code)
	}
	want := []httpsboot.InstallerStatus{{State: httpsboot.InstallerStarted}, {State: httpsboot.InstallerFailed, Code: code}}
	if len(f.statuses) == 2 && httpsboot.ConflictCode(code) {
		want[1].Conflict = f.statuses[1].Conflict
	}
	if fmt.Sprint(f.statuses) != fmt.Sprint(want) {
		f.t.Fatalf("statuses %v; want %v", f.statuses, want)
	}
}

// windowModel answers status posts the way the endpoint's install window
// does: written and failed are final, an identical repeat of one is 204,
// any other post is 409, and every post is 409 once the installed OS has
// reported.
type windowModel struct {
	state    httpsboot.InstallerStatus
	reported bool
	// before runs on each post before it is answered.
	before func(*windowModel, httpsboot.InstallerStatus)
	// dropWritten records the first written post, then closes the
	// connection without answering it.
	dropWritten bool
	answers     []int
}

func (m *windowModel) answer(w http.ResponseWriter, status httpsboot.InstallerStatus) {
	if m.before != nil {
		m.before(m, status)
	}
	final := m.state.State == httpsboot.InstallerWritten || m.state.State == httpsboot.InstallerFailed
	code := http.StatusNoContent
	switch {
	case m.reported:
		code = http.StatusConflict
	case final && status.Equal(m.state):
	case final:
		code = http.StatusConflict
	default:
		m.state = status
	}
	m.answers = append(m.answers, code)
	if m.dropWritten && status.State == httpsboot.InstallerWritten {
		m.dropWritten = false
		m.answers[len(m.answers)-1] = 0
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
		return
	}
	w.WriteHeader(code)
}
