package site

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
	"golang.org/x/sys/unix"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
	strictjson "sigs.k8s.io/json"
)

type MemberEnrollment struct {
	JournalUID          string         `json:"journalUID,omitempty"`
	Binding             MemberBinding  `json:"binding"`
	Target              redfish.Target `json:"target"`
	CredentialNamespace string         `json:"credentialNamespace"`
	CredentialName      string         `json:"credentialName,omitempty"`
	CredentialUID       string         `json:"credentialUID"`
	Pin                 string         `json:"approvedPin"`
	JournalSHA256       string         `json:"reviewedJournalSHA256,omitempty"`
	FirstUse            FirstUse       `json:"firstUse,omitzero"`
	TCPGateway          string         `json:"tcpGateway,omitempty"`
	SSH                 SSHEnrollment  `json:"ssh,omitzero"`
}

func (entry MemberEnrollment) AcceptsSnapshot(a Assignment) bool {
	if _, obsolete := a.Snapshot.Extra[custody.LegacyRunningHostApprovalUIDKey]; obsolete {
		return false
	}
	if _, bound := a.Snapshot.Extra[custody.RunningHostAuthorityUIDKey]; bound {
		return false
	}
	snapshot := a.Snapshot
	optional := a.Operation.Kind == "DeviceRecovery"
	return (optional && snapshot.BMCEndpoint == "" || snapshot.BMCEndpoint == entry.Target.Endpoint) && (optional && snapshot.SystemUUID == "" || strings.EqualFold(snapshot.SystemUUID, entry.Target.SystemUUID)) && (optional && snapshot.BMCPublicKeySHA256 == "" || snapshot.BMCPublicKeySHA256 == entry.Pin) && (snapshot.Extra[custody.SnapshotSystemID] == "" || snapshot.Extra[custody.SnapshotSystemID] == entry.Target.SystemID)
}

func (entry MemberEnrollment) validate() error {
	return entry.validateDecision(false)
}

func (entry MemberEnrollment) validateDecision(discover bool) error {
	if entry.SSH != (SSHEnrollment{}) && !entry.SSH.valid(entry) {
		return errors.New("invalid SSH enrollment")
	}
	if entry.TCPGateway != "" {
		if err := redfish.ValidateTCPGateway(entry.TCPGateway); err != nil {
			return err
		}
	}
	binding := entry.Binding
	ns, name, _ := strings.Cut(binding.Device, "/")
	endpoint, err := redfish.ParseEndpoint(entry.Target.Endpoint)
	pin, pinErr := redfish.ParsePin(entry.Pin)
	system, uuidErr := uuid.Parse(entry.Target.SystemUUID)
	digest, digestErr := hex.DecodeString(entry.JournalSHA256)
	invalidScope := binding.EnrollmentID != "" || len(validation.IsDNS1123Label(ns)) != 0 || len(validation.IsDNS1123Subdomain(name)) != 0 || binding.Cell == "" || binding.Project == "" || binding.UID == ""
	invalidBMC := entry.Target.Device != binding.Device || err != nil || endpoint != entry.Target.Endpoint || !strings.HasPrefix(endpoint, "https://") || len(validation.IsDNS1123Subdomain(strings.ToLower(entry.Target.SystemID))) != 0 || uuidErr != nil || system == uuid.Nil || system.String() != entry.Target.SystemUUID || entry.Target.Console != "" || entry.Target.DiskBytes != 0
	invalidCredential := pinErr != nil || pin != entry.Pin || len(validation.IsDNS1123Label(entry.CredentialNamespace)) != 0 || entry.CredentialUID == ""
	if entry.CredentialName != "" && len(validation.IsDNS1123Subdomain(entry.CredentialName)) != 0 {
		invalidCredential = true
	}
	if discover {
		invalidCredential = pinErr != nil || pin != entry.Pin || !entry.FirstUse.valid() || entry.CredentialName != "" || entry.CredentialNamespace != "" || entry.CredentialUID != ""
	}
	validHistory := digestErr == nil && len(digest) == sha256.Size
	if entry.FirstUse != (FirstUse{}) {
		validHistory = entry.JournalSHA256 == "" && entry.FirstUse.valid()
	}
	if invalidScope || invalidBMC || invalidCredential || !validHistory {
		return errors.New("invalid owner enrollment decision")
	}
	return nil
}

