# Completing a serial-only Device identity

**Implemented here: read-only evidence check.** Given a saved provider Device JSON, run `go run ./cmd/fleet-uuid-preflight < device.json`. It prints a candidate UUID, not a patch or permission to register capacity. It does not authenticate the input file; do not use output from a caller-supplied file as proof. No cluster or BMC connection is made. The Device CRD still rejects all identity updates.

A Device's last successful inventory can survive a failed discovery attempt. Require a single system from the latest attempt, the current endpoint and generation, a matching serial, a usable canonical UUID, and current authenticated, discovered, identity-matched and unique-key conditions. Use a conservative fifteen-minute freshness window; an older success is not proof. Do not use the anonymous service-root UUID.

**Proposed write contract, not enabled:**

1. Scope a separate completion permission to the provider and named Device. Re-read the server-owned Device and trusted discovery status, not a submitted observation. Pin Device UID, claim and resource version. Reject a request that also changes other fields.
2. Reserve the canonical UUID for that Device UID atomically across the registration provider scope. Cover ordinary Device creates with known UUIDs as well as completions; a list followed by a patch cannot exclude a concurrent claimant. Reject existing collisions and fail closed on incomplete scope. A failed or uncertain write retains the reservation until reconciled against the authoritative Device.
3. Allow only absent-to-verified `spec.identity.systemUUID`. Keep serial, model, manufacturer, unidentified marker and claim immutable. Never clear or replace a UUID. Require an importer reconciliation test proving the same Device UID and enriched UUID survive a serial-only source update before enabling any writer.
4. Install and verify fail-closed admission on all serving planes before changing the CRD transition rule. On rollback restore immutability before removing admission. No completion enables capacity, changes custody, starts commissioning or calls the BMC.

Registration continues to enforce its [existing eligibility contract](inventory-capacity-registration.md). A matching observation does not establish that hardware is idle or safe to wipe.
