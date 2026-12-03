# Owner-authorized member launches

The optional `fleet-member-dispatch` binary decides which **assignment workers**
a site owner may launch. It is not an enrollment writer, observer, Job creator,
or Secret reader. It needs the current [owner ledger](member-enrollment.md)
read-only, not the device journal. No existing Deployment enables it.

Before serving credential reviews (including legacy), install the [cell credential authority](credential-authority.md). Run the owner reconciler in-cluster with `-cell CELL -project PROJECT -ledger
/owner/enrollments -reconcile-interval 10s`. Each stdout JSON line is the
complete desired set, not a list of additions. Each scan uses one owner ledger
snapshot. A failed ledger or API read, including a named 404 after listing,
emits no set; silence is not an instruction to retire workers. `-handoff NAME` instead emits
one current descriptor or exits unsuccessfully. Never interpret missing or
unknown permission as operation completion, successful cleanup or readiness.
The reconciler enumerates assignment handoffs; the named read under the owner
publication lock checks scope, binding, snapshot, exact input digest and
deadline. Report handoffs do not create workers. The launch account binds the
member object UID, exact delivered assignment bytes and confirmed enrollment
digest. Neither an account name nor a snapshot is a bearer credential.

An **external, site-owner-controlled launcher** must exclusively control the
worker namespace, immutable Pod template and account use. Consume descriptors
only from the trusted reconciler, never from a worker or the lab kro graph.
Create isolated launch accounts and Jobs, pass `site-worker --cell CELL
--handoff NAME --launch-account ACCOUNT`, set `serviceAccountName` to that same
account, restrict the handoff read to its exact name, and mount only approved
site runtime inputs. Enforce this pairing by admission; do not permit other Pod
creators, token minting, impersonation, exec, ephemeral containers, alternate
Secret mounts or writable owner mounts. Retire obsolete Jobs, Pods, accounts
and handoff permissions using UID-preconditioned deletes. Do not reuse a
retired account while old pods/tokens remain, roll back owner state, or launch
from the last snapshot after losing the issuer. An absent intent does not
prove an older process has stopped: custody still requires its fence evidence.

**Credential enforcement is online**, not a lasting Secret RoleBinding. Run
the owner binary separately with the same cell, project and ledger plus
`-review-listen :9443 -worker-namespace WORKERS -tls-cert SERVER_CERT
-tls-key SERVER_KEY -client-ca API_CLIENT_CA`. Supply a private client CA
dedicated solely to the member API server. Configure its authorization chain
to submit v1 SubjectAccessReviews to `/review` for core Secret requests from
that worker namespace **before** any authorizer that can allow them. Disable
authorized-response caching, fail closed on webhook failure, and do not grant
these identities Secret RBAC. Limit webhook matching to these requests to
avoid recursion. It needs direct handoff and worker Pod GETs, no Secret or
workload writes. Only discovery needs handoff LIST. Use Pod-bound service
account tokens with authenticated Pod name/UID extras. The reviewer checks
the running Pod incarnation, account, live handoff and current ledger on each
request. The existing commissioning grant remains a direct GET of the enrolled BMC Secret
(derived name only for legacy decisions without a retained name);
recovery receives **no** credential permission and never configures a runner
with hardware access. The worker rechecks the handoff during locked admission.

For SSH, the reviewer also needs direct GET of the selected DeviceCommissioningJournal (no write or Secret access). In the dedicated `fleet-running-host-ssh` namespace it grants an exact-name GET only for a current RunningHostSSH commissioning handoff with a claimed journal and outstanding `ssh-burnin` intent. Use the trusted member image's default entrypoint, a single container with the exact worker args shown above, no init or ephemeral containers, and an explicit literal `FLEET_BURNIN_METHOD=RunningHostSSH`. Enforce the image, Pod and token policy at admission; webhook authorization cannot secure an untrusted image or prevent a kubelet mounting a Secret. Exclude all other Secret readers from this namespace. Configure API auditing at metadata level only. The worker rechecks the route around its GET, checks Secret UID and client public-key pin in memory, then verifies the server host key during SSH authentication.

For **site-authority-bound RunningHostSSH** launches, configure the authorization webhook to also
match the worker namespace's requests for the virtual resource
`runninghostapprovals.coordination.fleet.datumapis.com` and its `sshintent`
subresource. No CRD or RBAC grant for that resource is needed or permitted.
The worker creates a `SelfSubjectAccessReview` for `get`, version `v1alpha1`,
with the coordination namespace and exact handoff name; the API server supplies
the authenticated Pod identity. The issuer checks the live provider binding,
handoff, account, Pod and journal; `sshintent` additionally requires the current
claim's outstanding SSH intent. Use fail-closed webhook ordering and disable
both allowed and denied decision caching. Do not match the review creation
itself. The exact BMC Secret GET requires the active claim; the exact SSH Secret
GET also requires SSH intent. Workers have no provider credentials.

Kubernetes authorizes Secret GETs by **name**, not returned UID. The site must
prevent replacement or reassignment of the named Secret while a decision is
live. Revoke access and quiesce outstanding reads and workers before replacing
it or repurposing it in place for another Device. The worker also verifies the returned Secret UID
and approved pin before hardware access. Revocation blocks subsequent checks;
it cannot retract bytes already read, cancel a request already authorized,
or establish a fence. Rotate credentials when terminating trust.

Not supplied or qualified here: site deployable image, installer, privileged
launcher/admission policy, API server webhook configuration and PKI, journal
genesis, observer/boot service credentials or physical hardware. Do not enable
this in staging by copying the lab dispatcher.

Offline checks: `go test -race ./cmd/fleet-member-dispatch ./cmd/fleet-multiplane
./internal/coordination ./internal/site/...` and `bash hack/validate-doc-links.sh`.

`TestApprovalWorkerBurnInAndRestart` starts with an unclaimed member journal and
checks that the issuer denies the SSH Secret before intent and after completion.
The worker uses a loopback SSH peer and Redfish simulator. The observer reads
the existing result outbox and the hub consumes simulated reflection: verified
shutdown delivers success; unreadable power state delivers `OutcomeUnknown`
without evidence. A fresh worker cannot repeat either effect. A journal receipt
alone cannot restore a missing outbox.