func (entry MemberEnrollment) RetainedBinding() MemberBinding {
	data, _ := json.Marshal(entry)
	binding := entry.Binding
	binding.EnrollmentID = journalDigest(data)
	return binding
}

func journalDigest(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }

func ParseMemberDecision(input io.Reader) (MemberEnrollment, error) {
	return parseMemberDecision(input, false)
}

func ParseDiscoveryDecision(input io.Reader) (MemberEnrollment, error) {
	return parseMemberDecision(input, true)
}

func parseMemberDecision(input io.Reader, discover bool) (MemberEnrollment, error) {
	var entry MemberEnrollment
	data, err := io.ReadAll(io.LimitReader(input, 65537))
	if err != nil || len(data) > 65536 {
		return entry, errors.New("invalid enrollment input")
	}
	if violations, err := strictjson.UnmarshalStrict(data, &entry); err != nil || len(violations) != 0 {
		return entry, errors.New("invalid enrollment JSON")
	}
	return entry, entry.validateDecision(discover)
}

// The owner provisions an empty [] ledger once. Missing ledgers are not initialized.
func readLedger(directory string) ([]MemberEnrollment, error) {
	data, err := os.ReadFile(filepath.Join(directory, "confirmed.json"))
	if err != nil {
		return nil, err
	}
	var entries []MemberEnrollment
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&entries) != nil || entries == nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid owner ledger")
	}
	return entries, validateLedgerEntries(entries)
}

func validateLedgerEntries(entries []MemberEnrollment) error {
	seen := map[string]bool{}
	hasSSH, bmcInSSHNamespace := false, false
	for _, entry := range entries {
		hasSSH = hasSSH || entry.SSH != (SSHEnrollment{})
		bmcInSSHNamespace = bmcInSSHNamespace || entry.CredentialNamespace == SSHNamespace
		if hasSSH && bmcInSSHNamespace {
			return errors.New("SSH credentials require a separate namespace")
		}
		if entry.SSH != (SSHEnrollment{}) && entry.JournalUID == "" {
			return errors.New("SSH enrollment requires pinned journal")
		}
		if entry.FirstUse != (FirstUse{}) && entry.JournalUID == "" {
			return errors.New("first-use enrollment missing pinned journal UID")
		}
		if err := entry.validate(); err != nil {
			return err
		}
		keys := []string{"device:" + entry.Binding.Device, "uid:" + entry.Binding.UID, "system:" + entry.Target.SystemUUID, "bmc:" + entry.Target.Endpoint + "/" + entry.Target.SystemID, "credential:" + entry.CredentialUID}
		if entry.SSH != (SSHEnrollment{}) {
			keys = append(keys, "credential:"+entry.SSH.UID, "ssh-name:"+entry.SSH.Name, "ssh-endpoint:"+entry.SSH.Endpoint, "ssh-key:"+entry.SSH.KeyFingerprint, "ssh-host:"+entry.SSH.HostFingerprint)
		}
		for _, key := range keys {
			if seen[key] {
				return errors.New("conflicting owner enrollment")
			}
			seen[key] = true
		}
	}
	return nil
}

func SelectMember(directory, root, project, cell, device string) (MemberEnrollment, *Store, error) {
	return selectMember(directory, root, project, cell, device, nil)
}

func selectMember(directory, root, project, cell, device string, open func(MemberEnrollment) (*Store, error)) (MemberEnrollment, *Store, error) {
	if err := separateMemberTrees(directory, root); err != nil {
		return MemberEnrollment{}, nil, err
	}
	entries, err := readLedger(directory)
	if err != nil {
		return MemberEnrollment{}, nil, err
	}
	for _, entry := range entries {
		if entry.Binding.Project == project && entry.Binding.Cell == cell && entry.Binding.Device == device {
			if open != nil {
				store, err := open(entry)
				return entry, store, err
			}
			if entry.JournalUID != "" {
				return entry, nil, errors.New("Kubernetes journal required")
			}
			store, err := OpenRetainedStore(root, entry.RetainedBinding())
			if err == nil {
				store.memberLedger = directory
			}
			return entry, store, err
		}
	}
	return MemberEnrollment{}, nil, errors.New("member not confirmed for project and cell")
}

