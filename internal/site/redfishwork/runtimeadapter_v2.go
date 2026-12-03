package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	v2 "go.datum.net/fleet/internal/runtimeproofv2"
	"go.datum.net/fleet/internal/site"
	"golang.org/x/crypto/ssh"
)

type RuntimeAdapterV2 struct {
	Store    *site.Store
	Receipts v2.Store
	Current  func(context.Context, site.Assignment) error
	Signer   ssh.Signer
}

func (adapter RuntimeAdapterV2) current(ctx context.Context, assignment site.Assignment) error {
	if adapter.Store == nil || adapter.Current == nil || ctx.Err() != nil || !adapter.Store.Now().Before(assignment.Deadline) {
		return errors.New("runtime v2 authority unavailable or expired")
	}
	if err := adapter.Current(ctx, assignment); err != nil {
		return err
	}
	fence, _, err := adapter.Store.Peek(assignment.Device)
	if err != nil || fence != assignment.Fence || ctx.Err() != nil || !adapter.Store.Now().Before(assignment.Deadline) {
		return errors.New("runtime v2 authority changed")
	}
	return nil
}

func (adapter RuntimeAdapterV2) Retain(ctx context.Context, assignment site.Assignment) error {
	if _, _, err := RuntimeExpectedV2(assignment); err != nil {
		return err
	}
	if adapter.Store == nil || adapter.Current == nil {
		return errors.New("runtime v2 retention authority unavailable")
	}
	return adapter.Store.RetainRecord(assignment.Device, assignment.Fence, runtimeAdmissionsV2, assignment.Key(), assignment, func() error {
		var legacy site.Assignment
		found, err := adapter.Store.GetRecord(assignment.Device, runtimeAdmissionsLegacyV3, assignment.Key(), &legacy)
		if err != nil || found {
			return errors.New("runtime v2 legacy admission requires explicit recovery")
		}
		return adapter.current(ctx, assignment)
	})
}

func (adapter RuntimeAdapterV2) accepted(ctx context.Context, assignment site.Assignment) (v2.Accepted, v2.Config, error) {
	expected, config, err := RuntimeExpectedV2(assignment)
	if err != nil {
		return v2.Accepted{}, config, err
	}
	if adapter.Receipts == nil {
		return v2.Accepted{}, config, errors.New("runtime v2 receipt store unavailable")
	}
	if err := adapter.current(ctx, assignment); err != nil {
		return v2.Accepted{}, config, err
	}
	var retained site.Assignment
	found, err := adapter.Store.GetRecord(assignment.Device, runtimeAdmissionsV2, assignment.Key(), &retained)
	want, wantErr := assignment.Digest()
	actual, actualErr := retained.Digest()
	if err != nil || !found || wantErr != nil || actualErr != nil || actual != want {
		return v2.Accepted{}, config, errors.New("runtime v2 admission not retained")
	}
	accepted, err := adapter.Receipts.Load(ctx, expected.OperationUID)
	if err != nil {
		return v2.Accepted{}, config, err
	}
	receipt, err := v2.ParseReceipt(expected, accepted.RawReceipt)
	if err != nil || accepted.Expected != expected || !reflect.DeepEqual(receipt, accepted.Receipt) || v2.Hash(accepted.RawReceipt) != accepted.ReceiptSHA256 {
		return v2.Accepted{}, config, errors.New("runtime v2 receipt does not match retained admission")
	}
	return accepted, config, adapter.current(ctx, assignment)
}

func (adapter RuntimeAdapterV2) Installed(ctx context.Context, assignment site.Assignment) error {
	_, _, err := adapter.accepted(ctx, assignment)
	return err
}

func (adapter RuntimeAdapterV2) VerifyRuntime(ctx context.Context, assignment site.Assignment) error {
	accepted, config, err := adapter.accepted(ctx, assignment)
	if err != nil {
		return err
	}
	var spec ops.DeviceInstallationSpec
	if json.Unmarshal(assignment.Inputs, &spec) != nil || spec.RuntimeV2 == nil {
		return errors.New("runtime v2 proof target unavailable")
	}
	if _, err := v2.Verify(ctx, accepted, config, spec.RuntimeV2.ProofAddress, adapter.Signer); err != nil {
		return err
	}
	return adapter.current(ctx, assignment)
}
