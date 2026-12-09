package physicalbind

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/registration"
	authentication "k8s.io/api/authentication/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const bindDecisionLifetime = 5 * time.Minute
const journalNamespace = "fleet-bind-journal"

type Journal struct {
	Verifier
	now func() time.Time
}

type IntentKey struct {
	Provider, Consumer controller.ProjectIdentity
	MachineUID         types.UID
}

func (key IntentKey) name(kind string) string {
	data, _ := json.Marshal(key)
	return fmt.Sprintf("bind-%s-v1-%x", kind, sha256.Sum256(data))
}

func (journal Journal) storage(ctx context.Context, key IntentKey) (client.Client, error) {
	if key.Provider != journal.Provider || !key.Consumer.Valid() || key.Provider.AuthorityID != key.Consumer.AuthorityID || key.Consumer.UID == key.Provider.UID || key.Consumer.RouteName == key.Provider.RouteName || key.MachineUID == "" {
		return nil, errors.New("invalid provider journal scope")
	}
	project, err := journal.project(ctx, key.Provider)
	return project.Client, err
}

func readBindEntry(ctx context.Context, api client.Reader, key client.ObjectKey) (string, error) {
	var entry core.ConfigMap
	if err := api.Get(ctx, key, &entry); err != nil {
		return "", err
	}
	if client.ObjectKeyFromObject(&entry) != key || entry.Immutable == nil || !*entry.Immutable || entry.DeletionTimestamp != nil || len(entry.OwnerReferences) != 0 || len(entry.Data) != 1 || len(entry.BinaryData) != 0 || entry.Data["record.json"] == "" {
		return "", errors.New("invalid immutable bind journal entry")
	}
	return entry.Data["record.json"], nil
}

func retainBindEntry(ctx context.Context, api client.Client, key client.ObjectKey, record any) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	entry := core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}, Immutable: ptr.To(true), Data: map[string]string{"record.json": string(data)}}
	createErr := api.Create(ctx, &entry)
	got, readErr := readBindEntry(ctx, api, key)
	if readErr != nil {
		return errors.Join(createErr, readErr)
	}
	if got != string(data) {
		return errors.New("bind intent already retains a different decision")
	}
	return nil
}

func (journal Journal) validTime(created time.Time) error {
	now := time.Now()
	if journal.now != nil {
		now = journal.now()
	}
	if created.IsZero() || now.Before(created) || !now.Before(created.Add(bindDecisionLifetime)) {
		return errors.New("bind decision outside its validity interval")
	}
	return nil
}

func (journal Journal) Capture(ctx context.Context, review *registration.Handler, request admission.Request) error {
	if review == nil {
		return errors.New("missing create reviewer")
	}
	decision, err := review.ReviewMachineCreate(ctx, request)
	if err != nil {
		return err
	}
	if err := journal.validTime(decision.CreatedAt); err != nil {
		return err
	}
	key := IntentKey{journal.Provider, decision.Consumer, decision.MachineUID}
	api, err := journal.storage(ctx, key)
	if err != nil {
		return err
	}
	return retainBindEntry(ctx, api, client.ObjectKey{Namespace: journalNamespace, Name: key.name("create")}, decision)
}

type bindSelection struct {
	Decision    registration.MachineCreateDecision
	Reservation ReservationIntent
	Inputs      Inputs
}

type ReservationIntent struct {
	Consumer controller.ProjectIdentity
	Capacity ObjectPin
}

func (journal Journal) decision(ctx context.Context, api client.Reader, key IntentKey) (registration.MachineCreateDecision, error) {
	var decision registration.MachineCreateDecision
	data, err := readBindEntry(ctx, api, client.ObjectKey{Namespace: journalNamespace, Name: key.name("create")})
	if err != nil {
		return decision, err
	}
	if err := json.Unmarshal([]byte(data), &decision); err != nil {
		return decision, err
	}
	if decision.Consumer != key.Consumer || decision.MachineUID != key.MachineUID || decision.RequestUID == "" || decision.Name == "" || decision.Namespace == "" || decision.EntitlementUID == "" || decision.Creator.UID == "" || decision.Creator.Username == "" || len(decision.SpecDigest) != 64 {
		return decision, errors.New("create decision does not identify this intent")
	}
	return decision, journal.validTime(decision.CreatedAt)
}

func (journal Journal) checkSelection(ctx context.Context, selection bindSelection, actor authentication.UserInfo) error {
	pin, decision := selection.Inputs, selection.Decision
	if selection.Reservation.Capacity != pin.Capacity || selection.Reservation.Consumer != decision.Consumer || decision.Consumer != pin.Consumer || decision.MachineUID != pin.Machine.UID || decision.Namespace != pin.Machine.Namespace || decision.Name != pin.Machine.Name || decision.EntitlementUID != pin.EntitlementUID || decision.Creator.Username != actor.Username || decision.Creator.UID != actor.UID {
		return errors.New("selection does not match the admitted Machine and reservation owner")
	}
	project, err := journal.project(ctx, pin.Consumer)
	if err != nil {
		return err
	}
	var machine metal.Machine
	if err := pin.Machine.read(ctx, project.Client, &machine); err != nil {
		return err
	}
	digest, err := registration.MachineSpecDigest(machine.Spec)
	if err != nil {
		return err
	}
	if digest != decision.SpecDigest || !machine.CreationTimestamp.Time.Equal(decision.CreatedAt) {
		return errors.New("live Machine differs from create decision")
	}
	if err := journal.Check(ctx, pin, actor); err != nil {
		return err
	}
	return journal.validTime(decision.CreatedAt)
}

func (journal Journal) RetainSelection(ctx context.Context, pin Inputs, actor authentication.UserInfo) error {
	key := IntentKey{pin.Provider, pin.Consumer, pin.Machine.UID}
	api, err := journal.storage(ctx, key)
	if err != nil {
		return err
	}
	decision, err := journal.decision(ctx, api, key)
	if err != nil {
		return err
	}
	selection := bindSelection{decision, ReservationIntent{Consumer: pin.Consumer, Capacity: pin.Capacity}, pin}
	if err := journal.checkSelection(ctx, selection, actor); err != nil {
		return err
	}
	return retainBindEntry(ctx, api, client.ObjectKey{Namespace: journalNamespace, Name: key.name("selection")}, selection)
}

func (journal Journal) RecoverSelection(ctx context.Context, key IntentKey, actor authentication.UserInfo) (Inputs, error) {
	api, err := journal.storage(ctx, key)
	if err != nil {
		return Inputs{}, err
	}
	decision, err := journal.decision(ctx, api, key)
	if err != nil {
		return Inputs{}, err
	}
	data, err := readBindEntry(ctx, api, client.ObjectKey{Namespace: journalNamespace, Name: key.name("selection")})
	if err != nil {
		return Inputs{}, err
	}
	var selection bindSelection
	if err := json.Unmarshal([]byte(data), &selection); err != nil {
		return Inputs{}, err
	}
	if selection.Decision != decision || selection.Inputs.Provider != key.Provider {
		return Inputs{}, errors.New("selection refers to another create decision")
	}
	if err := journal.checkSelection(ctx, selection, actor); err != nil {
		return Inputs{}, err
	}
	return selection.Inputs, nil
}
