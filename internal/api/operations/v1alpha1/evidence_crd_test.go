package v1alpha1

import (
	"reflect"
	"strings"
	"testing"

	extensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The API server drops a status field that a schema does not declare, so each
// kind whose evidence is typed in its CRD declares every field of it.
func TestTheCRDsDeclareEveryEvidenceField(t *testing.T) {
	crds := loadCRDs(t)
	for kind, evidence := range map[string]any{
		"DeviceDiskWipe": DiskWipeEvidence{}, "DeviceBMCReset": BMCResetEvidence{}, "DevicePowerOperation": PowerEvidence{}, "DeviceManagementSession": SessionEvidence{},
		"DeviceInstallation": InstallationEvidence{}, "DeviceWipe": WipeEvidence{}, "DeviceCommissioning": CommissioningEvidence{},
	} {
		status := crds[kind].Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"]
		requireDeclared(t, kind+" evidence", reflect.TypeOf(evidence), status.Properties["evidence"])
	}
}

func requireDeclared(t *testing.T, path string, kind reflect.Type, schema extensionsv1.JSONSchemaProps) {
	t.Helper()
	if schema.XPreserveUnknownFields != nil && *schema.XPreserveUnknownFields {
		return
	}
	for kind.Kind() == reflect.Pointer || kind.Kind() == reflect.Slice {
		if kind.Kind() == reflect.Slice && schema.Items != nil && schema.Items.Schema != nil {
			schema = *schema.Items.Schema
		}
		kind = kind.Elem()
	}
	if kind.Kind() != reflect.Struct || kind == reflect.TypeOf(metav1.Time{}) || kind == reflect.TypeOf(metav1.Duration{}) {
		return
	}
	for index := range kind.NumField() {
		field := kind.Field(index)
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "" && field.Anonymous {
			requireDeclared(t, path, field.Type, schema)
			continue
		}
		if name == "" || name == "-" {
			continue
		}
		declared, ok := schema.Properties[name]
		if !ok {
			t.Errorf("%s: the CRD declares no %s", path, name)
			continue
		}
		requireDeclared(t, path+"."+name, field.Type, declared)
	}
}
