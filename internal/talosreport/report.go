package talosreport

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"go.datum.net/fleet/internal/httpsboot"
)

const (
	ConfigPath  = "fleet/report.json"
	espLabel    = "EFI"
	minInterval = time.Second
	gptSector   = 512
)

type Config struct {
	URL         string `json:"url"`
	Token       string `json:"token"`
	CA          string `json:"ca"`
	ImageDigest string `json:"imageDigest"`
	Expires     string `json:"expires,omitempty"`
}

type Mounter interface {
	Mount(device, dir string) error
	Unmount(dir string) error
	Sync()
}

type Reporter struct {
	Sys      fs.FS
	Mount    Mounter
	Dir      string
	Client   func(caPEM string) (*http.Client, error)
	Interval time.Duration
	Limit    time.Duration
	Sleep    func(context.Context, time.Duration) error
	Now      func() time.Time
	Log      io.Writer
}

var (
	ErrNoESP = errors.New("no partition is labelled EFI")
	errMount = errors.New("could not mount the partitions labelled EFI")
)

func (r *Reporter) logf(format string, args ...any) {
	if r.Log != nil {
		fmt.Fprintf(r.Log, "fleet first-boot report: "+format+"\n", args...)
	}
}

func (r *Reporter) Run(ctx context.Context) error {
	now := r.now()
	interval := max(r.Interval, minInterval)
	deadline := now().Add(r.Limit)
	for {
		done, err := r.scan(ctx)
		if done || (err != nil && !errors.Is(err, ErrNoESP) && !errors.Is(err, errMount)) {
			return err
		}
		if now().Add(interval).After(deadline) {
			return err
		}
		r.logf("%v; looking again in %s", err, interval)
		if err := r.sleep(ctx, interval); err != nil {
			return err
		}
	}
}

func (r *Reporter) scan(ctx context.Context) (bool, error) {
	parts, err := findESPs(r.Sys, r.logf)
	if err != nil {
		return false, err
	}
	var unmounted []string
	for _, p := range parts {
		done, err := r.tryESP(ctx, p)
		if errors.Is(err, errMount) {
			unmounted = append(unmounted, p.part)
			continue
		}
		if err != nil || done {
			return true, err
		}
	}
	if len(unmounted) > 0 {
		return false, fmt.Errorf("%w: %s", errMount, strings.Join(unmounted, ", "))
	}
	r.logf("no report config on %d partitions labelled EFI; nothing to report", len(parts))
	return true, nil
}

func (r *Reporter) tryESP(ctx context.Context, p esp) (done bool, err error) {
	if err := r.Mount.Mount("/dev/"+p.part, r.Dir); err != nil {
		r.logf("mount /dev/%s: %v", p.part, err)
		return false, errMount
	}
	defer func() {
		r.Mount.Sync()
		if unmountErr := r.Mount.Unmount(r.Dir); unmountErr != nil && err == nil {
			err = unmountErr
		}
	}()
	root, err := os.OpenRoot(r.Dir)
	if err != nil {
		return false, err
	}
	defer root.Close()
	data, err := root.ReadFile(ConfigPath)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var config Config
	if err := json.Unmarshal(data, &config); err != nil {
		r.logf("the report config on /dev/%s does not decode (%v); removing it", p.part, err)
		return true, removeConfig(root)
	}
	status, err := r.post(ctx, config, p.disk)
	if err != nil {
		r.logf("stopped before the endpoint took the report; keeping the config for the next boot: %v", err)
		return true, err
	}
	r.logf("finished with HTTP %d", status)
	return true, removeConfig(root)
}

func removeConfig(root *os.Root) error {
	if err := root.Remove(ConfigPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if _, err := root.Lstat(ConfigPath); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s is still present: %v", ConfigPath, err)
	}
	return nil
}

func (r *Reporter) measure(config Config, disk string) (httpsboot.InstallReport, error) {
	uuid, err := fs.ReadFile(r.Sys, "sys/class/dmi/id/product_uuid")
	if err != nil {
		return httpsboot.InstallReport{}, err
	}
	serial, err := fs.ReadFile(r.Sys, path.Join("sys/class/block", disk, "device/serial"))
	if err != nil {
		return httpsboot.InstallReport{}, fmt.Errorf("read the serial of %s: %w", disk, err)
	}
	bootID, err := fs.ReadFile(r.Sys, "proc/sys/kernel/random/boot_id")
	if err != nil {
		return httpsboot.InstallReport{}, err
	}
	mode := "BIOS"
	if _, err := fs.Stat(r.Sys, "sys/firmware/efi"); err == nil {
		mode = "UEFI"
	}
	return httpsboot.InstallReport{
		Token:          config.Token,
		SystemUUID:     strings.ToLower(strings.TrimSpace(string(uuid))),
		RootDiskSerial: strings.TrimSpace(string(serial)),
		ImageDigest:    config.ImageDigest,
		BootMode:       mode,
		BootID:         strings.ToLower(strings.TrimSpace(string(bootID))),
	}, nil
}

func (r *Reporter) post(ctx context.Context, config Config, disk string) (int, error) {
	now := r.now()
	interval := max(r.Interval, minInterval)
	deadline := now().Add(r.Limit)
	client, clientErr := r.client(config.CA)
	status := 0
	for {
		if clientErr != nil {
			r.logf("%v", clientErr)
		} else if report, err := r.measure(config, disk); err != nil {
			r.logf("%v", err)
		} else if body, err := json.Marshal(report); err != nil {
			r.logf("%v", err)
		} else if status, err = send(ctx, client, config.URL, body); err != nil {
			r.logf("%v", err)
		} else {
			r.logf("HTTP %d", status)
		}
		if ctx.Err() != nil {
			return status, ctx.Err()
		}
		if status == http.StatusOK || status == http.StatusConflict {
			return status, nil
		}
		if now().Add(interval).After(deadline) {
			r.logf("gave up after %s", r.Limit)
			return status, nil
		}
		if err := r.sleep(ctx, interval); err != nil {
			return status, err
		}
	}
}

