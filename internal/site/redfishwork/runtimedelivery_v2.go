package redfishwork

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/closedjson"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/runtimeinstallv2"
	v2 "go.datum.net/fleet/internal/runtimeproofv2"
	"go.datum.net/fleet/internal/site"
	"golang.org/x/sys/unix"
)

const runtimeAdmissionsLegacyV3 = "runtime-admissions-v3"
const runtimeAdmissionsV2 = "runtime-admissions-v3-fixed-authorization"
const maxRuntimeRootFSV2 int64 = 8 << 30

func runtimeOperationUIDV2(assignment site.Assignment) string {
	return "runtime-v3." + strings.TrimPrefix(v2.Hash([]byte(assignment.Device+"\x00"+assignment.Key())), "sha256:")
}

func RuntimeExpectedV2(assignment site.Assignment) (v2.Expected, v2.Config, error) {
	var spec ops.DeviceInstallationSpec
	invalid := errors.New("v2 installation requires exact retained admission")
	if assignment.Validate() != nil || assignment.Operation.Kind != "DeviceInstallation" || closedjson.Decode(assignment.Inputs, &spec) != nil {
		return v2.Expected{}, v2.Config{}, invalid
	}
	digest, err := custody.SpecDigest(spec)
	if err != nil || digest != assignment.InputDigest {
		return v2.Expected{}, v2.Config{}, invalid
	}
	expected, config, network, err := runtimeinstallv2.Validate(spec, runtimeOperationUIDV2(assignment), assignment.Fence)
	if err != nil {
		return v2.Expected{}, v2.Config{}, err
	}
	if expected.BootPermanentMAC != assignment.Snapshot.BootMACAddress || assignment.Device != network.Device.Namespace+"/"+network.Device.Name {
		return v2.Expected{}, v2.Config{}, invalid
	}
	return expected, config, nil
}

type RuntimeInstallerDeliveryV2 struct {
	Store   *site.Store
	Current func(context.Context, site.Assignment) error
	RootFS  string
	Origin  string
}

func (delivery RuntimeInstallerDeliveryV2) authorize(request *http.Request, key string) (site.Assignment, v2.Expected, v2.Config, error) {
	denied := errors.New("runtime v2 delivery unauthorized")
	fail := func() (site.Assignment, v2.Expected, v2.Config, error) {
		return site.Assignment{}, v2.Expected{}, v2.Config{}, denied
	}
	if request.TLS == nil || delivery.Store == nil || delivery.Current == nil || request.Context().Err() != nil || request.URL.RawQuery != "" || request.URL.ForceQuery || request.URL.RawPath != "" || len(request.Header.Values("Authorization")) != 1 || !strings.HasPrefix(request.Header.Get("Authorization"), "Bearer ") {
		return fail()
	}
	token := strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer ")
	records, err := delivery.Store.Records(runtimeAdmissionsV2)
	if err != nil {
		return fail()
	}
	for _, record := range records {
		var assignment site.Assignment
		if closedjson.Decode(record.Data, &assignment) != nil || assignment.Device != record.Device || assignment.Key() != record.Name || Key(runtimeOperationUIDV2(assignment)) != key {
			continue
		}
		open := func() bool {
			var boot Boot
			found, err := delivery.Store.GetRecord(assignment.Device, bootRecords, assignment.Key(), &boot)
			if err != nil || !found || boot.Operation != assignment.Key() || boot.Fence != assignment.Fence || boot.Purpose != BootPurposeRuntimeInstallerV2 || boot.Mode != "install" || boot.Phase != "installer" || boot.Closed || boot.MAC != assignment.Snapshot.BootMACAddress || len(boot.Token) != 64 || subtle.ConstantTimeCompare([]byte(boot.Token), []byte(token)) != 1 || !delivery.Store.Now().Before(boot.Expires) || !delivery.Store.Now().Before(assignment.Deadline) {
				return false
			}
			fence, _, err := delivery.Store.Peek(assignment.Device)
			return err == nil && fence == assignment.Fence
		}
		if !open() {
			return fail()
		}
		expected, config, err := RuntimeExpectedV2(assignment)
		if err != nil || delivery.Current(request.Context(), assignment) != nil {
			return fail()
		}
		if !open() || request.Context().Err() != nil {
			return fail()
		}
		return assignment, expected, config, nil
	}
	return fail()
}

