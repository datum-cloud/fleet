package acceptancenetwork

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.datum.net/fleet/internal/networkd"
	"go.datum.net/fleet/internal/runtimeproofv2"
	"golang.org/x/crypto/ssh"
)

func fixture(t *testing.T) (runtimeproofv2.Config, runtimeproofv2.Accepted) {
	t.Helper()
	raw, err := os.ReadFile("../../../internal/runtimeproofv2/testdata/config.json")
	if err != nil {
		t.Fatal(err)
	}
	config, err := DecodeConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	for seed, destination := range map[byte]*string{7: &config.ManagementPublicKeys[0], 8: &config.ProofPublicKey} {
		key, err := ssh.NewSignerFromKey(ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, 32)))
		if err != nil {
			t.Fatal(err)
		}
		*destination = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key.PublicKey())))
	}
	raw, err = config.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	expected := runtimeproofv2.Expected{OperationUID: "synthetic-acceptance", Fence: "1", InstallationIncarnation: config.InstallationIncarnation, ImageDigest: config.ImageDigest, ConfigDigest: runtimeproofv2.Hash(raw), Disk: config.Disk, BootPermanentMAC: config.BootPermanentMAC, Firmware: config.Firmware}
	host, err := ssh.NewSignerFromKey(ed25519.NewKeyFromSeed(bytes.Repeat([]byte{3}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	receipt := runtimeproofv2.Receipt{Schema: "fleet-installer-receipt/v2", InstallationIncarnation: config.InstallationIncarnation, ImageDigest: config.ImageDigest, ConfigDigest: expected.ConfigDigest, HostPublicKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(host.PublicKey()))), RootUUID: "12345678-1234-1234-1234-123456789abc", Disk: config.Disk, BootPermanentMAC: config.BootPermanentMAC, Firmware: config.Firmware, Readback: "verified", NextPowerAction: "Off"}
	receiptRaw, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	return config, runtimeproofv2.Accepted{Expected: expected, Receipt: receipt, RawReceipt: receiptRaw, ReceiptSHA256: runtimeproofv2.Hash(receiptRaw)}
}

func proofFixture(config runtimeproofv2.Config, accepted runtimeproofv2.Accepted, address, nonce string) runtimeproofv2.Proof {
	proof := runtimeproofv2.Proof{Schema: "fleet-runtime-proof/v2", Nonce: nonce, InstallationIncarnation: config.InstallationIncarnation, ImageDigest: config.ImageDigest, ConfigDigest: accepted.Expected.ConfigDigest, BootID: "12345678-1234-1234-1234-123456789abc", InstalledDisk: config.Disk, Network: config.Network, RenderedFiles: config.RenderedFiles, LocalConnectionAddress: address}
	proof.Root.Source, proof.Root.UUID, proof.Root.FSType, proof.Root.Options = "/dev/vda2", accepted.Receipt.RootUUID, "ext4", "rw,relatime"
	return proof
}

func TestTargetsAndRenderer(t *testing.T) {
	config, _ := fixture(t)
	targets, err := Targets(config)
	if err != nil || len(targets) != 4 {
		t.Fatalf("targets: %v %v", targets, err)
	}
	want := []Target{{"private", "198.51.100.18"}, {"private", "2001:db8:51::10"}, {"public", "192.0.2.10"}, {"public", "2001:db8:100::10"}}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("targets = %v, want %v", targets, want)
	}
	files, err := networkd.Digests(config.Network)
	if err != nil || len(files) != 6 {
		t.Fatalf("renderer: %v %v", files, err)
	}
	for name, digest := range files {
		if config.RenderedFiles[name] != digest {
			t.Fatalf("renderer drift: %s", name)
		}
	}
	for _, mutate := range []func(*runtimeproofv2.Config){
		func(config *runtimeproofv2.Config) {
			config.Network.Bindings[0].Addresses = config.Network.Bindings[0].Addresses[:1]
		},
		func(config *runtimeproofv2.Config) { config.Network.VLANs = nil },
		func(config *runtimeproofv2.Config) { config.ProofPublicKey = config.ManagementPublicKeys[0] },
	} {
		config, _ := fixture(t)
		mutate(&config)
		config.RenderedFiles, _ = networkd.Digests(config.Network)
		if _, err := Targets(config); err == nil {
			t.Fatal("invalid acceptance shape accepted")
		}
	}
}

func TestClosedConfig(t *testing.T) {
	config, _ := fixture(t)
	raw, err := config.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range [][]byte{
		append([]byte(`{"unknown":true,`), raw[1:]...),
		append([]byte(`{"schema":"fleet-runtime-config/v2",`), raw[1:]...),
		bytes.Replace(raw, []byte(`"schema"`), []byte(`"Schema"`), 1),
		append(append([]byte{}, raw...), []byte(`{}`)...),
		bytes.Repeat([]byte(" "), runtimeproofv2.MaxBytes+1),
	} {
		if _, err := DecodeConfig(invalid); err == nil {
			t.Fatal("invalid JSON accepted")
		}
	}
}

