package siteapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

// TestProgressIsOfferedUntilForgottenOrReplaced: the site API offers a
// running operation's progress beside final results. Forgetting it deletes
// only the progress, and the final result replaces it.
func TestProgressIsOfferedUntilForgottenOrReplaced(t *testing.T) {
	store := site.NewStore(nil)
	results := site.NewResults(store)
	server := httptest.NewServer(Handler(&Dispatcher{}, store, results, nil, "", func() (string, error) { return "synthetic-token", nil }))
	defer server.Close()
	client, err := NewClient(server.URL, func() (string, error) { return "synthetic-token", nil }, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	device := "fleet-provider/server-example-001"
	operation := ops.OperationReference{Kind: "DeviceManagementSession", Name: "allocation-a-session-1"}
	progress := custody.SiteResult{Site: "site-a", Device: "server-example-001", Operation: operation, Fence: 2, Phase: ops.PhaseDispatched, Evidence: json.RawMessage(`{"progress":1}`)}
	if err := results.Progress(device, progress); err != nil {
		t.Fatal(err)
	}
	held, err := client.Results(ctx)
	if err != nil || len(held) != 1 || held[0].Result.Phase != ops.PhaseDispatched {
		t.Fatalf("results = %+v, %v", held, err)
	}
	if err := client.Forget(ctx, held[0]); err != nil {
		t.Fatal(err)
	}
	if held, _ := client.Results(ctx); len(held) != 0 {
		t.Fatalf("forgotten progress is still offered: %+v", held)
	}
	if err := results.Progress(device, progress); err != nil {
		t.Fatal(err)
	}
	final := progress
	final.Phase, final.Evidence = ops.PhaseSucceeded, json.RawMessage(`{}`)
	if _, err := results.Put(device, final); err != nil {
		t.Fatal(err)
	}
	if err := results.Progress(device, progress); err != nil {
		t.Fatal(err)
	}
	held, err = client.Results(ctx)
	if err != nil || len(held) != 1 || held[0].Result.Phase != ops.PhaseSucceeded {
		t.Fatalf("results after the final result = %+v, %v", held, err)
	}
}
