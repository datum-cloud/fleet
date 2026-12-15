package hardwaretelemetryadmission

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

var ErrUnavailable = errors.New("hardware request admission unavailable")

// RetryAfter is how long a device gets no request after the store records that
// its BMC refused one or did not finish answering one. Then it admits a single
// request, and what that request meets decides again. One refused login per
// window stays far below the lockout limits of BMC accounts.
const RetryAfter = 10 * time.Minute

type State string

const (
	Allowed  State = "Allowed"
	Denied   State = "Denied"
	Unknown  State = "Unknown"
	InFlight State = "InFlight"
)

type Binding struct {
	ScopeID      string `json:"scope_id"`
	PhysicalUUID string `json:"physical_uuid"`
	BMCOrigin    string `json:"bmc_origin"`
	SPKISHA256   string `json:"spki_sha256"`
}

type Enrollment struct {
	Binding
	State State `json:"state"`
}

type record struct {
	Binding
	State       State  `json:"state"`
	Revision    uint64 `json:"revision"`
	InputDigest string `json:"input_digest,omitempty"`
	// BlockedAt is when this store recorded the outcome that blocks the
	// device, or when it sent a request still InFlight. A block without it was
	// enrolled by an operator, or written before the store kept the time, and
	// never ends by itself.
	BlockedAt time.Time `json:"blocked_at,omitzero"`
}

// blocked reports whether the record admits no request at now.
func (entry record) blocked(now time.Time) bool {
	switch entry.State {
	case Allowed:
		return false
	case Denied, Unknown:
		return entry.BlockedAt.IsZero() || now.Sub(entry.BlockedAt) < RetryAfter
	}
	return true
}

type snapshot struct {
	Version int               `json:"version"`
	StoreID string            `json:"store_id"`
	Records map[string]record `json:"records"`
}

type envelope struct {
	Payload json.RawMessage `json:"payload"`
	SHA256  string          `json:"sha256"`
}

type Store struct {
	// Now is the clock that times RetryAfter, time.Now when nil. Set it before
	// the first request.
	Now       func() time.Time
	mu        sync.Mutex
	cond      *sync.Cond
	directory string
	lock      *os.File
	state     snapshot
	last      []byte
	failed    bool
	closing   bool
	active    int
	persist   func([]byte) error
}

var opaqueID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
var uuid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var digest = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (binding Binding) Valid() bool {
	origin, err := url.Parse(binding.BMCOrigin)
	return err == nil && origin.Scheme == "https" && origin.Hostname() != "" && origin.User == nil && origin.Path == "" && origin.RawQuery == "" && !origin.ForceQuery && origin.Fragment == "" && origin.Opaque == "" && binding.BMCOrigin == "https://"+origin.Host && origin.Host == strings.ToLower(origin.Host) && !strings.ContainsAny(origin.Host, "\\%") && digest.MatchString(binding.SPKISHA256) && opaqueID.MatchString(binding.ScopeID) && uuid.MatchString(binding.PhysicalUUID) && binding.PhysicalUUID != "00000000-0000-0000-0000-000000000000"
}

func locked(directory string) (*Store, error) {
	info, err := os.Lstat(directory)
	if err != nil || !filepath.IsAbs(directory) || !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, ErrUnavailable
	}
	file, err := os.Open(directory)
	if err != nil {
		return nil, ErrUnavailable
	}
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		file.Close()
		return nil, ErrUnavailable
	}
	store := &Store{directory: directory, lock: file}
	store.cond = sync.NewCond(&store.mu)
	store.persist = store.replace
	return store, nil
}

