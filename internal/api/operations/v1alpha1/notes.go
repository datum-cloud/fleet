package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// AssetNote is a note a person or tool writes about one physical record in
// the provider project: a disk swap, a wipe record, a ticket or an as-built
// link. It is immutable: a correction is a new note. Admission sets its
// author to the authenticated caller, so nobody can write a note in another
// person's name. Only a note admin may delete one.
//
// A note is not an operation: it asks for nothing and nothing acts on it.
type AssetNote struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              AssetNoteSpec `json:"spec"`
}

type AssetNoteSpec struct {
	// Author is the authenticated caller who wrote the note. In Milo the
	// note author webhook writes it on create, replacing any value the
	// client sent; a plain cluster refuses a create whose author is not the
	// caller.
	Author Creator `json:"author"`
	// TargetRef is the record the note is about, in the note's namespace.
	TargetRef AssetNoteTarget `json:"targetRef"`
	// Type says what the note records.
	Type AssetNoteType `json:"type"`
	// Text is the note itself, as plain text.
	Text string `json:"text"`
	// Links point at things the note refers to, such as a ticket, a photo
	// or an as-built document. Fleet stores only the address.
	Links []AssetNoteLink `json:"links,omitempty"`
}

// AssetNoteTarget names one record by group, kind, name and UID. The UID
// keeps a note with the record it was written about: a record later created
// under the same name is a different asset and does not inherit its notes.
type AssetNoteTarget struct {
	APIGroup string `json:"apiGroup"`
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	UID      string `json:"uid"`
}

// AssetNoteType says what a note records.
type AssetNoteType string

const (
	// AssetNoteTypeNote is a free note, such as a disk swap or a visit.
	AssetNoteTypeNote AssetNoteType = "Note"
	// AssetNoteTypeWipeRecord records a wipe done outside Fleet's own
	// DeviceWipe, such as one by hand or by another tool.
	AssetNoteTypeWipeRecord AssetNoteType = "WipeRecord"
	// AssetNoteTypeTicket links the record to a ticket.
	AssetNoteTypeTicket AssetNoteType = "Ticket"
)

// AssetNoteLink is one HTTPS address and an optional title to show for it.
type AssetNoteLink struct {
	URL   string `json:"url"`
	Title string `json:"title,omitempty"`
}

// AssetNoteTargetKinds are the records a note may be about, by API group.
// The CRD allows only these; a new kind is added to both.
var AssetNoteTargetKinds = map[string][]string{
	GroupVersion.Group:    {"Device", "DeviceClaim", "Site", "Facility", "Rack", "PowerPanel", "PowerFeed", "Cable", "Manufacturer", "DeviceType"},
	"metal.datumapis.com": {"MachineCapacity"},
}

// AssetNoteSelectableFields are the fields a note list may select on, as in
// `kubectl get assetnotes --field-selector spec.targetRef.uid=<uid>`.
var AssetNoteSelectableFields = []string{"spec.targetRef.apiGroup", "spec.targetRef.kind", "spec.targetRef.name", "spec.targetRef.uid", "spec.type"}

type AssetNoteList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AssetNote `json:"items"`
}

func (in *AssetNote) DeepCopyObject() runtime.Object     { return deepCopy(in) }
func (in *AssetNoteList) DeepCopyObject() runtime.Object { return deepCopy(in) }

func addNotes(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &AssetNote{}, &AssetNoteList{})
	return nil
}
