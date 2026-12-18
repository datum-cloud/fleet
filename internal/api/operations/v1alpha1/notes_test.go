package v1alpha1

import (
	"slices"
	"strings"
	"testing"
)

// TestAssetNoteCRDMatchesTypes keeps the packaged CRD in step with the Go
// lists the portal and tools read: the target kinds a note may name and the
// fields a note list may select on.
func TestAssetNoteCRDMatchesTypes(t *testing.T) {
	crd := loadCRDs(t)["AssetNote"]
	if crd == nil {
		t.Fatal("no AssetNote CRD")
	}
	version := crd.Spec.Versions[0]
	var selectable []string
	for _, field := range version.SelectableFields {
		selectable = append(selectable, strings.TrimPrefix(field.JSONPath, "."))
	}
	if !slices.Equal(selectable, AssetNoteSelectableFields) {
		t.Fatalf("selectable fields = %v, want %v", selectable, AssetNoteSelectableFields)
	}
	target := version.Schema.OpenAPIV3Schema.Properties["spec"].Properties["targetRef"]
	if len(target.XValidations) != 1 {
		t.Fatalf("targetRef rules = %v", target.XValidations)
	}
	rule := target.XValidations[0].Rule
	clauses := 0
	for group, kinds := range AssetNoteTargetKinds {
		clauses++
		if !strings.Contains(rule, "self.apiGroup == '"+group+"'") {
			t.Fatalf("the targetRef rule does not name group %s: %s", group, rule)
		}
		for _, kind := range kinds {
			if !strings.Contains(rule, "'"+kind+"'") {
				t.Fatalf("the targetRef rule does not allow %s/%s: %s", group, kind, rule)
			}
		}
	}
	if strings.Count(rule, "self.apiGroup ==") != clauses {
		t.Fatalf("the targetRef rule names groups the types do not: %s", rule)
	}
	if !slices.Equal(target.Required, []string{"apiGroup", "kind", "name", "uid"}) {
		t.Fatalf("targetRef required = %v", target.Required)
	}
	spec := version.Schema.OpenAPIV3Schema.Properties["spec"]
	var types []string
	for _, value := range spec.Properties["type"].Enum {
		types = append(types, strings.Trim(string(value.Raw), `"`))
	}
	if !slices.Equal(types, []string{string(AssetNoteTypeNote), string(AssetNoteTypeWipeRecord), string(AssetNoteTypeTicket)}) {
		t.Fatalf("note types = %v", types)
	}
	if url := spec.Properties["links"].Items.Schema.Properties["url"]; url.Pattern != `^https://[^\s]+$` {
		t.Fatalf("a link must be an HTTPS address: %q", url.Pattern)
	}
}
