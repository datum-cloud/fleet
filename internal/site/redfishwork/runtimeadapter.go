package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/bootnet"
	"go.datum.net/fleet/internal/runtimeproof"
	"go.datum.net/fleet/internal/site"
	"golang.org/x/crypto/ssh"
)

type RuntimeNetworkOwner interface {
	Transition(context.Context, *site.Work, ops.RuntimeNetworkInput) (NetworkTransitionReceipt, error)
	ObserveTransition(context.Context, *site.Work, ops.RuntimeNetworkInput) (NetworkTransitionReceipt, error)
}

type RuntimeAdapter struct {
	Receipts     runtimeproof.Store
	Signer       ssh.Signer
	NetworkOwner RuntimeNetworkOwner
	Current      func(context.Context, site.Assignment) error
}

func RuntimeExpected(assignment site.Assignment) (runtimeproof.Expected, error) {
	var spec ops.DeviceInstallationSpec
	if assignment.Operation.Kind != "DeviceInstallation" || assignment.Fence < 1 || json.Unmarshal(assignment.Inputs, &spec) != nil || spec.RuntimeNetwork == nil || spec.BootInterface != spec.RuntimeNetwork.Interface {
		return runtimeproof.Expected{}, errors.New("runtime enrollment requires immutable installation inputs")
	}
	mac, ok := bootnet.NormalizeMAC(assignment.Snapshot.BootMACAddress)
	if !ok {
		return runtimeproof.Expected{}, errors.New("runtime enrollment requires admitted boot MAC")
	}
	input := spec.RuntimeNetwork
	expected := runtimeproof.Expected{OperationUID: assignment.Key(), Fence: strconv.FormatInt(assignment.Fence, 10), InstallationIncarnation: input.InstallationIncarnation, ImageDigest: spec.Image.Digest, ConfigDigest: input.ConfigDigest, Disk: input.Disk, NICMAC: mac, Firmware: input.Firmware}
	return expected, expected.Validate()
}

func (adapter RuntimeAdapter) Prepare(ctx context.Context, work *site.Work) error {
	if adapter.Receipts == nil || adapter.Signer == nil || adapter.NetworkOwner == nil || adapter.Current == nil {
		return errors.New("runtime handoff requires receipt store, verifier signer and implemented network owner")
	}
	if _, err := RuntimeExpected(work.Assignment); err != nil {
		return err
	}
	if err := adapter.Current(ctx, work.Assignment); err != nil {
		return err
	}
	var prior site.Assignment
	found, err := work.Store().GetRecord(work.Device, "runtime-admissions", work.Key(), &prior)
	if err != nil {
		return err
	}
	if found {
		previous, err := prior.Digest()
		current, currentErr := work.Assignment.Digest()
		if err != nil || currentErr != nil || previous != current {
			return errors.New("runtime admission conflicts with retained work")
		}
	}
	return work.Store().PutRecord(work.Device, work.Fence, "runtime-admissions", work.Key(), work.Assignment)
}

func (adapter RuntimeAdapter) accepted(ctx context.Context, work *site.Work) (runtimeproof.Accepted, error) {
	if adapter.Receipts == nil || adapter.Current == nil {
		return runtimeproof.Accepted{}, errors.New("runtime receipt store unavailable")
	}
	expected, err := RuntimeExpected(work.Assignment)
	if err != nil {
		return runtimeproof.Accepted{}, err
	}
	if err := adapter.Current(ctx, work.Assignment); err != nil {
		return runtimeproof.Accepted{}, err
	}
	fence, _, err := work.Store().Peek(work.Device)
	if err != nil || fence != work.Fence {
		return runtimeproof.Accepted{}, site.ErrStaleFence
	}
	accepted, err := adapter.Receipts.Load(ctx, expected.OperationUID)
	if err != nil {
		return runtimeproof.Accepted{}, err
	}
	if accepted.Expected != expected {
		return runtimeproof.Accepted{}, errors.New("runtime receipt belongs to different admitted work")
	}
	receipt, err := runtimeproof.ParseReceipt(expected, accepted.RawReceipt)
	if err != nil || receipt != accepted.Receipt || runtimeproof.Hash(accepted.RawReceipt) != accepted.ReceiptSHA256 {
		return runtimeproof.Accepted{}, errors.New("runtime receipt integrity failed")
	}
	return accepted, nil
}

func (adapter RuntimeAdapter) Installed(ctx context.Context, work *site.Work) error {
	_, err := adapter.accepted(ctx, work)
	return err
}

func (adapter RuntimeAdapter) Transition(ctx context.Context, work *site.Work, input ops.RuntimeNetworkInput) (NetworkTransitionReceipt, error) {
	if adapter.NetworkOwner == nil {
		return NetworkTransitionReceipt{}, errors.New("physical runtime network owner is not implemented")
	}
	if runtimeInput(work) == nil || *runtimeInput(work) != input {
		return NetworkTransitionReceipt{}, errors.New("network transition target differs from admitted input")
	}
	if err := adapter.Installed(ctx, work); err != nil {
		return NetworkTransitionReceipt{}, err
	}
	return adapter.NetworkOwner.Transition(ctx, work, input)
}

