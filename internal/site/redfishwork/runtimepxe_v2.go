package redfishwork

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/bootnet"
	"go.datum.net/fleet/internal/closedjson"
	v2 "go.datum.net/fleet/internal/runtimeproofv2"
	"go.datum.net/fleet/internal/site"
	"golang.org/x/sys/unix"
)

type RuntimePXEServerV2 struct {
	Store     *site.Store
	Current   func(context.Context, site.Assignment) error
	Origin    string
	Artifacts string
	Image     string
}

var runtimePXENamesV2 = []string{"vmlinuz", "initrd", "filesystem.squashfs"}

var errRuntimePXEV2 = errors.New("runtime v2 public boot unavailable")

type runtimePXEManifestV2 struct {
	digest string
	hashes map[string]string
}

func runtimePXEHexV2(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, character := range value {
		if character < '0' || character > '9' {
			if character < 'a' || character > 'f' {
				return false
			}
		}
	}
	return true
}

func runtimePXEOriginV2(origin string) bool {
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.Opaque != "" || parsed.Port() == "0" || parsed.String() != origin {
		return false
	}
	for _, character := range parsed.Host {
		if !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789.-:[]", character) {
			return false
		}
	}
	if parsed.Port() != "" {
		port, err := strconv.ParseUint(parsed.Port(), 10, 16)
		if err != nil || port == 0 {
			return false
		}
	}
	return true
}

