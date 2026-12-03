package guestinstall

import "testing"

func TestDecodeExactContractFields(t *testing.T) {
	for _, raw := range []string{`{"origin":"a","ORIGIN":"b"}`, `{"Origin":"a"}`, `{"origin":"a","origin":"b"}`, `{"extra":true}`, `{} {}`} {
		var v Bootstrap
		if err := Decode([]byte(raw), &v); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	for _, raw := range []string{`{"schema":"v2","SCHEMA":"v3"}`, `{"expected":{"operationUID":"a","OperationUID":"b"}}`, `{"config":{"SCHEMA":"v2"}}`} {
		var v Document
		if err := Decode([]byte(raw), &v); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	var v Bootstrap
	if err := Decode([]byte(`{"origin":"a","operationKey":"b","token":"c","caFile":"d"}`), &v); err != nil || v.Origin != "a" {
		t.Fatalf("exact fields: %+v, %v", v, err)
	}
}