func (delivery RuntimeInstallerDeliveryV2) Handler() http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Cache-Control", "no-store")
		writer.Header().Set("X-Content-Type-Options", "nosniff")
		deny := func() { http.Error(writer, "runtime v2 installer denied", http.StatusForbidden) }
		parts := strings.Split(request.URL.Path, "/")
		if request.Method != http.MethodGet || len(parts) != 4 || parts[1] != "runtime-install-v3" || (parts[3] != "config" && parts[3] != "rootfs") {
			deny()
			return
		}
		assignment, expected, config, err := delivery.authorize(request, parts[2])
		if err != nil {
			deny()
			return
		}
		document, err := RuntimeInstallerDocumentBytesV2(expected, config, delivery.Origin)
		if err != nil {
			deny()
			return
		}
		var artifact *os.File
		size := int64(len(document))
		if parts[3] == "rootfs" {
			if !filepath.IsAbs(delivery.RootFS) || filepath.Clean(delivery.RootFS) != delivery.RootFS {
				deny()
				return
			}
			artifact, err = os.OpenFile(delivery.RootFS, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
			if err != nil {
				deny()
				return
			}
			defer artifact.Close()
			info, err := artifact.Stat()
			if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxRuntimeRootFSV2 {
				deny()
				return
			}
			hash := sha256.New()
			size, err = io.Copy(hash, io.LimitReader(artifact, maxRuntimeRootFSV2+1))
			if err != nil || size > maxRuntimeRootFSV2 || "sha256:"+hex.EncodeToString(hash.Sum(nil)) != expected.ImageDigest {
				deny()
				return
			}
			if _, err := artifact.Seek(0, io.SeekStart); err != nil {
				deny()
				return
			}
		}
		latestAssignment, latest, _, err := delivery.authorize(request, parts[2])
		before, beforeErr := assignment.Digest()
		after, afterErr := latestAssignment.Digest()
		if err != nil || latest != expected || beforeErr != nil || afterErr != nil || before != after {
			deny()
			return
		}
		if err := http.NewResponseController(writer).SetWriteDeadline(time.Now().Add(5 * time.Minute)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			deny()
			return
		}
		writer.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		if artifact != nil {
			writer.Header().Set("Content-Type", "application/octet-stream")
			_, _ = io.CopyN(writer, artifact, size)
		} else {
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write(document)
		}
	})
}

func RuntimeEnrollmentHandlerV2(store *site.Store, receipts v2.Store, current func(context.Context, site.Assignment) error) http.Handler {
	delivery := RuntimeInstallerDeliveryV2{Store: store, Current: current}
	handler := v2.Handler{Store: receipts, Authorize: func(request *http.Request) (v2.Expected, error) {
		parts := strings.Split(request.URL.Path, "/")
		if len(parts) != 3 || parts[1] != "runtime-enroll-v3" {
			return v2.Expected{}, errors.New("runtime v2 enrollment unauthorized")
		}
		_, expected, _, err := delivery.authorize(request, parts[2])
		return expected, err
	}}
	handler.CommitGuard = func(request *http.Request, expected v2.Expected, commit func() (v2.Accepted, error)) (v2.Accepted, error) {
		assignment, latest, _, err := delivery.authorize(request, Key(expected.OperationUID))
		if err != nil || latest != expected {
			return v2.Accepted{}, errors.New("runtime v2 enrollment authority changed")
		}
		var accepted v2.Accepted
		err = store.WithFence(assignment.Device, assignment.Fence, func() error {
			if err := request.Context().Err(); err != nil {
				return err
			}
			var err error
			accepted, err = commit()
			return err
		})
		return accepted, err
	}
	return handler
}
