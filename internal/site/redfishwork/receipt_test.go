package redfishwork

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/site"
)

func TestReceiptObservations(t *testing.T) {
	for _, state := range []string{"absent", "passed", "failed", "duplicate", "stale", "foreign", "unavailable"} {
		t.Run(state, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var query receiptQuery
				if err := json.NewDecoder(r.Body).Decode(&query); err != nil || len(query.Challenge) != 64 || query.Assignment == "" || query.Receipt != "example" {
					t.Error("missing request binding")
				}
				reply := receiptReply{Query: query, State: state}
				switch state {
				case "stale":
					reply.Query.Challenge = "old"
					reply.State = "passed"
				case "foreign":
					reply.Query.Device = "other"
					reply.State = "passed"
				case "unavailable":
					w.WriteHeader(503)
				}
				json.NewEncoder(w).Encode(reply)
			}))
			defer server.Close()
			reader := receiptReader(server.Client(), server.URL)
			work := &site.Work{Assignment: site.Assignment{Device: "project/device", Fence: 7}}
			got, err := reader(context.Background(), work, Boot{Receipt: "example"})
			switch state {
			case "absent":
				if got != "" || err != nil {
					t.Fatal(got, err)
				}
			case "passed":
				if got != ops.BurnInPassed || err != nil {
					t.Fatal(got, err)
				}
			case "failed":
				if got != ops.BurnInFailed || err != nil {
					t.Fatal(got, err)
				}
			default:
				if err == nil {
					t.Fatal("accepted invalid observation")
				}
			}
		})
	}
}

func TestReceiptReaderRejectsAmbiguousReplies(t *testing.T) {
	for _, mutation := range []string{
		`"state":"passed","state":"absent"`, `"state":"absent","state":"passed"`,
		`"state":"failed","state":"passed"`, `"state":"passed","state":"failed"`,
		`"state":"absent","STATE":"passed"`, `"state":"absent","extra":false`,
		`"state":"absent"} {`, "nested-duplicate", "missing-binding", "null-binding",
	} {
		t.Run(mutation, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var query receiptQuery
				if err := json.NewDecoder(r.Body).Decode(&query); err != nil {
					t.Error(err)
					return
				}
				data, _ := json.Marshal(receiptReply{query, "absent"})
				text := string(data)
				switch mutation {
				case "nested-duplicate":
					text = strings.Replace(text, `"device":`, `"device":"other","device":`, 1)
				case "missing-binding":
					text = strings.Replace(text, `"systemUUID":"",`, "", 1)
				case "null-binding":
					text = strings.Replace(text, `"systemUUID":""`, `"systemUUID":null`, 1)
				default:
					text = strings.Replace(text, `"state":"absent"`, mutation, 1)
				}
				_, _ = w.Write([]byte(text))
			}))
			defer server.Close()
			reader := receiptReader(server.Client(), server.URL)
			if got, err := reader(context.Background(), &site.Work{}, Boot{Receipt: "example"}); err == nil || got != "" {
				t.Fatalf("accepted %s: %q, %v", mutation, got, err)
			}
		})
	}
}
