package runtimeproofv2

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"go.datum.net/fleet/internal/diskpreparation"
)

func TestEmptyPreparationEvidenceDurableRetry(t *testing.T) {
	_, expected, raw := fixture(t)
	var document map[string]json.RawMessage
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	document["diskPreparation"] = json.RawMessage(`[]`)
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	storage := store(t)
	accepted := accept(t, storage, expected, raw)
	if accepted.Receipt.DiskPreparation != nil {
		t.Fatal("empty evidence was not normalized")
	}
	reopened, err := NewFileStore(storage.directory)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := reopened.Load(context.Background(), expected.OperationUID)
	if err != nil || !reflect.DeepEqual(loaded, accepted) {
		t.Fatalf("durable reload mismatch: %v", err)
	}
	retried := accept(t, reopened, expected, raw)
	if !reflect.DeepEqual(retried, accepted) {
		t.Fatal("retry changed durable enrollment")
	}
}

func TestPreparationReceiptBoundToExactConfig(t *testing.T) {
	c, e, raw := fixture(t)
	var receipt Receipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		t.Fatal(err)
	}
	c.DiskPreparation = &diskpreparation.Plan{Targets: []diskpreparation.Target{{LogicalTarget: "boot", Role: "Install", ByID: c.Disk, Serial: "a", Model: "Kingston", CapacityBytes: 4 << 30, Method: diskpreparation.Method}, {LogicalTarget: "spare", Role: "EraseOnly", ByID: "/dev/disk/by-id/kingston-b", Serial: "b", Model: "Kingston", CapacityBytes: 4 << 30, Method: diskpreparation.Method}}}
	config, err := c.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	e.ConfigDigest = Hash(config)
	receipt.ConfigDigest = e.ConfigDigest
	if c.Validate(e) == nil {
		t.Fatal("missing admitted evidence accepted")
	}
	e.PreparationEvidenceDigest = PreparationEvidenceDigest(c.DiskPreparation.Completions())
	if err = c.Validate(e); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"valid", "missing", "partial", "extra", "tampered", "unflushed", "mixed"} {
		t.Run(mode, func(t *testing.T) {
			r := receipt
			r.DiskPreparation = c.DiskPreparation.Completions()
			switch mode {
			case "missing":
				r.DiskPreparation = nil
			case "partial":
				r.DiskPreparation = r.DiskPreparation[:1]
			case "extra":
				r.DiskPreparation = append(r.DiskPreparation, r.DiskPreparation[0])
			case "tampered":
				r.DiskPreparation[1].Target.Serial = "other"
			case "unflushed":
				r.DiskPreparation[0].Flushed = false
			case "mixed":
				r.DiskPreparation[0].ReadbackBytes--
			}
			b, _ := Canonical(r)
			_, err := ParseReceipt(e, b)
			if (err == nil) != (mode == "valid") {
				t.Fatalf("unexpected result %v", err)
			}
			if mode == "valid" {
				noPlan := e
				noPlan.PreparationEvidenceDigest = ""
				if _, err := ParseReceipt(noPlan, b); err == nil {
					t.Fatal("unsolicited erasure evidence accepted")
				}
			}
		})
	}
}