func TestExactProofNegativeMatrix(t *testing.T) {
	cases := map[string]func(*runtimeproofv2.Proof){
		"address":           func(proof *runtimeproofv2.Proof) { proof.Network.Bindings[0].Addresses[0] = "198.51.100.19/28" },
		"gateway":           func(proof *runtimeproofv2.Proof) { proof.Network.Bindings[0].Routes[0].Gateway = "198.51.100.20" },
		"metric":            func(proof *runtimeproofv2.Proof) { proof.Network.Bindings[0].Routes[0].Metric++ },
		"route destination": func(proof *runtimeproofv2.Proof) { proof.Network.Bindings[0].Routes[0].Destination = "203.0.113.0/25" },
		"IPv6 default missing": func(proof *runtimeproofv2.Proof) {
			proof.Network.Bindings[1].Routes = proof.Network.Bindings[1].Routes[:1]
		},
		"IPv6 address": func(proof *runtimeproofv2.Proof) { proof.Network.Bindings[0].Addresses[1] = "2001:db8:51::11/64" },
		"extra address": func(proof *runtimeproofv2.Proof) {
			proof.Network.Bindings[0].Addresses = append(proof.Network.Bindings[0].Addresses, "198.51.100.19/28")
		},
		"RA":     func(proof *runtimeproofv2.Proof) { proof.Network.Bindings[0].IPv6.RouterAdvertisements = "Accept" },
		"onlink": func(proof *runtimeproofv2.Proof) { proof.Network.Bindings[0].Routes[0].OnLink = true },
		"DNS order": func(proof *runtimeproofv2.Proof) {
			servers := proof.Network.Bindings[1].DNS.Servers
			servers[0], servers[1] = servers[1], servers[0]
		},
		"DNS search":         func(proof *runtimeproofv2.Proof) { proof.Network.Bindings[1].DNS.SearchDomains[0] = "other.test" },
		"VLAN":               func(proof *runtimeproofv2.Proof) { proof.Network.VLANs[0].Tag++ },
		"bond member":        func(proof *runtimeproofv2.Proof) { proof.Network.Bonds[0].Members[0] = "other" },
		"nonce replay":       func(proof *runtimeproofv2.Proof) { proof.Nonce = strings.Repeat("b", 64) },
		"rendered files":     func(proof *runtimeproofv2.Proof) { delete(proof.RenderedFiles, "10-fleet-bond0.netdev") },
		"wrong local target": func(proof *runtimeproofv2.Proof) { proof.LocalConnectionAddress = "192.0.2.11" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			config, accepted := fixture(t)
			proof := proofFixture(config, accepted, "192.0.2.10", strings.Repeat("a", 64))
			raw, _ := json.Marshal(proof)
			if _, err := runtimeproofv2.ValidateProof(accepted, config, proof.LocalConnectionAddress, proof.Nonce, append(raw, '\n')); err != nil {
				t.Fatal(err)
			}
			var detached runtimeproofv2.Proof
			if err := json.Unmarshal(raw, &detached); err != nil {
				t.Fatal(err)
			}
			mutate(&detached)
			raw, _ = json.Marshal(detached)
			if _, err := runtimeproofv2.ValidateProof(accepted, config, proof.LocalConnectionAddress, proof.Nonce, append(raw, '\n')); err == nil {
				t.Fatal("drift accepted")
			}
		})
	}
}

func TestReportDoesNotUpgradePartialEvidence(t *testing.T) {
	for _, mode := range []string{"complete", "unreachable", "reboot", "replay", "cancelled", "cancelled final proof"} {
		t.Run(mode, func(t *testing.T) {
			config, accepted := fixture(t)
			calls := 0
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "cancelled" {
				cancel()
			}
			report, err := check(ctx, accepted, config, nil, func(_ context.Context, _ runtimeproofv2.Accepted, _ runtimeproofv2.Config, address string, _ ssh.Signer) (runtimeproofv2.Proof, error) {
				calls++
				if mode == "cancelled final proof" && calls == 4 {
					cancel()
				}
				proof := proofFixture(config, accepted, address, fmt.Sprintf("%064x", calls))
				if mode == "replay" {
					proof.Nonce = strings.Repeat("a", 64)
				}
				if calls == 2 {
					if mode == "unreachable" {
						return proof, errors.New("synthetic unreachable")
					}
					if mode == "reboot" {
						proof.BootID = "22345678-1234-1234-1234-123456789abc"
					}
				}
				return proof, nil
			})
			if mode == "complete" {
				if err != nil || report.RuntimeReachability != "verified" || len(report.Observations) != 4 {
					t.Fatalf("%+v %v", report, err)
				}
			} else if err == nil || report.RuntimeReachability != "unknown" || report.Failure == "" {
				t.Fatalf("partial success: %+v %v", report, err)
			}
			if len(report.Unverified) == 0 || report.FinishedAt.IsZero() {
				t.Fatal("missing qualifications or time")
			}
			if mode == "cancelled" && calls != 0 {
				t.Fatal("cancelled operation performed work")
			}
		})
	}
}

