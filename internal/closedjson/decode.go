// Package closedjson decodes versioned contracts with exact JSON field names.
package closedjson

import (
	"errors"

	json "sigs.k8s.io/json"
)

// Decode rejects unknown fields (including case aliases), duplicate fields and
// trailing data. Matching follows JSON tags recursively through structs, maps,
// arrays and pointers; map keys remain arbitrary, case-sensitive data.
// Callers must enforce their document size limits before decoding and must not
// use target when an error is returned. Custom JSON unmarshallers own validation
// of their contents, as with encoding/json.
func Decode(raw []byte, target any) error {
	strict, err := json.UnmarshalStrict(raw, target, json.DisallowDuplicateFields, json.DisallowUnknownFields)
	if err != nil {
		return err
	}
	return errors.Join(strict...)
}
