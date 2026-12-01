package physical_test

import (
	"bytes"
	"encoding/json"
	"io"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

func render(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	tool, err := exec.LookPath("kustomize")
	if err != nil {
		t.Fatal("kustomize is required for the physical render tests")
	}
	output, err := exec.Command(tool, "build", ".").CombinedOutput()
	if err != nil {
		t.Fatalf("render: %v\n%s", err, output)
	}
	for _, forbidden := range []string{"libvirt", "emulator", "lab-console", "FLEET_LOCAL_VM", "FLEET_LAB_", "report-relay", "synthetic-device", "rancher.io/local-path"} {
		if strings.Contains(string(output), forbidden) {
			t.Errorf("render contains forbidden lab dependency %q", forbidden)
		}
	}
	objects := map[string]json.RawMessage{}
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(output), 4096)
	for {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		var object struct {
			metav1.TypeMeta `json:",inline"`
			Metadata        metav1.ObjectMeta `json:"metadata"`
		}
		if err := json.Unmarshal(raw, &object); err != nil {
			t.Fatal(err)
		}
		key := object.Kind + "/" + object.Metadata.Namespace + "/" + object.Metadata.Name
		if _, found := objects[key]; found {
			t.Fatalf("duplicate resource %s", key)
		}
		objects[key] = raw
	}
	return objects
}

func decode[T any](t *testing.T, objects map[string]json.RawMessage, key string) T {
	t.Helper()
	var object T
	raw, found := objects[key]
	if !found {
		t.Fatalf("missing %s", key)
	}
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatal(err)
	}
	return object
}

func TestPhysicalRenderIsDormantSubset(t *testing.T) {
	objects := render(t)
	want := []string{
		"Namespace//fleet-site", "Namespace//fleet-coordination",
		"PersistentVolumeClaim/fleet-site/fleet-site-state",
		"ServiceAccount/fleet-site/fleet-site-boot", "ServiceAccount/fleet-site/fleet-site-observer",
		"Role/fleet-coordination/fleet-site-observer", "RoleBinding/fleet-coordination/fleet-site-observer",
		"ConfigMap/fleet-site/fleet-site-delivery", "NetworkPolicy/fleet-site/fleet-site-default-deny",
		"Service/fleet-site/fleet-site-boot", "Deployment/fleet-site/fleet-site-boot", "Deployment/fleet-site/fleet-site-observer",
	}
	if len(objects) != len(want) {
		t.Fatalf("got %d objects; want %d, with no graph, dispatcher, enrollment, credential or Job", len(objects), len(want))
	}
	for _, key := range want {
		if _, found := objects[key]; !found {
			t.Errorf("missing %s", key)
		}
	}
	delivery := decode[corev1.ConfigMap](t, objects, "ConfigMap/fleet-site/fleet-site-delivery")
	if len(delivery.Data) != 1 || len(delivery.BinaryData) != 0 || delivery.Data["methods"] != "${FLEET_SITE_DELIVERY_METHODS}" {
		t.Fatal("delivery methods must remain exclusively environment-owned")
	}
	service := decode[corev1.Service](t, objects, "Service/fleet-site/fleet-site-boot")
	if service.Spec.Type != corev1.ServiceTypeClusterIP || len(service.Spec.ExternalIPs) != 0 || service.Spec.LoadBalancerIP != "" || service.Spec.Ports[0].NodePort != 0 {
		t.Fatal("render must not expose a physical boot route")
	}
	policy := decode[networkingv1.NetworkPolicy](t, objects, "NetworkPolicy/fleet-site/fleet-site-default-deny")
	if len(policy.Spec.PodSelector.MatchLabels) != 0 || len(policy.Spec.PodSelector.MatchExpressions) != 0 || len(policy.Spec.Ingress) != 0 || len(policy.Spec.Egress) != 0 || !slices.Contains(policy.Spec.PolicyTypes, networkingv1.PolicyTypeIngress) || !slices.Contains(policy.Spec.PolicyTypes, networkingv1.PolicyTypeEgress) {
		t.Fatal("physical namespace must default-deny ingress and egress")
	}
}

