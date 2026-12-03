package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/bootnet"
	"go.datum.net/fleet/internal/site"
)

type RuntimeHandoff interface {
	Prepare(context.Context, *site.Work) error
	Installed(context.Context, *site.Work) error
	Transition(context.Context, *site.Work, ops.RuntimeNetworkInput) (NetworkTransitionReceipt, error)
	ObserveTransition(context.Context, *site.Work, ops.RuntimeNetworkInput) (NetworkTransitionReceipt, error)
	VerifyRuntime(context.Context, *site.Work, ops.RuntimeNetworkInput) error
}

type NetworkTransitionReceipt struct {
	Operation       string `json:"operation"`
	Fence           int64  `json:"fence"`
	ClaimUID        string `json:"claimUID"`
	Scope           string `json:"scope"`
	SubnetID        uint32 `json:"subnetID"`
	MAC             string `json:"mac"`
	Address         string `json:"address"`
	BackendRevision string `json:"backendRevision"`
	Readback        bool   `json:"readback"`
}

func runtimeInput(work *site.Work) *ops.RuntimeNetworkInput {
	var spec ops.DeviceInstallationSpec
	if json.Unmarshal(work.Inputs, &spec) != nil {
		return nil
	}
	return spec.RuntimeNetwork
}

func (receipt NetworkTransitionReceipt) matches(work *site.Work, input ops.RuntimeNetworkInput) bool {
	mac, ok := bootnet.NormalizeMAC(work.Snapshot.BootMACAddress)
	return ok && receipt.Operation == work.Key() && receipt.Fence == work.Fence && receipt.ClaimUID == input.Claim.UID && receipt.Scope == input.Scope && receipt.SubnetID == input.SubnetID && receipt.MAC == mac && receipt.Address == input.Address && receipt.BackendRevision != "" && receipt.Readback
}

func (c Config) prepareRuntime(ctx context.Context, work *site.Work, boot Boot) error {
	input := runtimeInput(work)
	if input == nil || c.RuntimeHandoff == nil || !work.Journaled("installer-verified") {
		return errors.New("runtime handoff lacks a verified installer checkpoint")
	}
	if err := c.RuntimeHandoff.Installed(ctx, work); err != nil {
		return err
	}
	if !work.Journaled("disk-power-on") {
		power, err := conn(work).Observe(ctx)
		if err != nil {
			return err
		}
		if power.State != "Off" {
			return errors.New("network handoff requires observed power Off")
		}
	}
	if err := c.awaitWithdrawal(ctx, work.Store(), work.Device, boot); err != nil {
		return err
	}
	if err := c.awaitRuntimeReservation(ctx, work, *input); err != nil {
		return err
	}
	retain := func(receipt NetworkTransitionReceipt, err error) error {
		if err != nil {
			return err
		}
		if !receipt.matches(work, *input) {
			return errors.New("network transition readback does not match the admitted handoff")
		}
		return work.Store().PutRecord(work.Device, work.Fence, "runtime-transitions", work.Key(), receipt)
	}
	if err := work.Step(ctx, site.Step{Name: "runtime-network-transition", Payload: *input,
		Send: func(ctx context.Context) error { return retain(c.RuntimeHandoff.Transition(ctx, work, *input)) },
		Observe: func(ctx context.Context, _ json.RawMessage) (bool, error) {
			err := retain(c.RuntimeHandoff.ObserveTransition(ctx, work, *input))
			return err == nil, err
		},
	}); err != nil {
		return err
	}
	receipt, err := c.RuntimeHandoff.ObserveTransition(ctx, work, *input)
	return retain(receipt, err)
}

func (c Config) awaitRuntimeReservation(ctx context.Context, work *site.Work, input ops.RuntimeNetworkInput) error {
	if len(c.DHCPInstances) != 1 {
		return errors.New("runtime handoff requires one isolated DHCP instance")
	}
	checkpoint, ok := work.JournaledAt("installer-verified")
	if !ok {
		return errors.New("installer checkpoint missing")
	}
	poll, _, _, _ := c.durations()
	mac, _ := bootnet.NormalizeMAC(work.Snapshot.BootMACAddress)
	for {
		retained, err := reports(c.BootRoot)
		if err != nil {
			return err
		}
		var latest bootnet.Feed
		for _, report := range retained {
			if !report.Rejected && report.Instance == c.DHCPInstances[0] {
				latest = report.Feed
			}
		}
		if latest.Version == 2 && latest.BaseRevision == c.DHCPBaseRevision && latest.Issued.After(checkpoint) && !latest.Issued.After(c.now()) && c.now().Sub(latest.Issued) <= time.Minute && !latest.ServesScope(c.BootScope, mac, "") && latest.HasScoped(input.Scope, "runtime", input.Claim.UID, mac, input.Address) {
			return nil
		}
		if err := sleep(ctx, poll); err != nil {
			return err
		}
	}
}

func (c Config) completeRuntime(ctx context.Context, work *site.Work, input ops.RuntimeNetworkInput, phase string) error {
	if c.RuntimeHandoff == nil {
		return errors.New("runtime handoff adapter missing")
	}
	poll, _, _, _ := c.durations()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		power, err := conn(work).Observe(ctx)
		if err != nil {
			return err
		}
		switch phase {
		case "installer":
			if power.State == "Off" && c.RuntimeHandoff.Installed(ctx, work) == nil {
				return nil
			}
		case "disk":
			if power.State == "On" && c.RuntimeHandoff.VerifyRuntime(ctx, work, input) == nil {
				after, err := conn(work).Observe(ctx)
				if err != nil {
					return err
				}
				if after.State == "On" {
					return work.Step(ctx, site.Step{Name: "runtime-authenticated", Payload: input, Idempotent: true, Send: func(context.Context) error { return nil }})
				}
			}
		default:
			return errors.New("runtime handoff is only valid for installation")
		}
		if err := sleep(ctx, poll); err != nil {
			return err
		}
	}
}