func Initialize(directory, storeID string, enrollments []Enrollment) error {
	store, err := locked(directory)
	if err != nil {
		return err
	}
	defer store.Close()
	if !opaqueID.MatchString(storeID) || len(enrollments) == 0 {
		return ErrUnavailable
	}
	if _, err := os.Lstat(filepath.Join(directory, "state.json")); !os.IsNotExist(err) {
		return ErrUnavailable
	}
	store.state = snapshot{Version: 2, StoreID: storeID, Records: map[string]record{}}
	physical := map[string]bool{}
	origins := map[string]bool{}
	pins := map[string]bool{}
	for _, enrollment := range enrollments {
		if !enrollment.Binding.Valid() || physical[enrollment.PhysicalUUID] || origins[enrollment.BMCOrigin] || pins[enrollment.SPKISHA256] || store.state.Records[enrollment.ScopeID].Revision != 0 || (enrollment.State != Allowed && enrollment.State != Denied && enrollment.State != Unknown) {
			return ErrUnavailable
		}
		physical[enrollment.PhysicalUUID] = true
		origins[enrollment.BMCOrigin] = true
		pins[enrollment.SPKISHA256] = true
		store.state.Records[enrollment.ScopeID] = record{Binding: enrollment.Binding, State: enrollment.State, Revision: 1}
	}
	return store.save()
}

func Open(directory, expectedStoreID string) (*Store, error) {
	store, err := locked(directory)
	if err != nil {
		return nil, err
	}
	fail := func() (*Store, error) { store.Close(); return nil, ErrUnavailable }
	body, err := store.read()
	if err != nil || !opaqueID.MatchString(expectedStoreID) {
		return fail()
	}
	var encoded envelope
	if decode(body, &encoded) != nil || encoded.SHA256 != sum(encoded.Payload) || decode(encoded.Payload, &store.state) != nil || store.state.Version != 2 || store.state.StoreID != expectedStoreID || len(store.state.Records) == 0 {
		return fail()
	}
	physical := map[string]bool{}
	origins := map[string]bool{}
	pins := map[string]bool{}
	for scope, entry := range store.state.Records {
		if !entry.Binding.Valid() || scope != entry.ScopeID || physical[entry.PhysicalUUID] || origins[entry.BMCOrigin] || pins[entry.SPKISHA256] || entry.Revision == 0 || (entry.InputDigest != "" && !digest.MatchString(entry.InputDigest)) || (entry.State != Allowed && entry.State != Denied && entry.State != Unknown && entry.State != InFlight) || (entry.State == InFlight && entry.InputDigest == "") {
			return fail()
		}
		physical[entry.PhysicalUUID] = true
		origins[entry.BMCOrigin] = true
		pins[entry.SPKISHA256] = true
		// The exclusive lock proves that the process which sent this request
		// is gone, so its outcome is unknown.
		if entry.State == InFlight && !entry.BlockedAt.IsZero() {
			entry.State = Unknown
			store.state.Records[scope] = entry
		}
	}
	store.last = body
	return store, nil
}

func decode(body []byte, result any) error {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if decoder.Decode(result) != nil || decoder.Decode(new(any)) != io.EOF {
		return ErrUnavailable
	}
	return nil
}

func sum(body []byte) string {
	value := sha256.Sum256(body)
	return hex.EncodeToString(value[:])
}

func (store *Store) intact() bool {
	if store.failed || store.closing || store.lock == nil {
		return false
	}
	body, err := store.read()
	if err != nil || !bytes.Equal(body, store.last) {
		store.failed = true
		return false
	}
	return true
}

func (store *Store) read() ([]byte, error) {
	info, err := os.Lstat(store.directory)
	opened, openedErr := store.lock.Stat()
	if err != nil || openedErr != nil || !os.SameFile(info, opened) || !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, ErrUnavailable
	}
	filename := filepath.Join(store.directory, "state.json")
	info, err = os.Lstat(filename)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 16<<20 {
		return nil, ErrUnavailable
	}
	return os.ReadFile(filename)
}

func (store *Store) Validate(binding Binding) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	if !store.intact() || !binding.Valid() || store.state.Records[binding.ScopeID].Binding != binding {
		return ErrUnavailable
	}
	return nil
}

func (store *Store) now() time.Time {
	if store.Now != nil {
		return store.Now()
	}
	return time.Now()
}

// Denied reports whether the device's BMC refused a request and the store
// admits no other yet.
func (store *Store) Denied(binding Binding) bool {
	store.mu.Lock()
	defer store.mu.Unlock()
	entry := store.state.Records[binding.ScopeID]
	return entry.Binding == binding && entry.State == Denied && entry.blocked(store.now())
}