func TestPhysicalStorageAndPrivileges(t *testing.T) {
	objects := render(t)
	claim := decode[corev1.PersistentVolumeClaim](t, objects, "PersistentVolumeClaim/fleet-site/fleet-site-state")
	if claim.Spec.StorageClassName == nil || *claim.Spec.StorageClassName != "" || claim.Spec.VolumeName != "fleet-site-state-physical" || !reflect.DeepEqual(claim.Spec.AccessModes, []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}) {
		t.Fatal("journal must bind only the operator-provisioned physical volume; never use default dynamic storage")
	}
	if claim.Annotations["kustomize.toolkit.fluxcd.io/prune"] != "disabled" || claim.Annotations["kustomize.toolkit.fluxcd.io/ssa"] != "IfNotPresent" {
		t.Fatal("journal claim must not be replaced or pruned")
	}
	for _, name := range []string{"fleet-site-boot", "fleet-site-observer"} {
		deployment := decode[appsv1.Deployment](t, objects, "Deployment/fleet-site/"+name)
		if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 0 || deployment.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
			t.Fatalf("%s must stay stopped and use Recreate", name)
		}
		pod := deployment.Spec.Template.Spec
		if pod.ServiceAccountName != name || pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken != (name == "fleet-site-observer") || pod.HostNetwork || pod.HostPID || pod.HostIPC || len(pod.InitContainers) != 0 || len(pod.Containers) != 1 {
			t.Fatalf("unexpected identity, host access or extra container for %s", name)
		}
		security := pod.SecurityContext
		if security == nil || security.RunAsNonRoot == nil || !*security.RunAsNonRoot || security.RunAsUser == nil || *security.RunAsUser != 65532 || security.FSGroup != nil || security.SeccompProfile == nil || security.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
			t.Fatalf("%s requires nonroot owner-only journal access without fsGroup", name)
		}
		container := pod.Containers[0]
		if container.Image != "${FLEET_SITE_IMAGE}" {
			t.Fatal("image must remain an explicit reviewed activation input, not a lab or fabricated pin")
		}
		context := container.SecurityContext
		if context == nil || context.AllowPrivilegeEscalation == nil || *context.AllowPrivilegeEscalation || context.ReadOnlyRootFilesystem == nil || !*context.ReadOnlyRootFilesystem || (context.Privileged != nil && *context.Privileged) || context.Capabilities == nil || len(context.Capabilities.Add) != 0 || !reflect.DeepEqual(context.Capabilities.Drop, []corev1.Capability{"ALL"}) {
			t.Fatalf("unsafe security context for %s", name)
		}
		for _, volume := range pod.Volumes {
			if volume.PersistentVolumeClaim != nil && volume.PersistentVolumeClaim.ClaimName == "fleet-site-state" {
				continue
			}
			if name == "fleet-site-observer" && volume.ConfigMap != nil && volume.ConfigMap.Name == "fleet-site-delivery" {
				continue
			}
			t.Errorf("unexpected volume for %s: %+v", name, volume)
		}
		journalFound := false
		for _, mount := range container.VolumeMounts {
			if mount.SubPath == "journal" {
				journalFound = true
				if mount.ReadOnly != (name == "fleet-site-boot") {
					t.Errorf("wrong journal access for %s", name)
				}
			}
		}
		if !journalFound {
			t.Errorf("%s has no durable journal mount", name)
		}
	}
	role := decode[rbacv1.Role](t, objects, "Role/fleet-coordination/fleet-site-observer")
	want := []rbacv1.PolicyRule{
		{APIGroups: []string{"coordination.fleet.datumapis.com"}, Resources: []string{"machineallocationhandoffs"}, Verbs: []string{"get", "list", "watch"}},
		{APIGroups: []string{"coordination.fleet.datumapis.com"}, Resources: []string{"machineallocationhandoffs/status"}, Verbs: []string{"get", "update", "patch"}},
	}
	if !reflect.DeepEqual(role.Rules, want) {
		t.Fatal("observer must have only handoff read and status write, no Secret or spec access")
	}
	binding := decode[rbacv1.RoleBinding](t, objects, "RoleBinding/fleet-coordination/fleet-site-observer")
	if !reflect.DeepEqual(binding.Subjects, []rbacv1.Subject{{Kind: "ServiceAccount", Name: "fleet-site-observer", Namespace: "fleet-site"}}) || binding.RoleRef != (rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: "fleet-site-observer"}) {
		t.Fatal("only the observer may hold its status-writing role")
	}
}
