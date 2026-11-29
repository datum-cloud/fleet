package api

// TypedReference names an object by API group, kind and name, with no UID,
// in the shape of Milo's ResourceClaim consumerRef. An empty APIGroup is the
// core group.
type TypedReference struct {
	APIGroup string `json:"apiGroup"`
	Kind     string `json:"kind"`
	Name     string `json:"name"`
}