func TestLiveRejectsManagementSignerBeforeNetwork(t *testing.T) {
	config, accepted := fixture(t)
	signer, err := ssh.NewSignerFromKey(ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	report, err := CheckLive(context.Background(), accepted, config, signer)
	if err == nil || !strings.Contains(err.Error(), "explicit SSH signer required") || len(report.Observations) != 0 {
		t.Fatalf("%+v %v", report, err)
	}
}

func TestInvalidConfigDoesNotInvokeVerifier(t *testing.T) {
	for _, mode := range []string{"digest", "same key", "single stack"} {
		t.Run(mode, func(t *testing.T) {
			config, accepted := fixture(t)
			switch mode {
			case "digest":
				accepted.Expected.ConfigDigest = "sha256:" + strings.Repeat("f", 64)
			case "same key":
				config.ProofPublicKey = config.ManagementPublicKeys[0]
			case "single stack":
				config.Network.Bindings[0].Addresses = config.Network.Bindings[0].Addresses[:1]
				config.RenderedFiles, _ = networkd.Digests(config.Network)
				raw, err := config.Canonical()
				if err != nil {
					t.Fatal(err)
				}
				accepted.Expected.ConfigDigest = runtimeproofv2.Hash(raw)
			}
			calls := 0
			report, err := check(context.Background(), accepted, config, nil, func(context.Context, runtimeproofv2.Accepted, runtimeproofv2.Config, string, ssh.Signer) (runtimeproofv2.Proof, error) {
				calls++
				return runtimeproofv2.Proof{}, errors.New("unexpected verifier")
			})
			if err == nil || calls != 0 || report.RuntimeReachability != "unknown" || report.Failure == "" {
				t.Fatalf("report=%+v calls=%d err=%v", report, calls, err)
			}
		})
	}
}

func TestLACPSnapshot(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, mode := range []string{"complete", "no peer", "stale", "future", "wrong boot", "missing member", "duplicate member", "duplicate port", "split aggregator", "not synchronized", "not collecting", "not distributing", "multicast peer", "unknown member", "invalid port", "duplicate retained name", "duplicate retained MAC", "missing retained member"} {
		t.Run(mode, func(t *testing.T) {
			config, _ := fixture(t)
			snapshot := LACPSnapshot{ObservedAt: now, BootID: "synthetic-boot", PartnerSystem: "02:00:00:00:30:01", Members: []LACPMember{
				{PermanentMAC: "02:00:00:00:10:01", PartnerPort: 1, AggregatorID: 1, Synchronized: true, Collecting: true, Distributing: true},
				{PermanentMAC: "02:00:00:00:10:02", PartnerPort: 2, AggregatorID: 1, Synchronized: true, Collecting: true, Distributing: true},
			}}
			switch mode {
			case "no peer":
				snapshot.PartnerSystem = "00:00:00:00:00:00"
			case "multicast peer":
				snapshot.PartnerSystem = "01:00:00:00:30:01"
			case "unknown member":
				snapshot.Members[0].PermanentMAC = "02:00:00:00:10:03"
			case "invalid port":
				snapshot.Members[0].PartnerPort = 65536
			case "duplicate retained name":
				config.Network.PhysicalLinks[1].Name = config.Network.PhysicalLinks[0].Name
			case "duplicate retained MAC":
				config.Network.PhysicalLinks[1].PermanentMAC = config.Network.PhysicalLinks[0].PermanentMAC
			case "missing retained member":
				config.Network.Bonds[0].Members[0] = "missing"
			case "stale":
				snapshot.ObservedAt = now.Add(-time.Hour)
			case "future":
				snapshot.ObservedAt = now.Add(time.Second)
			case "wrong boot":
				snapshot.BootID = "previous-boot"
			case "missing member":
				snapshot.Members = snapshot.Members[:1]
			case "duplicate member":
				snapshot.Members[1].PermanentMAC = snapshot.Members[0].PermanentMAC
			case "duplicate port":
				snapshot.Members[1].PartnerPort = 1
			case "split aggregator":
				snapshot.Members[1].AggregatorID = 2
			case "not synchronized":
				snapshot.Members[1].Synchronized = false
			case "not collecting":
				snapshot.Members[1].Collecting = false
			case "not distributing":
				snapshot.Members[1].Distributing = false
			}
			err := CheckLACPSnapshot(config.Network, snapshot, "synthetic-boot", now, time.Minute)
			if (err == nil) != (mode == "complete") {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
}
