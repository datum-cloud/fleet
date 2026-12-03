package runtimeproofv2

import "testing"

func TestDecodeExactContractFields(t *testing.T) {
	for _, raw := range []string{`{"receipt":{"schema":"v2","SCHEMA":"v3"}}`, `{"expected":{"OperationUID":"a"}}`, `{"receipt":{"schema":"a","schema":"b"}}`, `{"unknown":true}`, `{} {}`} {
		var v Accepted
		if err := decode([]byte(raw), &v); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	var v Accepted
	if err := decode([]byte(`{"expected":{"operationUID":"a"},"receipt":{"schema":"v2"}}`), &v); err != nil || v.Expected.OperationUID != "a" {
		t.Fatalf("exact fields: %+v, %v", v, err)
	}
}
