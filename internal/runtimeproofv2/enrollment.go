package runtimeproofv2

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"time"

	"go.datum.net/fleet/internal/diskpreparation"

	"go.datum.net/fleet/internal/closedjson"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

const MaxBytes = 262144

var ErrConflict = errors.New("enrollment conflicts with retained identity")
var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
var partitionPattern = regexp.MustCompile(`-part[0-9]+$`)

type Expected struct {
	PreparationEvidenceDigest string `json:"preparationEvidenceDigest,omitempty"`
	OperationUID              string `json:"operationUID"`
	Fence                     string `json:"fence"`
	InstallationIncarnation   string `json:"installationIncarnation"`
	ImageDigest               string `json:"imageDigest"`
	ConfigDigest              string `json:"configDigest"`
	Disk                      string `json:"disk"`
	BootPermanentMAC          string `json:"bootPermanentMAC"`
	Firmware                  string `json:"firmware"`
}

type Receipt struct {
	DiskPreparation         []diskpreparation.Completion `json:"diskPreparation,omitempty"`
	Schema                  string                       `json:"schema"`
	InstallationIncarnation string                       `json:"installationIncarnation"`
	ImageDigest             string                       `json:"imageDigest"`
	ConfigDigest            string                       `json:"configDigest"`
	HostPublicKey           string                       `json:"hostPublicKey"`
	RootUUID                string                       `json:"rootUUID"`
	Disk                    string                       `json:"disk"`
	BootPermanentMAC        string                       `json:"bootPermanentMAC"`
	Firmware                string                       `json:"firmware"`
	Installation            string                       `json:"installation"`
	NextPowerAction         string                       `json:"nextPowerAction"`
}

type Accepted struct {
	Expected      Expected `json:"expected"`
	Receipt       Receipt  `json:"receipt"`
	RawReceipt    []byte   `json:"rawReceipt"`
	ReceiptSHA256 string   `json:"receiptSHA256"`
}

type Ack struct {
	Schema                  string `json:"schema"`
	OperationUID            string `json:"operationUID"`
	InstallationIncarnation string `json:"installationIncarnation"`
	ReceiptSHA256           string `json:"receiptSHA256"`
	Durable                 bool   `json:"durable"`
}

type Store interface {
	Load(context.Context, string) (Accepted, error)
}

type AcceptanceGuard func(func() (Accepted, error)) (Accepted, error)

type GuardedStore interface {
	Store
	AcceptGuarded(context.Context, Expected, []byte, AcceptanceGuard) (Accepted, error)
}

func decode(raw []byte, target any) error {
	if err := uniqueJSON(raw); err != nil {
		return err
	}
	if err := closedjson.Decode(raw, target); err != nil {
		return errors.New("invalid JSON document")
	}
	return nil
}

func Hash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func PreparationEvidenceDigest(e []diskpreparation.Completion) string {
	if len(e) == 0 {
		return ""
	}
	raw, _ := Canonical(e)
	return Hash(raw)
}
func (expected Expected) Validate() error {
	if expected.PreparationEvidenceDigest != "" && !digestPattern.MatchString(expected.PreparationEvidenceDigest) {
		return errors.New("invalid preparation evidence digest")
	}
	mac, err := net.ParseMAC(expected.BootPermanentMAC)
	if expected.OperationUID == "" || len(expected.OperationUID) > 256 || !regexp.MustCompile(`^[1-9][0-9]*$`).MatchString(expected.Fence) || expected.InstallationIncarnation == "" || !digestPattern.MatchString(expected.ImageDigest) || !digestPattern.MatchString(expected.ConfigDigest) || err != nil || len(mac) != 6 || mac[0]&1 != 0 || expected.BootPermanentMAC == "00:00:00:00:00:00" || mac.String() != expected.BootPermanentMAC || !strings.HasPrefix(expected.Disk, "/dev/disk/by-id/") || filepath.Clean(expected.Disk) != expected.Disk || filepath.Dir(expected.Disk) != "/dev/disk/by-id" || partitionPattern.MatchString(expected.Disk) || expected.Firmware != "uefi" {
		return errors.New("invalid admitted identity")
	}
	return nil
}

