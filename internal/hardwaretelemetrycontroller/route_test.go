package hardwaretelemetrycontroller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"
)

func setRoute(t *testing.T, fixture *fixture, route string) {
	t.Helper()
	update(t, fixture.local.Resource(secrets).Namespace("workers"), "credential", func(secret *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(secret.Object, base64.StdEncoding.EncodeToString([]byte(route)), "data", "collectionEndpoint")
	})
}

func TestExplicitCollectionRoute(t *testing.T) {
	fixture := newFixture(t)
	setRoute(t, fixture, "https://gateway.example.test:8443")
	fixture.reconcile(t)
	fixture.running(t, 1)
	states, err := fixture.controller.states(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, retained := range states {
		if retained.Device.Endpoint != "https://bmc.example.test" || retained.Assignment.Endpoint != "https://gateway.example.test:8443" {
			t.Fatal("route overwrote inventory identity or was not assigned")
		}
		body, _ := json.Marshal(retained)
		if strings.Contains(string(body), "synthetic-password") || strings.Contains(string(body), "reader") {
			t.Fatal("credentials retained in ConfigMap")
		}
	}
	if !strings.Contains(fixture.output(t, "source")["config.json"], "https://gateway.example.test:8443") {
		t.Fatal("exporter route missing")
	}
	update(t, fixture.local.Resource(secrets).Namespace("workers"), "credential", func(secret *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(secret.Object, base64.StdEncoding.EncodeToString([]byte("https://wrong.test")), "data", "endpoint")
	})
	fixture.reconcile(t)
	fixture.running(t, 0)
	if fixture.discoveries != 1 {
		t.Fatal("valid route bypassed inventory endpoint binding")
	}
}

func TestInvalidCollectionRouteNeverContactsBMC(t *testing.T) {
	for _, route := range []string{"", "http://gateway.test", "https://user:pass@gateway.test", "https://gateway.test/", "https://gateway.test?", "https://gateway.test#", "https://gateway.test:0", "https://gateway.test:65536", "https://bad_host"} {
		t.Run(route, func(t *testing.T) {
			fixture := newFixture(t)
			setRoute(t, fixture, route)
			fixture.reconcile(t)
			fixture.running(t, 0)
			if fixture.discoveries != 0 {
				t.Fatal("invalid route contacted BMC")
			}
		})
	}
	fixture := newFixture(t)
	update(t, fixture.local.Resource(secrets).Namespace("workers"), "credential", func(secret *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(secret.Object, "%%%", "data", "collectionEndpoint")
	})
	fixture.reconcile(t)
	fixture.running(t, 0)
	if fixture.discoveries != 0 {
		t.Fatal("malformed route encoding fell back to inventory")
	}
}

func TestRouteChangesDuringPartialInventoryWithdrawWithoutReplacement(t *testing.T) {
	for _, change := range []string{"rotate", "remove", "invalid", "inventory"} {
		t.Run(change, func(t *testing.T) {
			fixture := newFixture(t)
			setRoute(t, fixture, "https://gateway.test:8443")
			fixture.reconcile(t)
			fixture.project.PrependReactor("list", "devices", func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("incomplete") })
			switch change {
			case "rotate":
				setRoute(t, fixture, "https://gateway.test:8444")
			case "invalid":
				setRoute(t, fixture, "")
			case "remove":
				update(t, fixture.local.Resource(secrets).Namespace("workers"), "credential", func(secret *unstructured.Unstructured) {
					unstructured.RemoveNestedField(secret.Object, "data", "collectionEndpoint")
				})
			case "inventory":
				update(t, fixture.local.Resource(secrets).Namespace("workers"), "credential", func(secret *unstructured.Unstructured) {
					_ = unstructured.SetNestedField(secret.Object, base64.StdEncoding.EncodeToString([]byte("https://changed.test")), "data", "endpoint")
				})
			}
			if fixture.controller.Reconcile(context.Background()) == nil {
				t.Fatal("partial inventory accepted")
			}
			fixture.running(t, 0)
			if fixture.discoveries != 1 {
				t.Fatal("partial inventory activated replacement route")
			}
		})
	}
}