// WithPublishedMember orders a read-only issuer decision against owner publication.
// It never opens, creates, or updates the worker's journal.
var ErrNoPublishedMember = errors.New("no current owner decision")

func WithPublishedMember(directory, project, cell, device string, decide func(MemberEnrollment) error) error {
	return WithPublishedMembers(directory, project, cell, func(entries map[string]MemberEnrollment) error {
		entry, found := entries[device]
		if !found {
			return ErrNoPublishedMember
		}
		return decide(entry)
	})
}

func WithPublishedMembers(directory, project, cell string, decide func(map[string]MemberEnrollment) error) error {
	lock, err := os.Open(filepath.Join(directory, "owner.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_SH); err != nil {
		return err
	}
	entries, err := readLedger(directory)
	if err != nil {
		return err
	}
	selected := make(map[string]MemberEnrollment)
	for _, entry := range entries {
		if entry.Binding.Project == project && entry.Binding.Cell == cell {
			selected[entry.Binding.Device] = entry
		}
	}
	return decide(selected)
}

func (s *Store) RevalidateMember(directory string, expected MemberEnrollment) error {
	if !s.BoundTo(expected.RetainedBinding()) || s.memberLedger != directory {
		return errors.New("member store does not match enrollment")
	}
	binding := expected.Binding
	if s.remote != nil {
		entries, err := readLedger(directory)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry == expected {
				_, _, err = s.Peek(binding.Device)
				return err
			}
		}
		return errors.New("member enrollment changed")
	}
	current, _, err := SelectMember(directory, s.root, binding.Project, binding.Cell, binding.Device)
	if err != nil {
		return err
	}
	if current != expected {
		return errors.New("member enrollment changed")
	}
	return nil
}

func separateMemberTrees(directory, root string) error {
	for _, pair := range [][2]string{{directory, root}, {root, directory}} {
		path, other := pair[0], pair[1]
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == other || strings.HasPrefix(other, path+string(filepath.Separator)) {
			return errors.New("separate absolute ledger and journal trees required")
		}
		ancestor, err := os.Stat(path)
		if err != nil {
			return err
		}
		resolved, err := filepath.EvalSymlinks(other)
		if err != nil {
			return err
		}
		for current := resolved; ; current = filepath.Dir(current) {
			info, err := os.Stat(current)
			if err != nil {
				return err
			}
			if os.SameFile(ancestor, info) {
				return errors.New("ledger and journal trees overlap")
			}
			if filepath.Dir(current) == current {
				break
			}
		}
	}
	return nil
}

// ConfirmMember is an offline owner transition, never invoked by the worker.
func ConfirmMember(directory, root string, entry MemberEnrollment) error {
	return confirmMember(context.Background(), nil, nil, directory, root, entry)
}

func ConfirmJournalMember(ctx context.Context, api dynamic.ResourceInterface, directory, root string, entry MemberEnrollment) error {
	if api == nil {
		return errors.New("journal API required")
	}
	return confirmMember(ctx, api, nil, directory, root, entry)
}

func BootstrapJournalMember(ctx context.Context, api dynamic.ResourceInterface, fleet client.Reader, directory, root string, entry MemberEnrollment) error {
	if api == nil || fleet == nil || !entry.FirstUse.valid() {
		return errors.New("first-use attestation and both APIs required")
	}
	return confirmMember(ctx, api, fleet, directory, root, entry)
}

func confirmMember(ctx context.Context, api dynamic.ResourceInterface, fleet client.Reader, directory, root string, entry MemberEnrollment) error {
	if entry.CredentialName != "" {
		return errors.New("named credential requires verified discovery")
	}
	return confirmResolvedMember(ctx, api, fleet, nil, directory, root, entry)
}

