package hardwaretelemetrydelivery

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	"go.datum.net/fleet/internal/hardwaretelemetryrender"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func fixture(t *testing.T) (Expected, *corev1.Secret, *corev1.Secret) {
	t.Helper()
	expected := Expected{"workers", "synthetic-controller", "desired-source", "desired-collector"}
	rendered, err := hardwaretelemetryrender.Render(hardwaretelemetryrender.Config{
		Namespace: expected.Namespace, ControllerID: expected.ControllerID, GenerationName: expected.SourceName,
		SourceURL: "https://source.example.invalid:9349", ServerTLSSecret: "server-tls", ClientTLSSecret: "client-tls",
		ServerName: "source.example.invalid", ClientURISAN: "spiffe://example.invalid/collector",
		RemoteWriteURL: "https://metrics.example.invalid/api/v1/write", MaxSampleAgeSeconds: 120,
	}, hardwaretelemetryrender.Inputs{
		SourceConfig:    []byte(`{"targets":{"raw":{"username":"synthetic-user","password":"synthetic-secret"}}}`),
		CollectorConfig: []byte(`{"service":{"pipelines":{}}}`),
		Files:           map[string][]byte{"raw-ca.pem": []byte("synthetic-ca")},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{strings.Repeat("a", 40)}
	ledgerJSON, _ := json.Marshal(keys)
	revision := digest([]any{rendered.Files, []string{"synthetic-tls-version"}, keys})
	makeSecret := func(name, role string, files map[string][]byte) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: expected.Namespace, UID: types.UID(name + "-uid"), ResourceVersion: "7",
				Labels:      map[string]string{prefix + "managed": "true", prefix + "controller": expected.ControllerID, prefix + "state": digest(expected.ControllerID)[:40], prefix + "role": role},
				Annotations: map[string]string{prefix + "revision": revision, prefix + "ledger-keys": string(ledgerJSON)}},
			Type: corev1.SecretTypeOpaque, Data: files,
		}
	}
	collector := makeSecret(expected.CollectorName, "desired-collector", map[string][]byte{"collector.json": rendered.Files["collector.json"]})
	delete(rendered.Files, "collector.json")
	return expected, makeSecret(expected.SourceName, "desired-source", rendered.Files), collector
}

func TestRejectSnapshots(t *testing.T) {
	tests := map[string]func(*Expected, *corev1.Secret, *corev1.Secret){
		"namespace":         func(_ *Expected, source, _ *corev1.Secret) { source.Namespace = "other" },
		"name":              func(_ *Expected, source, _ *corev1.Secret) { source.Name = "other" },
		"same names":        func(expected *Expected, _, _ *corev1.Secret) { expected.CollectorName = expected.SourceName },
		"empty expectation": func(expected *Expected, _, _ *corev1.Secret) { expected.ControllerID = "" },
		"controller":        func(_ *Expected, source, _ *corev1.Secret) { source.Labels[prefix+"controller"] = "other" },
		"state":             func(_ *Expected, source, _ *corev1.Secret) { source.Labels[prefix+"state"] = strings.Repeat("a", 40) },
		"role":              func(_ *Expected, source, _ *corev1.Secret) { source.Labels[prefix+"role"] = "source" },
		"managed":           func(_ *Expected, source, _ *corev1.Secret) { source.Labels[prefix+"managed"] = "false" },
		"credential label":  func(_ *Expected, source, _ *corev1.Secret) { source.Labels[prefix+"credential"] = "" },
		"owner": func(_ *Expected, source, _ *corev1.Secret) {
			source.OwnerReferences = []metav1.OwnerReference{{Name: "owner"}}
		},
		"deleting": func(_ *Expected, source, _ *corev1.Secret) { now := metav1.Now(); source.DeletionTimestamp = &now },
		"type":     func(_ *Expected, source, _ *corev1.Secret) { source.Type = corev1.SecretTypeTLS },
		"stringData": func(_ *Expected, source, _ *corev1.Secret) {
			source.StringData = map[string]string{"config.json": "{}"}
		},
		"immutable desired": func(_ *Expected, source, _ *corev1.Secret) { value := true; source.Immutable = &value },
		"uid":               func(_ *Expected, source, _ *corev1.Secret) { source.UID = "" },
		"resourceVersion":   func(_ *Expected, source, _ *corev1.Secret) { source.ResourceVersion = "" },
		"revision missing":  func(_ *Expected, source, _ *corev1.Secret) { delete(source.Annotations, prefix+"revision") },
		"revision mismatch": func(_ *Expected, _, collector *corev1.Secret) {
			collector.Annotations[prefix+"revision"] = strings.Repeat("b", 64)
		},
		"revision invalid": func(_ *Expected, source, collector *corev1.Secret) {
			source.Annotations[prefix+"revision"] = "unknown"
			collector.Annotations[prefix+"revision"] = "unknown"
		},
		"ledger missing":      func(_ *Expected, source, _ *corev1.Secret) { delete(source.Annotations, prefix+"ledger-keys") },
		"ledger mismatch":     func(_ *Expected, _, collector *corev1.Secret) { collector.Annotations[prefix+"ledger-keys"] = "[]" },
		"collector in source": func(_ *Expected, source, _ *corev1.Secret) { source.Data["collector.json"] = []byte("{}") },
		"source in collector": func(_ *Expected, _, collector *corev1.Secret) { collector.Data["config.json"] = []byte("{}") },
		"credentials in collector": func(_ *Expected, _, collector *corev1.Secret) {
			collector.Data["credentials"] = []byte("synthetic-secret")
		},
		"source missing":     func(_ *Expected, source, _ *corev1.Secret) { delete(source.Data, "config.json") },
		"collector missing":  func(_ *Expected, _, collector *corev1.Secret) { delete(collector.Data, "collector.json") },
		"path escape":        func(_ *Expected, source, _ *corev1.Secret) { source.Data["../escape"] = []byte("synthetic-secret") },
		"dot filename":       func(_ *Expected, source, _ *corev1.Secret) { source.Data[".."] = nil },
		"assignment invalid": func(_ *Expected, source, _ *corev1.Secret) { source.Data["assignment-test.json"] = []byte("[]") },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			expected, source, collector := fixture(t)
			mutate(&expected, source, collector)
			bundle, err := Package(expected, source, collector)
			if bundle != nil || !errors.Is(err, ErrInvalid) {
				t.Fatal("invalid snapshot accepted")
			}
			if strings.Contains(err.Error(), "synthetic-secret") {
				t.Fatal("credential disclosure")
			}
		})
	}
	expected, _, collector := fixture(t)
	if _, err := Package(expected, nil, collector); err != ErrInvalid {
		t.Fatal("nil accepted")
	}
}

