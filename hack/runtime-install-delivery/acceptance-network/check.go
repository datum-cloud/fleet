package acceptancenetwork

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"time"

	"go.datum.net/fleet/internal/closedjson"
	"go.datum.net/fleet/internal/runtimeproofv2"
	"golang.org/x/crypto/ssh"
)

type Target struct {
	Binding string `json:"binding"`
	Address string `json:"address"`
}

type Observation struct {
	Target Target               `json:"target"`
	Proof  runtimeproofv2.Proof `json:"proof"`
}

type Report struct {
	ConfigDigest        string        `json:"configDigest"`
	StartedAt           time.Time     `json:"startedAt"`
	FinishedAt          time.Time     `json:"finishedAt"`
	RuntimeReachability string        `json:"runtimeReachability"`
	Observations        []Observation `json:"observations"`
	Failure             string        `json:"failure,omitempty"`
	Unverified          []string      `json:"unverified"`
}

func DecodeConfig(raw []byte) (runtimeproofv2.Config, error) {
	var config runtimeproofv2.Config
	if len(raw) == 0 || len(raw) > runtimeproofv2.MaxBytes {
		return config, errors.New("configuration outside size bound")
	}
	if err := closedjson.Decode(raw, &config); err != nil {
		return runtimeproofv2.Config{}, err
	}
	if _, err := config.Canonical(); err != nil {
		return runtimeproofv2.Config{}, err
	}
	return config, nil
}

func Targets(config runtimeproofv2.Config) ([]Target, error) {
	if _, err := config.Canonical(); err != nil {
		return nil, err
	}
	network := config.Network
	if len(network.Bonds) != 1 || len(network.VLANs) != 1 || len(network.Bindings) != 2 {
		return nil, errors.New("acceptance requires one untagged bond and one tagged VLAN binding")
	}
	bond, vlan := network.Bonds[0], network.VLANs[0]
	if bond.Mode != "802.3ad" || len(bond.Members) < 2 || vlan.Parent.Kind != "Bond" || vlan.Parent.Name != bond.Name || len(bond.Members) != len(network.PhysicalLinks) {
		return nil, errors.New("acceptance requires all physical links in the VLAN parent LACP bond")
	}
	seenLinks := map[string]bool{}
	seenAddresses := map[string]bool{}
	var targets []Target
	for _, binding := range network.Bindings {
		if !((binding.Link.Kind == "Bond" && binding.Link.Name == bond.Name) || (binding.Link.Kind == "VLAN" && binding.Link.Name == vlan.Name)) || seenLinks[binding.Link.Name] {
			return nil, errors.New("bindings must cover the bond and VLAN exactly once")
		}
		seenLinks[binding.Link.Name] = true
		ipv4, ipv6 := false, false
		for _, address := range binding.Addresses {
			prefix, err := netip.ParsePrefix(address)
			if err != nil || seenAddresses[prefix.Addr().String()] {
				return nil, errors.New("invalid or repeated static target")
			}
			ipv4 = ipv4 || prefix.Addr().Is4()
			ipv6 = ipv6 || prefix.Addr().Is6()
			seenAddresses[prefix.Addr().String()] = true
			targets = append(targets, Target{Binding: binding.Name, Address: prefix.Addr().String()})
		}
		if !ipv4 || !ipv6 {
			return nil, fmt.Errorf("binding %s is not dual stack", binding.Name)
		}
	}
	sort.Slice(targets, func(left, right int) bool {
		if targets[left].Binding != targets[right].Binding {
			return targets[left].Binding < targets[right].Binding
		}
		return targets[left].Address < targets[right].Address
	})
	return targets, nil
}

func CheckLive(ctx context.Context, accepted runtimeproofv2.Accepted, config runtimeproofv2.Config, signer ssh.Signer) (Report, error) {
	return check(ctx, accepted, config, signer, runtimeproofv2.Verify)
}

type verifier func(context.Context, runtimeproofv2.Accepted, runtimeproofv2.Config, string, ssh.Signer) (runtimeproofv2.Proof, error)

func check(ctx context.Context, accepted runtimeproofv2.Accepted, config runtimeproofv2.Config, signer ssh.Signer, verify verifier) (report Report, result error) {
	report = Report{
		ConfigDigest: accepted.Expected.ConfigDigest,
		StartedAt:    time.Now().UTC(), RuntimeReachability: "unknown",
		Unverified: []string{
			"physical LACP peer negotiation, member failover and switch topology",
			"firmware boot/fallback transition and tagged/untagged packet capture",
			"guest-originated routed traffic and functional DNS resolution",
			"management login and forced proof-key shell/forwarding denial",
			"installation delivery, custody, claim authorization and disk reboot",
		},
	}
	defer func() {
		report.FinishedAt = time.Now().UTC()
		if result != nil {
			report.Failure = result.Error()
		}
	}()
	if err := config.Validate(accepted.Expected); err != nil {
		return report, err
	}
	targets, err := Targets(config)
	if err != nil {
		return report, err
	}
	bootID := ""
	nonces := map[string]bool{}
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		proof, err := verify(ctx, accepted, config, target.Address, signer)
		if err != nil {
			return report, fmt.Errorf("%s/%s: %w", target.Binding, target.Address, err)
		}
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if proof.BootID == "" || (bootID != "" && proof.BootID != bootID) || proof.Nonce == "" || nonces[proof.Nonce] {
			return report, errors.New("boot changed or challenge repeated during acceptance")
		}
		bootID = proof.BootID
		nonces[proof.Nonce] = true
		report.Observations = append(report.Observations, Observation{Target: target, Proof: proof})
	}
	report.RuntimeReachability = "verified"
	return report, nil
}