func (adapter RuntimeAdapter) ObserveTransition(ctx context.Context, work *site.Work, input ops.RuntimeNetworkInput) (NetworkTransitionReceipt, error) {
	if adapter.NetworkOwner == nil {
		return NetworkTransitionReceipt{}, errors.New("physical runtime network owner is not implemented")
	}
	if runtimeInput(work) == nil || *runtimeInput(work) != input {
		return NetworkTransitionReceipt{}, errors.New("network observation target differs from admitted input")
	}
	if err := adapter.Installed(ctx, work); err != nil {
		return NetworkTransitionReceipt{}, err
	}
	return adapter.NetworkOwner.ObserveTransition(ctx, work, input)
}

func (adapter RuntimeAdapter) VerifyRuntime(ctx context.Context, work *site.Work, input ops.RuntimeNetworkInput) error {
	if adapter.Signer == nil || runtimeInput(work) == nil || *runtimeInput(work) != input {
		return errors.New("runtime verifier lacks admitted target or signer")
	}
	accepted, err := adapter.accepted(ctx, work)
	if err != nil {
		return err
	}
	_, err = runtimeproof.Verify(ctx, accepted, input.Address, adapter.Signer)
	return err
}

func RuntimeEnrollmentHandler(store *site.Store, receipts runtimeproof.Store, current func(context.Context, site.Assignment) error) http.Handler {
	handler := runtimeproof.Handler{Store: receipts, Authorize: func(request *http.Request) (runtimeproof.Expected, error) {
		parts := strings.Split(request.URL.Path, "/")
		if len(parts) != 3 || parts[1] != "runtime-enroll" || parts[2] == "" {
			return runtimeproof.Expected{}, errors.New("runtime enrollment unauthorized")
		}
		return authorizeRuntimeBoot(request, store, current, parts[2])
	}}
	handler.CommitGuard = func(request *http.Request, expected runtimeproof.Expected, commit func() (runtimeproof.Accepted, error)) (runtimeproof.Accepted, error) {
		records, err := store.Records("runtime-admissions")
		if err != nil {
			return runtimeproof.Accepted{}, err
		}
		for _, record := range records {
			if record.Name != expected.OperationUID {
				continue
			}
			fence, err := strconv.ParseInt(expected.Fence, 10, 64)
			if err != nil {
				return runtimeproof.Accepted{}, err
			}
			var accepted runtimeproof.Accepted
			err = store.WithFence(record.Device, fence, func() error {
				if err := request.Context().Err(); err != nil {
					return err
				}
				var acceptErr error
				accepted, acceptErr = commit()
				return acceptErr
			})
			return accepted, err
		}
		return runtimeproof.Accepted{}, errors.New("runtime admission unavailable at commit")
	}
	return handler
}

func authorizeRuntimeBoot(request *http.Request, store *site.Store, current func(context.Context, site.Assignment) error, key string) (runtimeproof.Expected, error) {
	denied := errors.New("runtime boot unauthorized")
	if request.TLS == nil || store == nil || current == nil || request.URL.RawQuery != "" || len(request.Header.Values("Authorization")) != 1 || !strings.HasPrefix(request.Header.Get("Authorization"), "Bearer ") {
		return runtimeproof.Expected{}, denied
	}
	token := strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer ")
	boot, open := (BootServer{Store: store}).open(key, token)
	if !open || boot.Phase != "installer" || boot.Mode != "install" {
		return runtimeproof.Expected{}, denied
	}
	records, err := store.Records("runtime-admissions")
	if err != nil {
		return runtimeproof.Expected{}, err
	}
	for _, record := range records {
		if record.Name != boot.Operation {
			continue
		}
		var assignment site.Assignment
		if json.Unmarshal(record.Data, &assignment) != nil || assignment.Device != record.Device || assignment.Key() != boot.Operation || assignment.Fence != boot.Fence || !store.Now().Before(assignment.Deadline) {
			return runtimeproof.Expected{}, denied
		}
		fence, _, err := store.Peek(record.Device)
		if err != nil || fence != assignment.Fence {
			return runtimeproof.Expected{}, denied
		}
		expected, err := RuntimeExpected(assignment)
		if err != nil || expected.NICMAC != boot.MAC {
			return runtimeproof.Expected{}, denied
		}
		if err := current(request.Context(), assignment); err != nil {
			return runtimeproof.Expected{}, denied
		}
		latest, stillOpen := (BootServer{Store: store}).open(key, token)
		if !stillOpen || latest.Operation != boot.Operation || latest.Fence != boot.Fence || latest.Phase != "installer" || latest.Mode != "install" || !store.Now().Before(assignment.Deadline) {
			return runtimeproof.Expected{}, denied
		}
		return expected, nil
	}
	return runtimeproof.Expected{}, denied
}