func ParseReceipt(expected Expected, raw []byte) (Receipt, error) {
	var receipt Receipt
	if err := expected.Validate(); err != nil {
		return receipt, err
	}
	if len(raw) == 0 || len(raw) > MaxBytes {
		return receipt, errors.New("receipt size invalid")
	}
	if err := decode(raw, &receipt); err != nil {
		return receipt, err
	}
	if len(receipt.DiskPreparation) == 0 {
		receipt.DiskPreparation = nil
	}
	if PreparationEvidenceDigest(receipt.DiskPreparation) != expected.PreparationEvidenceDigest {
		return receipt, errors.New("missing or unexpected disk preparation evidence")
	}
	if receipt.Schema != ReceiptSchema || receipt.InstallationIncarnation != expected.InstallationIncarnation || receipt.ImageDigest != expected.ImageDigest || receipt.ConfigDigest != expected.ConfigDigest || receipt.Disk != expected.Disk || receipt.BootPermanentMAC != expected.BootPermanentMAC || receipt.Firmware != expected.Firmware || !uuidPattern.MatchString(receipt.RootUUID) || receipt.Installation != InstallationFlushedUnmounted || receipt.NextPowerAction != "Off" {
		return receipt, errors.New("receipt does not match admitted installation")
	}
	key, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(receipt.HostPublicKey))
	if err != nil || key.Type() != ssh.KeyAlgoED25519 || len(options) != 0 || len(bytes.TrimSpace(rest)) != 0 {
		return receipt, errors.New("invalid enrolled host key")
	}
	return receipt, nil
}

type FileStore struct{ directory string }

func NewFileStore(directory string) (*FileStore, error) {
	if !filepath.IsAbs(directory) {
		return nil, errors.New("store requires absolute directory")
	}
	if err := os.Mkdir(directory, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	info, err := os.Lstat(directory)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("store directory must be private")
	}
	parent, err := os.Open(filepath.Dir(directory))
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	if err := parent.Sync(); err != nil {
		return nil, err
	}
	return &FileStore{directory: directory}, nil
}

func (store *FileStore) path(operation string) string {
	return filepath.Join(store.directory, strings.TrimPrefix(Hash([]byte(operation)), "sha256:")+".json")
}

func (store *FileStore) Load(ctx context.Context, operation string) (Accepted, error) {
	var accepted Accepted
	if err := ctx.Err(); err != nil {
		return accepted, err
	}
	file, err := os.Open(store.path(operation))
	if err != nil {
		return accepted, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, 4*MaxBytes+1))
	if err != nil {
		return accepted, err
	}
	if len(raw) > 4*MaxBytes {
		return accepted, errors.New("retained receipt too large")
	}
	if err := decode(raw, &accepted); err != nil {
		return accepted, err
	}
	receipt, err := ParseReceipt(accepted.Expected, accepted.RawReceipt)
	if err != nil || !reflect.DeepEqual(receipt, accepted.Receipt) || accepted.Expected.OperationUID != operation || Hash(accepted.RawReceipt) != accepted.ReceiptSHA256 {
		return Accepted{}, errors.New("retained enrollment is corrupt")
	}
	return accepted, nil
}