func TestDuplicateCollectionRoutesRejectedBeforeDiscovery(t *testing.T) {
	for _, scenario := range []string{"explicit", "default", "inventory", "uuid"} {
		t.Run(scenario, func(t *testing.T) {
			fixture := newFixture(t)
			ctx := context.Background()
			device, _ := fixture.project.Resource(DeviceResource).Namespace("inventory").Get(ctx, "server-a", metav1.GetOptions{})
			device.SetName("server-b")
			device.SetUID("device-b")
			_ = unstructured.SetNestedField(device.Object, "https://second.test", "spec", "bmc", "endpoint")
			_ = unstructured.SetNestedField(device.Object, "00000000-0000-4000-8000-000000000002", "spec", "identity", "systemUUID")
			if scenario == "inventory" {
				_ = unstructured.SetNestedField(device.Object, "https://bmc.example.test", "spec", "bmc", "endpoint")
			}
			if scenario == "uuid" {
				_ = unstructured.SetNestedField(device.Object, "12345678-1234-4234-8234-123456789abc", "spec", "identity", "systemUUID")
			}
			if _, err := fixture.project.Resource(DeviceResource).Namespace("inventory").Create(ctx, device, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			credential, _ := fixture.local.Resource(secrets).Namespace("workers").Get(ctx, "credential", metav1.GetOptions{})
			credential.SetName("credential-b")
			credential.SetUID("credential-b")
			annotations := credential.GetAnnotations()
			annotations[prefix+"device-name"] = "server-b"
			annotations[prefix+"device-uid"] = "device-b"
			credential.SetAnnotations(annotations)
			endpoint, _, _ := unstructured.NestedString(device.Object, "spec", "bmc", "endpoint")
			credential.Object["data"] = encode(map[string]string{"endpoint": endpoint, "username": "reader", "password": "synthetic-password", "tlsPublicKeySHA256": strings.Repeat("a", 64), "collectionEndpoint": "https://gateway.test:443"})
			if scenario == "default" {
				unstructured.RemoveNestedField(credential.Object, "data", "collectionEndpoint")
				setRoute(t, fixture, "https://second.test:443")
			} else {
				setRoute(t, fixture, "https://gateway.test")
			}
			if scenario == "inventory" || scenario == "uuid" {
				setRoute(t, fixture, "https://other-route.test")
			}
			if _, err := fixture.local.Resource(secrets).Namespace("workers").Create(ctx, credential, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			fixture.reconcile(t)
			fixture.running(t, 0)
			if fixture.discoveries != 0 {
				t.Fatal("conflicting Devices contacted BMC")
			}
		})
	}
}

func TestRouteRotationAndRemovalRecoverWithCompleteInventory(t *testing.T) {
	fixture := newFixture(t)
	fixture.reconcile(t)
	for _, route := range []string{"https://gateway.test:8443", "https://gateway.test:8444", ""} {
		if route != "" {
			setRoute(t, fixture, route)
		} else {
			update(t, fixture.local.Resource(secrets).Namespace("workers"), "credential", func(secret *unstructured.Unstructured) {
				unstructured.RemoveNestedField(secret.Object, "data", "collectionEndpoint")
			})
		}
		before := fixture.discoveries
		fixture.reconcile(t)
		fixture.running(t, 1)
		if fixture.discoveries != before+1 {
			t.Fatal("route change did not require discovery")
		}
		states, err := fixture.controller.states(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		expected := route
		if expected == "" {
			expected = "https://bmc.example.test"
		}
		for _, retained := range states {
			if retained.Assignment.Endpoint != expected || retained.Device.Endpoint != "https://bmc.example.test" || len(retained.Ledger.Entries) != 1 {
				t.Fatal("route change lost endpoint or durable sensor identity")
			}
		}
	}
}
