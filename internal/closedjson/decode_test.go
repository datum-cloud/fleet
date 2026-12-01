package closedjson

import "testing"

type leaf struct {
	Origin string `json:"origin"`
}
type contract struct {
	Schema   string          `json:"schema"`
	Nested   leaf            `json:"nested"`
	Optional *leaf           `json:"optional,omitempty"`
	Items    []leaf          `json:"items"`
	Array    [1]leaf         `json:"array"`
	Map      map[string]leaf `json:"map"`
}

func TestDecodeExactFields(t *testing.T) {
	for _, raw := range []string{
		`{}`, `{"schema":"v2","nested":{"origin":"a"}}`,
		`{"optional":null}`, `{"optional":{"origin":"a"}}`,
		`{"items":[{"origin":"a"}],"array":[{"origin":"b"}]}`,
		`{"map":{"a":{"origin":"a"},"A":{"origin":"b"}}}`,
	} {
		t.Run(raw, func(t *testing.T) {
			var v contract
			if err := Decode([]byte(raw), &v); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, raw := range []string{
		`{"SCHEMA":"v2"}`, `{"schema":"v2","SCHEMA":"v3"}`,
		`{"Schema":"v2"}`, `{"unknown":null}`, `{"schema":"v2","schema":"v3"}`,
		`{"nested":{"origin":"a","ORIGIN":"b"}}`,
		`{"optional":{"ORIGIN":"b"}}`, `{"OPTIONAL":null}`,
		`{"items":[{"ORIGIN":"b"}]}`, `{"array":[{"ORIGIN":"b"}]}`,
		`{"map":{"free-key":{"ORIGIN":"b"}}}`,
		`{"map":{"a":{"origin":"a"},"a":{"origin":"b"}}}`,
		`{"nested":{"origin":"a","\u006frigin":"b"}}`,
		`{"items":[{"unknown":true}]}`, `{} {}`, `{} trailing`, `{"schema":`,
	} {
		t.Run(raw, func(t *testing.T) {
			var v contract
			if err := Decode([]byte(raw), &v); err == nil {
				t.Fatal("accepted invalid closed JSON")
			}
		})
	}
}
