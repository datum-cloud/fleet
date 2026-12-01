package redfishwork

import (
	"context"
	"encoding/json"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/site"
	"net/http"
	"net/http/httptest"
	"testing"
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