func (store *FileStore) AcceptGuarded(ctx context.Context, expected Expected, raw []byte, guard AcceptanceGuard) (Accepted, error) {
	if guard == nil {
		return Accepted{}, errors.New("acceptance authority unavailable")
	}
	receipt, err := ParseReceipt(expected, raw)
	if err != nil {
		return Accepted{}, err
	}
	lock, err := os.OpenFile(filepath.Join(store.directory, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return Accepted{}, err
	}
	defer lock.Close()
	for {
		err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if err != unix.EWOULDBLOCK {
			return Accepted{}, err
		}
		select {
		case <-ctx.Done():
			return Accepted{}, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	defer unix.Flock(int(lock.Fd()), unix.LOCK_UN)
	checkedGuard := func(commit func() (Accepted, error)) (Accepted, error) {
		if err := ctx.Err(); err != nil {
			return Accepted{}, err
		}
		return guard(commit)
	}
	return store.acceptLocked(ctx, expected, receipt, raw, checkedGuard)
}

func (store *FileStore) acceptLocked(ctx context.Context, expected Expected, receipt Receipt, raw []byte, guard AcceptanceGuard) (Accepted, error) {
	prior, err := store.Load(ctx, expected.OperationUID)
	if err == nil {
		if prior.Expected != expected || !bytes.Equal(prior.RawReceipt, raw) {
			return Accepted{}, ErrConflict
		}
		return guard(func() (Accepted, error) {
			if err := store.syncDirectory(); err != nil {
				return Accepted{}, err
			}
			return prior, nil
		})
	}
	if !errors.Is(err, os.ErrNotExist) {
		return Accepted{}, err
	}
	accepted := Accepted{Expected: expected, Receipt: receipt, RawReceipt: append([]byte(nil), raw...), ReceiptSHA256: Hash(raw)}
	encoded, err := json.Marshal(accepted)
	if err != nil {
		return Accepted{}, err
	}
	file, err := os.CreateTemp(store.directory, ".receipt-")
	if err != nil {
		return Accepted{}, err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err = file.Write(encoded); err != nil {
		return Accepted{}, err
	}
	if err = file.Sync(); err != nil {
		return Accepted{}, err
	}
	if err = file.Close(); err != nil {
		return Accepted{}, err
	}
	return guard(func() (Accepted, error) {
		if err := os.Rename(file.Name(), store.path(expected.OperationUID)); err != nil {
			return Accepted{}, err
		}
		if err := store.syncDirectory(); err != nil {
			return Accepted{}, err
		}
		return accepted, nil
	})
}

func (store *FileStore) syncDirectory() error {
	directory, err := os.Open(store.directory)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}

type Handler struct {
	Store       Store
	Authorize   func(*http.Request) (Expected, error)
	CommitGuard func(*http.Request, Expected, func() (Accepted, error)) (Accepted, error)
}

type BearerAuthorizer struct {
	EndpointPath string
	Token        string
	Expected     Expected
	Current      func(context.Context, Expected) error
}

func (authorizer BearerAuthorizer) Authorize(request *http.Request) (Expected, error) {
	denied := errors.New("enrollment unauthorized")
	if request.TLS == nil || !noncePattern.MatchString(authorizer.Token) || authorizer.Current == nil || authorizer.EndpointPath != EnrollmentPathPrefix+strings.TrimPrefix(Hash([]byte(authorizer.Expected.OperationUID)), "sha256:")[:16] || request.URL.Path != authorizer.EndpointPath || request.URL.RawQuery != "" || len(request.Header.Values("Authorization")) != 1 {
		return Expected{}, denied
	}
	want := sha256.Sum256([]byte("Bearer " + authorizer.Token))
	got := sha256.Sum256([]byte(request.Header.Get("Authorization")))
	if subtle.ConstantTimeCompare(want[:], got[:]) != 1 {
		return Expected{}, denied
	}
	if err := authorizer.Expected.Validate(); err != nil {
		return Expected{}, denied
	}
	if err := authorizer.Current(request.Context(), authorizer.Expected); err != nil {
		return Expected{}, denied
	}
	return authorizer.Expected, nil
}

func (handler Handler) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Cache-Control", "no-store")
	if request.Method != http.MethodPost {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if request.TLS == nil || handler.Store == nil || handler.Authorize == nil || handler.CommitGuard == nil {
		http.Error(writer, "enrollment unavailable", http.StatusServiceUnavailable)
		return
	}
	expected, err := handler.Authorize(request)
	if err != nil || expected.Validate() != nil {
		http.Error(writer, "enrollment unauthorized", http.StatusUnauthorized)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, MaxBytes))
	if err != nil {
		http.Error(writer, "invalid receipt", http.StatusBadRequest)
		return
	}
	if _, err := ParseReceipt(expected, raw); err != nil {
		http.Error(writer, "invalid receipt", http.StatusBadRequest)
		return
	}
	guarded, ok := handler.Store.(GuardedStore)
	if !ok {
		http.Error(writer, "serialized enrollment unavailable", http.StatusServiceUnavailable)
		return
	}
	accepted, err := guarded.AcceptGuarded(request.Context(), expected, raw, func(commit func() (Accepted, error)) (Accepted, error) {
		revalidate := func() (Accepted, error) {
			current, err := handler.Authorize(request)
			if err != nil || current != expected {
				return Accepted{}, errors.New("enrollment authority changed")
			}
			return commit()
		}
		if handler.CommitGuard != nil {
			return handler.CommitGuard(request, expected, revalidate)
		}
		return revalidate()
	})
	if errors.Is(err, ErrConflict) {
		http.Error(writer, "enrollment conflict", http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(writer, "enrollment not acknowledged", http.StatusServiceUnavailable)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(writer).Encode(Ack{Schema: AckSchema, OperationUID: expected.OperationUID, InstallationIncarnation: expected.InstallationIncarnation, ReceiptSHA256: accepted.ReceiptSHA256, Durable: true})
}

func PrivateFile(path string, limit int64) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, errors.New("cannot open private input")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("input must be a private regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("private input exceeds size limit")
	}
	return raw, nil
}
