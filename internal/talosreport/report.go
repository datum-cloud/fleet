package talosreport

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"go.datum.net/fleet/internal/httpsboot"
)

const (
	ConfigPath  = "fleet/report.json"
	espLabel    = "EFI"
	minInterval = time.Second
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

var ErrNoESP = errors.New("no partition is labelled EFI")

func (r *Reporter) logf(format string, args ...any) {
	if r.Log != nil {
		fmt.Fprintf(r.Log, "fleet first-boot report: "+format+"\n", args...)
	}
}

func (r *Reporter) Run(ctx context.Context) (err error) {
	part, disk, err := findESP(r.Sys)
	if err != nil {
		return err
	}
	if err := r.Mount.Mount("/dev/"+part, r.Dir); err != nil {
		return fmt.Errorf("mount /dev/%s: %w", part, err)
	}
	defer func() {
		r.Mount.Sync()
		if unmountErr := r.Mount.Unmount(r.Dir); unmountErr != nil && err == nil {
			err = unmountErr
		}
	}()
	root, err := os.OpenRoot(r.Dir)
	if err != nil {
		return err
	}
	defer root.Close()
	data, err := root.ReadFile(ConfigPath)
	if errors.Is(err, fs.ErrNotExist) {
		r.logf("no report config on /dev/%s; nothing to report", part)
		return nil
	}
	if err != nil {
		return err
	}
	var config Config
	if err := json.Unmarshal(data, &config); err != nil {
		r.logf("the report config does not decode (%v); removing it", err)
		return removeConfig(root)
	}
	report, err := r.measure(config, disk)
	if err != nil {
		return err
	}
	status := r.post(ctx, config, report)
	r.logf("finished with HTTP %d", status)
	return removeConfig(root)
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

func (r *Reporter) post(ctx context.Context, config Config, report httpsboot.InstallReport) int {
	client, err := r.client(config.CA)
	if err != nil {
		r.logf("%v", err)
		return 0
	}
	body, err := json.Marshal(report)
	if err != nil {
		r.logf("%v", err)
		return 0
	}
	now := r.Now
	if now == nil {
		now = time.Now
	}
	interval := max(r.Interval, minInterval)
	deadline := now().Add(r.Limit)
	for {
		status, err := send(ctx, client, config.URL, body)
		if err != nil {
			r.logf("%v", err)
		} else {
			r.logf("HTTP %d", status)
		}
		if status == http.StatusOK || status == http.StatusConflict {
			return status
		}
		if now().Add(interval).After(deadline) {
			r.logf("gave up after %s", r.Limit)
			return status
		}
		if err := r.sleep(ctx, interval); err != nil {
			return status
		}
	}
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

func findESP(sys fs.FS) (part, disk string, err error) {
	entries, err := fs.ReadDir(sys, "sys/class/block")
	if err != nil {
		return "", "", err
	}
	var found []string
	for _, e := range entries {
		uevent, err := fs.ReadFile(sys, path.Join("sys/class/block", e.Name(), "uevent"))
		if err != nil {
			continue
		}
		values := map[string]string{}
		for _, line := range strings.Split(string(uevent), "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				values[k] = v
			}
		}
		if values["DEVTYPE"] == "partition" && values["PARTNAME"] == espLabel {
			found = append(found, e.Name())
		}
	}
	switch len(found) {
	case 0:
		return "", "", ErrNoESP
	case 1:
	default:
		return "", "", fmt.Errorf("%d partitions are labelled EFI: %v", len(found), found)
	}
	part = found[0]
	for _, e := range entries {
		if _, err := fs.Stat(sys, path.Join("sys/class/block", e.Name(), part)); err == nil {
			return part, e.Name(), nil
		}
	}
	return "", "", fmt.Errorf("no disk holds partition %s", part)
}
