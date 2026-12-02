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
)

type MemberEnrollment struct {
	JournalUID          string         `json:"journalUID,omitempty"`
	Binding             MemberBinding  `json:"binding"`
	Target              redfish.Target `json:"target"`
	CredentialNamespace string         `json:"credentialNamespace"`
	CredentialUID       string         `json:"credentialUID"`
	Pin                 string         `json:"approvedPin"`
	JournalSHA256       string         `json:"reviewedJournalSHA256"`
	TCPGateway          string         `json:"tcpGateway,omitempty"`
}

func (entry MemberEnrollment) AcceptsSnapshot(a Assignment) bool {
	snapshot := a.Snapshot
	optional := a.Operation.Kind == "DeviceRecovery"
	return (optional && snapshot.BMCEndpoint == "" || snapshot.BMCEndpoint == entry.Target.Endpoint) && (optional && snapshot.SystemUUID == "" || strings.EqualFold(snapshot.SystemUUID, entry.Target.SystemUUID)) && (optional && snapshot.BMCPublicKeySHA256 == "" || snapshot.BMCPublicKeySHA256 == entry.Pin) && (snapshot.Extra[custody.SnapshotSystemID] == "" || snapshot.Extra[custody.SnapshotSystemID] == entry.Target.SystemID)
}

func (entry MemberEnrollment) validate() error {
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
	if invalidScope || invalidBMC || invalidCredential || digestErr != nil || len(digest) != sha256.Size {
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
	var entry MemberEnrollment
	decoder := json.NewDecoder(input)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&entry) != nil || decoder.Decode(new(any)) != io.EOF {
		return entry, errors.New("invalid enrollment JSON")
	}
	return entry, entry.validate()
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
	seen := map[string]bool{}
	for _, entry := range entries {
		if err := entry.validate(); err != nil {
			return nil, err
		}
		for _, key := range []string{"device:" + entry.Binding.Device, "uid:" + entry.Binding.UID, "system:" + entry.Target.SystemUUID, "bmc:" + entry.Target.Endpoint + "/" + entry.Target.SystemID, "credential:" + entry.CredentialUID} {
			if seen[key] {
				return nil, errors.New("conflicting owner enrollment")
			}
			seen[key] = true
		}
	}
	return entries, nil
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
	return confirmMember(context.Background(), nil, directory, root, entry)
}

func ConfirmJournalMember(ctx context.Context, api dynamic.ResourceInterface, directory, root string, entry MemberEnrollment) error {
	if api == nil {
		return errors.New("journal API required")
	}
	return confirmMember(ctx, api, directory, root, entry)
}

func confirmMember(ctx context.Context, api dynamic.ResourceInterface, directory, root string, entry MemberEnrollment) error {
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
	entries, err := readLedger(directory)
	if err != nil {
		return err
	}
	for _, old := range entries {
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
	if err := unix.Flock(int(publication.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	return writeAtomic(directory, "confirmed.json", append(entries, entry))
}