func TestStrictJSON(t *testing.T) {
	bad := []string{`null`, `[]`, `{`, `{} {}`, `{"password":"synthetic-secret","password":"other"}`, `{"nested":[{"a":1,"\u0061":2}]}`, `{"x":NaN}`, `{"x":"\ud800"}`, `{"x":"\udc00"}`, "{\"x\":\"\xff\"}", `{"x":` + strings.Repeat("[", 65) + `0` + strings.Repeat("]", 65) + `}`}
	for _, body := range bad {
		for _, target := range []string{"source", "collector", "assignment"} {
			expected, source, collector := fixture(t)
			switch target {
			case "source":
				source.Data["config.json"] = []byte(body)
			case "collector":
				collector.Data["collector.json"] = []byte(body)
			case "assignment":
				source.Data["assignment-test.json"] = []byte(body)
			}
			if _, err := Package(expected, source, collector); err != ErrInvalid {
				t.Fatal("malformed config accepted", target)
			}
		}
	}
	for _, body := range []string{`{}`, `{"a":"\ud83d\ude00","b":"\\ud800","c":[1,true,null]}`} {
		if !strictObject([]byte(body)) {
			t.Fatal("valid JSON rejected")
		}
	}
}

func TestLedger(t *testing.T) {
	for _, raw := range []string{"null", "{}", "[null]", `["bad"]`, `["` + strings.Repeat("a", 40) + `","` + strings.Repeat("a", 40) + `"]`, `["` + strings.Repeat("b", 40) + `","` + strings.Repeat("a", 40) + `"]`, strings.Repeat(" ", MaxBytes+1)} {
		expected, source, collector := fixture(t)
		source.Annotations[prefix+"ledger-keys"], collector.Annotations[prefix+"ledger-keys"] = raw, raw
		if _, err := Package(expected, source, collector); err != ErrInvalid {
			t.Fatal("invalid ledger accepted")
		}
	}
	expected, source, collector := fixture(t)
	source.Annotations[prefix+"ledger-keys"], collector.Annotations[prefix+"ledger-keys"] = "[]", "[]"
	if _, err := Package(expected, source, collector); err != nil {
		t.Fatal(err)
	}
}

func TestBounds(t *testing.T) {
	expected, source, collector := fixture(t)
	total := 0
	for _, files := range []map[string][]byte{source.Data, collector.Data} {
		for _, body := range files {
			total += len(body)
		}
	}
	source.Data["opaque"] = bytes.Repeat([]byte{'x'}, MaxBytes-total)
	if _, err := Package(expected, source, collector); err != nil {
		t.Fatal("exact bound rejected", err)
	}
	source.Data["opaque"] = append(source.Data["opaque"], 'x')
	if _, err := Package(expected, source, collector); err != ErrInvalid {
		t.Fatal("oversize accepted")
	}
	delete(source.Data, "opaque")
	for index := 0; index < maxFiles; index++ {
		key, _ := json.Marshal(index)
		source.Data["file-"+string(key)] = nil
	}
	if _, err := Package(expected, source, collector); err != ErrInvalid {
		t.Fatal("excess files accepted")
	}
}