func confirmResolvedMember(ctx context.Context, api dynamic.ResourceInterface, fleet, credentials client.Reader, directory, root string, entry MemberEnrollment) error {
	if entry.SSH != (SSHEnrollment{}) && api == nil {
		return errors.New("SSH requires Kubernetes journal enrollment")
	}
	if fleet == nil && entry.FirstUse != (FirstUse{}) {
		return errors.New("first-use decision requires explicit bootstrap")
	}
	if entry.JournalUID != "" {
		return errors.New("journal UID must come from owner creation")
	}
	if err := entry.validate(); err != nil {
		return err
	}
	if err := separateMemberTrees(directory, root); err != nil {
		return err
	}
	info, err := os.Lstat(directory)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("owner-only ledger directory required")
	}
	lock, err := os.OpenFile(filepath.Join(directory, "transition.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	publication, err := os.OpenFile(filepath.Join(directory, "owner.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer publication.Close()
	pending := filepath.Join(directory, "first-use-pending.json")
	if _, err := os.Lstat(pending); !errors.Is(err, os.ErrNotExist) {
		return errors.New("cannot exclude an interrupted first-use transition; owner review required")
	}
	entries, err := readLedger(directory)
	if err != nil {
		return err
	}
	for _, old := range entries {
		if entry.SSH.conflicts(old) || old.SSH.conflicts(entry) || entry.SSH != (SSHEnrollment{}) && old.SSH != (SSHEnrollment{}) && (entry.SSH.Name == old.SSH.Name || entry.SSH.UID == old.SSH.UID || entry.SSH.KeyFingerprint == old.SSH.KeyFingerprint || entry.SSH.Endpoint == old.SSH.Endpoint || entry.SSH.HostFingerprint == old.SSH.HostFingerprint) {
			return errors.New("conflicting SSH enrollment")
		}
		if old == entry {
			if api != nil {
				return errors.New("legacy enrollment requires an explicit migration")
			}
			_, err := OpenRetainedStore(root, entry.RetainedBinding())
			return err
		}
		if old.Binding.Device == entry.Binding.Device || old.Binding.UID == entry.Binding.UID || old.Target.SystemUUID == entry.Target.SystemUUID || old.Target.Endpoint == entry.Target.Endpoint && old.Target.SystemID == entry.Target.SystemID || old.CredentialUID == entry.CredentialUID {
			return errors.New("enrollment conflicts with retained decision")
		}
	}
	publish := func(entry MemberEnrollment) error {
		if err := unix.Flock(int(publication.Fd()), unix.LOCK_EX); err != nil {
			return err
		}
		return writeAtomic(directory, "confirmed.json", append(entries, entry))
	}
	if fleet != nil {
		entry, err = bootstrapJournal(ctx, api, fleet, credentials, directory, root, entry)
		if err != nil {
			return err
		}
		if err := publish(entry); err != nil {
			return err
		}
		return os.Remove(pending)
	}
	binding := entry.RetainedBinding()
	store, err := OpenRetainedStore(root, entry.Binding)
	if err != nil {
		return err
	}
	guard, err := store.tryRunLock(entry.Binding.Device)
	if err != nil {
		return err
	}
	if guard == nil {
		return errors.New("worker still holds the reviewed device")
	}
	defer guard.release()
	err = store.locked(entry.Binding.Device, func(state *deviceState) (bool, error) {
		files, err := os.ReadDir(store.deviceDir(entry.Binding.Device))
		if err != nil {
			return false, err
		}
		for _, file := range files {
			switch file.Name() {
			case "run.lock", "state.lock", "state.json":
			default:
				return false, errors.New("device has other retained records; explicit migration required")
			}
		}
		data, err := os.ReadFile(filepath.Join(store.deviceDir(entry.Binding.Device), "state.json"))
		if err != nil {
			return false, err
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		var known deviceState
		if decoder.Decode(&known) != nil || journalDigest(data) != entry.JournalSHA256 || state.Stopped != state.Fence || state.Admission != nil || len(state.Journal) != 0 || state.RecoveryDigest != "" {
			return false, errors.New("journal changed or has operation history; explicit migration required")
		}
		state.Binding = &binding
		if api != nil {
			if state.Fence != 0 || state.Identity != nil || state.Claim != "" || state.Finished {
				return false, errors.New("only reviewed virgin history can initialize a journal")
			}
			initialized, err := initializeJournal(ctx, api, entry)
			if err != nil {
				return false, err
			}
			entry = initialized
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		return err
	}
	return publish(entry)
}