func (server RuntimePXEServerV2) open(name string, limit int64) (*os.File, error) {
	if !filepath.IsAbs(server.Artifacts) || filepath.Clean(server.Artifacts) != server.Artifacts {
		return nil, errRuntimePXEV2
	}
	file, err := os.OpenFile(filepath.Join(server.Artifacts, name), os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, errRuntimePXEV2
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > limit {
		file.Close()
		return nil, errRuntimePXEV2
	}
	return file, nil
}

func (server RuntimePXEServerV2) manifest() (runtimePXEManifestV2, error) {
	manifest := runtimePXEManifestV2{hashes: make(map[string]string)}
	name, digest, ok := strings.Cut(server.Image, "@sha256:")
	if !ok || name == "" || strings.Contains(name, "@") || !runtimePXEHexV2(digest) {
		return manifest, errRuntimePXEV2
	}
	file, err := server.open("SHA256SUMS", 4096)
	if err != nil {
		return manifest, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil || len(raw) > 4096 || v2.Hash(raw) != "sha256:"+digest {
		return manifest, errRuntimePXEV2
	}
	lines := strings.Split(string(raw), "\n")
	if len(lines) != len(runtimePXENamesV2)+1 || lines[len(lines)-1] != "" {
		return manifest, errRuntimePXEV2
	}
	for index, artifact := range runtimePXENamesV2 {
		value, suffix, ok := strings.Cut(lines[index], "  ")
		if !ok || suffix != artifact || !runtimePXEHexV2(value) {
			return manifest, errRuntimePXEV2
		}
		manifest.hashes[artifact] = value
	}
	manifest.digest = digest
	return manifest, nil
}

func (server RuntimePXEServerV2) artifact(manifest runtimePXEManifestV2, name string) (*os.File, int64, error) {
	limit := int64(0)
	switch name {
	case "vmlinuz":
		limit = 128 << 20
	case "initrd":
		limit = 512 << 20
	case "filesystem.squashfs":
		limit = 8 << 30
	default:
		return nil, 0, errRuntimePXEV2
	}
	file, err := server.open(name, limit)
	if err != nil {
		return nil, 0, err
	}
	hash := sha256.New()
	size, err := io.Copy(hash, io.LimitReader(file, limit+1))
	if err != nil || size == 0 || size > limit || hex.EncodeToString(hash.Sum(nil)) != manifest.hashes[name] {
		file.Close()
		return nil, 0, errRuntimePXEV2
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		file.Close()
		return nil, 0, errRuntimePXEV2
	}
	return file, size, nil
}

func (server RuntimePXEServerV2) selection(ctx context.Context, mac string) (site.Assignment, error) {
	if server.Store == nil || server.Current == nil || ctx.Err() != nil {
		return site.Assignment{}, errRuntimePXEV2
	}
	records, err := server.Store.Records(bootRecords)
	if err != nil {
		return site.Assignment{}, errRuntimePXEV2
	}
	var selected site.Assignment
	count := 0
	for _, record := range records {
		var boot Boot
		if closedjson.Decode(record.Data, &boot) != nil {
			return site.Assignment{}, errRuntimePXEV2
		}
		if boot.MAC != mac || boot.Closed || !server.Store.Now().Before(boot.Expires) {
			continue
		}
		fence, _, err := server.Store.Peek(record.Device)
		if err != nil {
			return site.Assignment{}, errRuntimePXEV2
		}
		if fence != boot.Fence {
			continue
		}
		count++
		if count != 1 || boot.Purpose != BootPurposeRuntimeInstallerV2 || boot.Mode != "install" || boot.Phase != "installer" || record.Name != boot.Operation {
			return site.Assignment{}, errRuntimePXEV2
		}
		found, err := server.Store.GetRecord(record.Device, runtimeAdmissionsV2, record.Name, &selected)
		if err != nil || !found || selected.Device != record.Device || selected.Key() != record.Name || selected.Fence != boot.Fence || selected.Snapshot.BootMACAddress != mac || !server.Store.Now().Before(selected.Deadline) {
			return site.Assignment{}, errRuntimePXEV2
		}
		if _, _, err := RuntimeExpectedV2(selected); err != nil {
			return site.Assignment{}, errRuntimePXEV2
		}
		var spec ops.DeviceInstallationSpec
		if closedjson.Decode(selected.Inputs, &spec) != nil || spec.Image.Name+"@"+spec.Image.Digest != server.Image {
			return site.Assignment{}, errRuntimePXEV2
		}
	}
	if count != 1 || server.Current(ctx, selected) != nil || ctx.Err() != nil {
		return site.Assignment{}, errRuntimePXEV2
	}
	var latest Boot
	found, err := server.Store.GetRecord(selected.Device, bootRecords, selected.Key(), &latest)
	fence, _, fenceErr := server.Store.Peek(selected.Device)
	if err != nil || !found || fenceErr != nil || fence != selected.Fence || latest.Operation != selected.Key() || latest.Fence != selected.Fence || latest.MAC != mac || latest.Purpose != BootPurposeRuntimeInstallerV2 || latest.Mode != "install" || latest.Phase != "installer" || latest.Closed || !server.Store.Now().Before(latest.Expires) || !server.Store.Now().Before(selected.Deadline) {
		return site.Assignment{}, errRuntimePXEV2
	}
	return selected, nil
}

func (server RuntimePXEServerV2) Handler() http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Cache-Control", "no-store")
		writer.Header().Set("X-Content-Type-Options", "nosniff")
		deny := func() { http.Error(writer, "runtime v2 public boot denied", http.StatusForbidden) }
		if request.Method != http.MethodGet || request.TLS == nil || request.URL.RawPath != "" || request.URL.RawQuery != "" || request.URL.ForceQuery || request.Context().Err() != nil || !runtimePXEOriginV2(server.Origin) {
			deny()
			return
		}
		manifest, err := server.manifest()
		if err != nil {
			deny()
			return
		}
		parts := strings.Split(request.URL.Path, "/")
		if len(parts) == 6 && parts[1] == "pxe-v2" && parts[2] == "artifacts" {
			if parts[3] != manifest.digest || manifest.hashes[parts[5]] == "" || parts[4] != manifest.hashes[parts[5]] {
				deny()
				return
			}
			file, size, err := server.artifact(manifest, parts[5])
			if err != nil {
				deny()
				return
			}
			defer file.Close()
			if err := http.NewResponseController(writer).SetWriteDeadline(time.Now().Add(5 * time.Minute)); err != nil && !errors.Is(err, http.ErrNotSupported) {
				deny()
				return
			}
			writer.Header().Set("Content-Type", "application/octet-stream")
			writer.Header().Set("Content-Length", strconv.FormatInt(size, 10))
			_, _ = io.CopyN(writer, file, size)
			return
		}
		if request.URL.Path == "/pxe-v2/boot.ipxe" {
			if server.Store == nil || server.Current == nil {
				deny()
				return
			}
			writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
			fmt.Fprintf(writer, "#!ipxe\nchain %s/pxe-v2/${net0/mac:hexhyp}/boot.ipxe\n", server.Origin)
			return
		}
		if len(parts) != 4 || parts[1] != "pxe-v2" || parts[3] != "boot.ipxe" {
			deny()
			return
		}
		mac, ok := bootnet.NormalizeMAC(strings.ReplaceAll(parts[2], "-", ":"))
		if !ok || strings.ReplaceAll(mac, ":", "-") != parts[2] {
			deny()
			return
		}
		assignment, err := server.selection(request.Context(), mac)
		if err != nil {
			deny()
			return
		}
		for _, name := range runtimePXENamesV2 {
			file, _, err := server.artifact(manifest, name)
			if err != nil {
				deny()
				return
			}
			file.Close()
		}
		latest, err := server.selection(request.Context(), mac)
		before, beforeErr := assignment.Digest()
		after, afterErr := latest.Digest()
		if err != nil || beforeErr != nil || afterErr != nil || before != after {
			deny()
			return
		}
		artifactURL := func(name string) string {
			return server.Origin + "/pxe-v2/artifacts/" + manifest.digest + "/" + manifest.hashes[name] + "/" + name
		}
		writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintf(writer, "#!ipxe\nkernel %s boot=live components noeject nopersistence console=ttyS0,115200n8 live-config.noautologin ip=dhcp fetch=%s\ninitrd %s\nboot\n", artifactURL("vmlinuz"), artifactURL("filesystem.squashfs"), artifactURL("initrd"))
	})
}
