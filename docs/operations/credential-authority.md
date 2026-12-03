# SRV2 single-host credential authority

Scope: one physical host, one member cluster, one `fleet-coordination`
namespace, one immutable owner decision, no online transfer. Other projects
may have perfectly valid provider approvals; they cannot publish site decisions.
The project comes from the issuer's routed provider client, never from the
requesting Pod. `-exclusive-provider-kubeconfig` selects that reader, not an
owner. Leave provider and journal admission checks enabled.

The running-host binding, its pinned Secret references and the pre-admission
fence observer are removed from the provider API and custody. Custody no
longer stores a site binding, and routing is static configuration. The steps
below describe the member-side authority object only.

## Install once, outside GitOps

1. Freeze publication and delivery. Stop all earlier issuers and workers,
   drain pending requests and cached grants, and independently verify no
   other authorizer, Secret mount, copied credential or legacy executor can
   serve either credential or reach the same hardware. Rotate any credentials
   that may already have been released. RBAC and old binaries do not consult
   this gate. Without exclusive control of those paths, **do not enable**.
2. Use an already initialized, site-admin-protected journal. Verify its server
   UID and immutable `status.memberBinding` against independently reviewed
   project, cell and Device. Only the site initializer may set initial status;
   do not grant worker access until after initialization. Never interpret a
   missing journal as virgin history. Independently verify physical endpoints,
   BMC and host/key pins, and both exact Secret names and API-assigned UIDs.
   An approval, a label, or the first provider to ask cannot supply these facts.
3. Site admin: **create**, never apply/replace, one core/v1 ConfigMap named
   `fleet-credential-authority` in `fleet-coordination`, `immutable: true`,
   no ownerReferences. Its string `data` keys are `mode: single-host-v1`,
   `cell`, `project`, `device` (namespace/name), and `binding` (the JSON object
   the site reviewed,
   independently populated, no Secret bytes). Example runtime command using
   private **non-secret** binding input and synthetic identifiers:

   ```sh
   kubectl create configmap fleet-credential-authority -n fleet-coordination \
     --from-literal=mode=single-host-v1 --from-literal=cell=west \
     --from-literal=project=provider-a --from-literal=device=assets/srv2 \
     --from-file=binding=/private/reviewed-binding.json --dry-run=client -o json |
     jq '.immutable=true' | kubectl create -f -
   ```

   Create-if-absent serializes competing publications. AlreadyExists or an
   uncertain outcome requires owner inspection; never delete and retry. No
   issuer, provider, worker or automated pruner may create, mutate or delete
   this object or its namespace. A second object under a different name cannot
   authorize an alias endpoint, duplicate key, Secret copy or second journal.
   Legacy-only cells must instead create the same immutable singleton with
   only `cell` and `mode: legacy-v1`. An absent or unreadable singleton denies
   **both** credential paths. Legacy launch listing is not a release grant.
4. Give each reviewer GET on this named ConfigMap only; give only the approval reviewer
   additional named GET on the two Secrets, one Role in each Secret namespace.
   No Secret LIST is required. Kubernetes does not have a metadata-only RBAC
   verb: the issuer is privileged, though its core Secret client requests only
   object metadata. Kubernetes GET is by namespace/name, not UID; compare the
   returned server UID to the independent site pin, and reject termination or
   replacement. Configure the issuer's `-bmc-credential-namespace` accordingly.
   A worker still needs its live Pod, exact bound launch and journal claim or
   intent. Forbid deletion, replacement and data edits of serving Secrets;
   a named GET authorization is not a storage read conditioned on UID. The
   worker must also verify actual credential and host pins before use.

This is not a multi-host registry, online revocation barrier, journal bootstrap
or proof of exclusive physical access across clusters. The singleton deliberately
cannot be extended or reassigned online. To support that, implement atomic
publication of all intersecting physical/credential identities and a fenced,
quiescent transition. No cell-owner filesystem ledger or per-Device Git file
is consumed by this issuer. Keep site records for disaster recovery independently.
