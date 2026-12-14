# Proposal migration record

The proposal was imported into this repository for continued design review and
implementation. It remains provisional. Moving it does not accept the design,
implement its APIs, or authorize infrastructure changes.

Environment-specific deployment and migration configuration belongs to the
deploying repository, not here.

## Post-import amendments

- 2026-12-14: Pages whose examples changed say so in their provenance banner.
  The changes, which leave the proposal text as written:
  - Example YAML for a kind with no CRD carries a `PROPOSED KIND` comment.
    Physical inventory examples whose kinds ship in another shape carry
    `PROPOSED SHAPE`, as does the `MachineImage` example: its CRD is in
    `metal.datumapis.com` with another shape.
  - The capacity `ex1-r12-srv01` is `ex1-r12-u20-server`, named for its
    DeviceClaim, and the allocation policy `Eligible` is `Enabled`.
  - Machine examples name project Networks in `networkInterfaces` in place of
    `NetworkAttachment`, `networkAttachmentRefs`, `siteRef` and
    `initialInstallationRef`, which Fleet does not implement. A Site lists its
    Facilities in place of a label selector.
  - Machine, Installation, MachineCapacity, MachineClass and MachineProfile
    status uses the implemented phases, conditions and reasons.
  - The owned-server Rack, DeviceClaim, Cable and Device examples use the
    current fields. DeviceClaim and Cable verification output, which has no
    status in the current CRDs, is kept as a commented proposal.
  - The Installation examples with a `Ready` status set no
    `bootstrapConfigRef`: Fleet's manager refuses an Installation that sets one
    with `UnsupportedInstallation`. The bootstrap Secret example is marked
    proposed.
  - The machine lifecycle [source review](machine-lifecycle-source-review.md)
    moved here as provenance.

- 2026-12-10: The provider-side `MachineClass` in these pages is
  `MachineOffering` in `provider.metal.datumapis.com` in the implementation, with
  `MachineOfferingAssignment` granting access. A consumer `MachineClass` is only
  the published view, with `spec.source` of `publisherRef` and
  `machineOfferingRef`. The proposal text keeps its original wording, and the
  example YAML uses the implemented kinds. The `omni.fleet.datumapis.com` group
  in the cluster examples is illustrative, and the cluster, pool, node-claim,
  rollout and node-service kinds have no CRDs. Provider names in the examples are
  invented. See the [machine lifecycle
  enhancement](../../enhancements/machine-lifecycle/README.md).

- 2026-11-21: Removed record provenance from the physical inventory API. Records
  no longer carry `spec.provenance`, Device `identity.sourceIdentity`, component
  `sourceRef`, or an import method on reported placement, and the offline import
  tooling was deleted. Who changed a record comes from resource audit logs and
  when it was created from `metadata.creationTimestamp`; writers that need to
  remember where facts came from keep that on their own labels and annotations.
  See [physical inventory](../../operations/physical-inventory.md).

- 2026-11-20: Added the limited [observational physical inventory implementation](../../operations/physical-inventory.md).
  Six record kinds, typed components, partial placement and read-only staff
  relationships are implemented separately from this proposal's acceptance,
  reservations, verification and lifecycle controllers. Legacy identities/bindings remain intact;
  no live source parity, deployed readiness or hardware qualification is asserted.

- 2026-11-20: Expanded the existing [inventory proposal](inventory.md) with the
  six physical contracts, partial placement, typed components, circuit-boundary
  proposals, evidence and qualification requirements. Recorded the pinned
  manual-record implementation's claim-lifetime and authority migration gates.
  These remain proposed contracts,
  not implementation changes or proof of live-data parity. The proposal keeps
  the design narrative; field details, examples, migration evidence and test
  cases are retained in its [reference appendix](inventory-reference.md).
- 2026-11-17: MachineProfile CPU cores and memory capacity changed from `min`
  ranges to exact requests, with the resolved request pinned in Machine status.
  The `standard-metal` example and the capacity publication text were updated
  to match the [machine lifecycle enhancement](../../enhancements/machine-lifecycle/README.md).

## Review points carried forward

### Unresolved provider network fact contract

A review asks for provider-assigned uplinks, gateways, peer ASNs, and peer
addresses to be modeled as normalized observations. Addresses the operator
assigns remain IPAM intent; routing policy remains networking intent. Define the
observation shape, separate facts from policy in the adoption example, and
resolve how IPAM discrepancies are reported without pretending the operator can
change provider assignments. The proposal text does not silently resolve that
review request.

### Node service follow-ups reflected in the imported text

A review of the extension requested four clarifications. The imported text
adds:

- All gated slots ready to open the readiness gate after join/reboot/reinstall/
  replacement; at least one ready slot per service to keep it open afterward.
- A regional broker/storage and writer prerequisite before expansion to another
  region. The regional control-plane writer still needs tracked implementation work.
- Predecessor fencing evidence and a `FencingStuck` path.
- Operator ownership of procurement policy and proposed pilot guardrail values.

These textual responses are preserved, not treated as proof of a completed
implementation or a new reviewer approval. In particular, clarify replacement
joining versus activation of shared identity, and how a stuck occupied logical
slot interacts with demand-based pool sizing. These are implementation questions
identified in the [design context](../../architecture/design.md), separate from the original
reviewer's requests.

## Continuing review

Review and amend the [service proposal](README.md) in this repository. Open design
questions in each companion document and the [design context](../../architecture/design.md)
remain unresolved unless a subsequent change explicitly records a decision.
