package guestproof

import "testing"

func TestDecodeClosedAndNativeFields(t *testing.T) {
	type observation struct {
		Schema string `json:"schema"`
		Items  []struct {
			Origin string `json:"origin"`
		} `json:"items"`
	}
	for _, raw := range []string{`{"schema":"v2","SCHEMA":"v3"}`, `{"items":[{"origin":"a","ORIGIN":"b"}]}`, `{"extra":true}`} {
		var v observation
		if err := decode([]byte(raw), &v, true); err == nil {
			t.Fatalf("closed accepted %s", raw)
		}
		if err := decode([]byte(raw), &v, false); err != nil {
			t.Fatalf("native rejected %s: %v", raw, err)
		}
	}
	for _, closed := range []bool{false, true} {
		for _, raw := range []string{`{"schema":"a","schema":"b"}`, `{"items":[{"origin":"a","origin":"b"}]}`, `{} {}`} {
			var v observation
			if err := decode([]byte(raw), &v, closed); err == nil {
				t.Fatalf("closed=%v accepted %s", closed, raw)
			}
		}
		var v observation
		if err := decode([]byte(`{"schema":"v2","items":[{"origin":"a"}]}`), &v, closed); err != nil || v.Items[0].Origin != "a" {
			t.Fatalf("exact fields: %+v, %v", v, err)
		}
	}
}