func (store *Store) Do(binding Binding, inputDigest string, client *http.Client, request *http.Request) (*http.Response, error) {
	if client == nil || request == nil || request.URL == nil || request.Method != http.MethodGet || request.Body != nil || request.Context().Err() != nil || !digest.MatchString(inputDigest) || request.URL.Scheme+"://"+request.URL.Host != binding.BMCOrigin || request.URL.User != nil || request.URL.Opaque != "" || (request.Host != "" && request.Host != request.URL.Host) {
		return nil, ErrUnavailable
	}
	inputs, err := json.Marshal(struct {
		Selected string
		Method   string
		URL      string
		Host     string
		Header   http.Header
	}{inputDigest, request.Method, request.URL.String(), request.Host, request.Header})
	if err != nil {
		return nil, ErrUnavailable
	}
	store.mu.Lock()
	entry := store.state.Records[binding.ScopeID]
	if !store.intact() || !binding.Valid() || entry.Binding != binding || entry.blocked(store.now()) || entry.Revision == ^uint64(0) {
		store.mu.Unlock()
		return nil, ErrUnavailable
	}
	if request.Context().Err() != nil {
		store.mu.Unlock()
		return nil, ErrUnavailable
	}
	entry.State, entry.InputDigest, entry.Revision, entry.BlockedAt = InFlight, sum(inputs), entry.Revision+1, store.now().UTC()
	store.state.Records[binding.ScopeID] = entry
	if store.save() != nil {
		store.mu.Unlock()
		return nil, ErrUnavailable
	}
	store.active++
	store.mu.Unlock()
	defer func() {
		store.mu.Lock()
		store.active--
		store.cond.Broadcast()
		store.mu.Unlock()
	}()
	selected := *client
	selected.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, requestErr := selected.Do(request)
	outcome := Unknown
	if requestErr == nil && response != nil && response.StatusCode >= 100 && response.StatusCode <= 599 {
		body, bodyErr := io.ReadAll(io.LimitReader(response.Body, (2<<20)+1))
		response.Body.Close()
		response.Body = io.NopCloser(bytes.NewReader(body))
		if bodyErr == nil && len(body) <= 2<<20 {
			outcome = Allowed
		}
		if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
			outcome = Denied
		}
	}
	store.mu.Lock()
	body, readErr := store.read()
	if readErr != nil || !bytes.Equal(body, store.last) {
		store.failed = true
	}
	entry.State, entry.BlockedAt = outcome, store.now().UTC()
	if outcome == Allowed {
		entry.BlockedAt = time.Time{}
	}
	store.state.Records[binding.ScopeID] = entry
	saveErr := store.save()
	store.mu.Unlock()
	if saveErr != nil || requestErr != nil || outcome == Unknown {
		if response != nil && response.Body != nil {
			response.Body.Close()
		}
		return nil, ErrUnavailable
	}
	return response, nil
}

func (store *Store) save() error {
	if store.failed {
		return ErrUnavailable
	}
	payload, err := json.Marshal(store.state)
	if err != nil {
		store.failed = true
		return ErrUnavailable
	}
	body, err := json.Marshal(envelope{Payload: payload, SHA256: sum(payload)})
	if err != nil || len(body) > 16<<20 || store.persist(body) != nil {
		store.failed = true
		return ErrUnavailable
	}
	store.last = body
	return nil
}

func (store *Store) replace(body []byte) error {
	file, err := os.CreateTemp(store.directory, ".state-*")
	if err != nil {
		return ErrUnavailable
	}
	name := file.Name()
	defer os.Remove(name)
	if _, err := file.Write(body); err != nil {
		file.Close()
		return ErrUnavailable
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return ErrUnavailable
	}
	if file.Close() != nil || os.Rename(name, filepath.Join(store.directory, "state.json")) != nil || store.lock.Sync() != nil {
		return ErrUnavailable
	}
	return nil
}

func (store *Store) Close() error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.closing = true
	for store.active != 0 {
		store.cond.Wait()
	}
	if store.lock == nil {
		return nil
	}
	err := store.lock.Close()
	store.lock = nil
	if err != nil {
		return ErrUnavailable
	}
	return nil
}