func (r *Reporter) now() func() time.Time {
	if r.Now != nil {
		return r.Now
	}
	return time.Now
}

func (r *Reporter) client(caPEM string) (*http.Client, error) {
	if r.Client != nil {
		return r.Client(caPEM)
	}
	return Client(caPEM)
}

func Client(caPEM string) (*http.Client, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(caPEM)) {
		return nil, errors.New("the report config's CA holds no certificate")
	}
	return &http.Client{
		Timeout:   30 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

func send(ctx context.Context, client *http.Client, url string, body []byte) (int, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<16))
	_ = response.Body.Close()
	return response.StatusCode, nil
}

func (r *Reporter) sleep(ctx context.Context, d time.Duration) error {
	if r.Sleep != nil {
		return r.Sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type esp struct {
	part string
	disk string
}

func findESPs(sys fs.FS, logf func(string, ...any)) ([]esp, error) {
	entries, err := fs.ReadDir(sys, "sys/class/block")
	if err != nil {
		return nil, err
	}
	var found []esp
	for _, d := range entries {
		values := uevent(sys, d.Name())
		if values["DEVTYPE"] != "disk" {
			continue
		}
		parts := partitions(sys, d.Name())
		names, err := gptNames(sys, d.Name())
		if err != nil && len(parts) > 0 {
			logf("read the GPT of /dev/%s: %v; using sysfs partition names", d.Name(), err)
		}
		for _, part := range parts {
			name := names[part.number]
			if name == "" {
				name = uevent(sys, part.name)["PARTNAME"]
			}
			if name == espLabel {
				found = append(found, esp{part: part.name, disk: d.Name()})
			}
		}
	}
	if len(found) == 0 {
		return nil, ErrNoESP
	}
	return found, nil
}

func uevent(sys fs.FS, name string) map[string]string {
	values := map[string]string{}
	data, err := fs.ReadFile(sys, path.Join("sys/class/block", name, "uevent"))
	if err != nil {
		return values
	}
	for _, line := range strings.Split(string(data), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			values[k] = v
		}
	}
	return values
}

type partition struct {
	name   string
	number int
}

func partitions(sys fs.FS, disk string) []partition {
	children, err := fs.ReadDir(sys, path.Join("sys/class/block", disk))
	if err != nil {
		return nil
	}
	var found []partition
	for _, c := range children {
		data, err := fs.ReadFile(sys, path.Join("sys/class/block", disk, c.Name(), "partition"))
		if err != nil {
			continue
		}
		number, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil {
			continue
		}
		found = append(found, partition{name: c.Name(), number: number})
	}
	return found
}

func gptNames(sys fs.FS, disk string) (map[int]string, error) {
	f, err := sys.Open(path.Join("dev", disk))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r, ok := f.(io.ReaderAt)
	if !ok {
		return nil, fmt.Errorf("/dev/%s cannot be read at an offset", disk)
	}
	sector := int64(gptSector)
	if data, err := fs.ReadFile(sys, path.Join("sys/class/block", disk, "queue/logical_block_size")); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && (n == 512 || n == 4096) {
			sector = int64(n)
		}
	}
	header := make([]byte, sector)
	if _, err := r.ReadAt(header, sector); err != nil {
		return nil, err
	}
	if string(header[0:8]) != "EFI PART" {
		return nil, fmt.Errorf("/dev/%s has no GPT", disk)
	}
	size := binary.LittleEndian.Uint32(header[12:16])
	if size < 92 || int64(size) > sector {
		return nil, fmt.Errorf("/dev/%s has a GPT header of %d bytes", disk, size)
	}
	check := slices.Clone(header[:size])
	clear(check[16:20])
	if crc32.ChecksumIEEE(check) != binary.LittleEndian.Uint32(header[16:20]) {
		return nil, fmt.Errorf("/dev/%s has a GPT header that fails its CRC", disk)
	}
	lba := binary.LittleEndian.Uint64(header[72:80])
	count := binary.LittleEndian.Uint32(header[80:84])
	entrySize := binary.LittleEndian.Uint32(header[84:88])
	if count == 0 || count > 1024 || entrySize < 128 || entrySize > 1024 || entrySize%8 != 0 {
		return nil, fmt.Errorf("/dev/%s has a GPT partition array out of range", disk)
	}
	array := make([]byte, int(count)*int(entrySize))
	if _, err := r.ReadAt(array, int64(lba)*sector); err != nil {
		return nil, err
	}
	if crc32.ChecksumIEEE(array) != binary.LittleEndian.Uint32(header[88:92]) {
		return nil, fmt.Errorf("/dev/%s has a GPT partition array that fails its CRC", disk)
	}
	names := map[int]string{}
	for i := range int(count) {
		e := array[i*int(entrySize) : (i+1)*int(entrySize)]
		units := make([]uint16, 0, 36)
		for j := 56; j+1 < 128; j += 2 {
			u := binary.LittleEndian.Uint16(e[j : j+2])
			if u == 0 {
				break
			}
			units = append(units, u)
		}
		if len(units) > 0 {
			names[i+1] = string(utf16.Decode(units))
		}
	}
	return names, nil
}