func TestDeterminismIsolationAndVerification(t *testing.T) {
	expected, source, collector := fixture(t)
	bundle, err := Package(expected, source, collector)
	if err != nil {
		t.Fatal(err)
	}
	manifest := bundle.Manifest()
	encoded, _ := json.Marshal(manifest)
	for _, secret := range []string{"synthetic-secret", "synthetic-user", "synthetic-ca", "config.json", "collector.json"} {
		if bytes.Contains(encoded, []byte(secret)) {
			t.Fatal("manifest includes payload")
		}
	}
	if manifest.Source.Snapshot.UID != string(source.UID) || manifest.Collector.Snapshot.ResourceVersion != "7" || manifest.ObservedRevision != source.Annotations[prefix+"revision"] {
		t.Fatal("snapshot metadata lost")
	}
	var group sync.WaitGroup
	for count := 0; count < 8; count++ {
		group.Go(func() {
			other, err := Package(expected, source, collector)
			if err != nil || !reflect.DeepEqual(bundle.Manifest(), other.Manifest()) {
				t.Error("nondeterministic packaging")
			}
		})
	}
	group.Wait()
	if err := Verify(manifest, bundle.Source(), bundle.Collector()); err != nil {
		t.Fatal(err)
	}
	source.Data["config.json"][0] = 'x'
	collector.Data["collector.json"][0] = 'x'
	source.Annotations[prefix+"revision"] = "changed"
	returned := bundle.Source()
	returned["config.json"][0] = 'x'
	delete(returned, "raw-ca.pem")
	returnedCollector := bundle.Collector()
	returnedCollector["collector.json"][0] = 'x'
	manifest.LedgerKeys[0] = "changed"
	if err := Verify(bundle.Manifest(), bundle.Source(), bundle.Collector()); err != nil {
		t.Fatal("aliased mutable input/output", err)
	}
	changed := bundle.Source()
	changed["config.json"] = bytes.ReplaceAll(changed["config.json"], []byte("synthetic-secret"), []byte("tampered-secret"))
	if err := Verify(bundle.Manifest(), changed, bundle.Collector()); err != ErrBinding {
		t.Fatal("content tampering not detected")
	}
	changedCollector := bundle.Collector()
	changedCollector["collector.json"] = []byte(`{"tampered":true}`)
	if err := Verify(bundle.Manifest(), bundle.Source(), changedCollector); err != ErrBinding {
		t.Fatal("collector tampering not detected")
	}
	metadata := bundle.Manifest()
	metadata.Source.Snapshot.ResourceVersion = "8"
	if err := Verify(metadata, bundle.Source(), bundle.Collector()); err != ErrBinding {
		t.Fatal("manifest tampering not detected")
	}
}

func TestEmptyFileMaterialization(t *testing.T) {
	for _, original := range [][]byte{nil, {}} {
		expected, source, collector := fixture(t)
		source.Data["empty.bin"] = original
		bundle, err := Package(expected, source, collector)
		if err != nil {
			t.Fatal(err)
		}
		for _, materialized := range [][]byte{new(bytes.Buffer).Bytes(), {}} {
			files := bundle.Source()
			files["empty.bin"] = materialized
			if err := Verify(bundle.Manifest(), files, bundle.Collector()); err != nil {
				t.Fatalf("unchanged empty file rejected (original nil=%t, materialized nil=%t): %v", original == nil, materialized == nil, err)
			}
		}
		missing := bundle.Source()
		delete(missing, "empty.bin")
		if err := Verify(bundle.Manifest(), missing, bundle.Collector()); err != ErrBinding {
			t.Fatal("missing empty file accepted", err)
		}
		changed := bundle.Source()
		changed["empty.bin"] = []byte{0}
		if err := Verify(bundle.Manifest(), changed, bundle.Collector()); err != ErrBinding {
			t.Fatal("changed empty file accepted", err)
		}
	}
}

func TestPayloadDigestCanonicalEmptyFiles(t *testing.T) {
	sum := sha256.Sum256([]byte(`{"empty.bin":"","nonempty.bin":"AAE="}`))
	expected := hex.EncodeToString(sum[:])
	for _, empty := range [][]byte{nil, {}} {
		files := map[string][]byte{"empty.bin": empty, "nonempty.bin": {0, 1}}
		if actual := payloadDigest(files); actual != expected {
			t.Fatalf("canonical payload digest: got %s, want %s", actual, expected)
		}
		if (files["empty.bin"] == nil) != (empty == nil) {
			t.Fatal("hashing mutated the caller's empty file")
		}
	}
}
