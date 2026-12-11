# Acceptance implementation coverage

The detailed inventory in
[`docs/enhancements/machine-lifecycle/acceptance-tests.md`](../../docs/enhancements/machine-lifecycle/acceptance-tests.md)
is authoritative. This table distinguishes executable safeguards from live
integration evidence.

| Area | Executable evidence | Current state |
| --- | --- | --- |
| Exact provider and two-consumer Project lifetimes | Config validation requires distinct names and UIDs | Offline verified only |
| Exact Fleet and Milo revisions and images | Config validation requires commit revisions and image digests | Offline verified only |
| Missing authority cannot become success | `TestRunBlocksBeforeLiveScenario` | Verified fail-closed |
| Invalid or ambient credentials cannot start | Config requires explicit absolute credential paths | Verified fail-closed; files are not loaded |
| Sanitized evidence | `TestEvidenceExcludesCredentialPathsAndUsesRestrictedModes`, `TestResultRejectsFreeFormEvidencePayloads`, `TestVerifyEvidenceContentRejectsNonCanonicalArtifacts`, and `TestVerifyEvidenceUsesOneHeldDescriptorSnapshot` | Closed reason/blocker codes and one bounded held-descriptor snapshot verified |
| Bounded config input | `TestLoadConfigRejectsOversizedFileBeforeDecode`, `TestLoadConfigRejectsUnsafePathsAndModes`, and `TestLoadConfigAncestorSwapCannotRedirectHeldWalk` | Owner-only component-walked descriptor read is bounded before decode |
| False-success prevention | `TestResultPassedRequiresExactCompletePhases` and `TestResultRejectsContradictoryPhaseGrammar` | Exact terminal phase grammar verified |
| Status/error consistency | `TestValidateOutcomeRejectsEveryStatusErrorMismatch` | All result/error combinations verified |
| Workflow log sanitization | `TestLiveDoesNotPrintRawExecutionError` | Fixed reviewed failure code only |
| Fresh exact artifacts | `TestEvidenceDirectoryMustBeFreshAndExact` | Verified |
| Credential path aliases and modes | `TestCredentialFilesRejectLexicalAndFilesystemAliases` | Already-open no-follow descriptors, re-stat, owner-only mode, and parent/final symlink rejection verified |
| Manual workflow boundary | `TestValidateRepositoryProtectsWorkflowBoundary` | Reviewed pins, run-unique absent output, live-step-only config, and exact upload allowlist verified |
| Two consumers competing for one machine | No live executor | Blocked |
| IAM, entitlement, quota, revocation ordering | Owning-service protocols unavailable | Blocked |
| NSO/IPAM allocation and Galactic programming | No production authorization or location integration | Blocked |
| Install, reinstall, lost response, restart, and stale worker | Unit contracts exist elsewhere; no live executor | Blocked |
| Cleanup, quota settlement, reuse, and project purge | Purge and protected-custody protocols unavailable | Blocked |

Offline validation is not Milo acceptance. No row becomes accepted until the
required owning service participates in a protected live run and the sanitized
result reports every required phase `Passed`.

## Device custody and operations

These are the acceptance tests of [#174 at `d4d17f9`](https://github.com/datum-cloud/fleet/pull/174).
Increment A covers them against a real API server, and Increment B covers the
site side in unit tests. Increment C runs allocation, installation, release and
reuse end to end. Increment D adds the failure scenarios to both multi-plane
runs, the local VM and the Redfish lab, through real Milo project APIs, Karmada
and the site. See [device custody](../../docs/development/device-custody.md#tests)
and the [multi-plane phases](../../docs/operations/multiplane.md#acceptance-phases).

"Nothing sent" in a phase means the site journal, the hypervisor's running
domains and its QEMU logs are unchanged in both runs, and the lab BMC audit
holds no new effect in the Redfish run. Whether both runs passed every phase
at a given head is recorded in the [device custody
status](../../docs/development/device-custody.md#status).

| #174 acceptance test | Executable evidence | Current state |
| --- | --- | --- |
| Two allocators race for one server; one wins | `TestConcurrency`, `TestConcurrentAllocatorsOneWinner`; the `verify-contention` phase | Envtest verified for true concurrency. The phase checks that two consumers contend and custody names the one MachineAllocation |
| An allocator retries after a lost response and claims no second server | `TestConcurrency`, `TestAnAllocationThatLostItsDeviceIsReplaced` | Envtest verified; the allocation is named from the Machine UID, so a retry finds the same one |
| A staff operation names a customer allocation and is refused | `TestAdmissionPreconditions`, with the test-only staff kind; `TestPowerOperations` | Envtest verified, including for staff power; end to end deferred to the power worker |
| A staff operation targets an allocated or releasing server and is refused, nothing sent | `TestAdmissionPreconditions` | Envtest verified. No multi-plane phase runs it |
| A worker passes its deadline and the operation ends `Failed` with the fence raised | `TestLifecycle`, `TestAWorkerStoppedAtItsDeadlineClosesItsAdmission`; the `deadline-failed` and `deadline-released` phases | Envtest verified. The phases check that the installation ends `Failed` with `DeadlineExceeded`, that custody keeps the Device for release and the site stopped the work, and that the release wipe is admitted above the failed fence |
| A delayed worker's step after a newer admission is refused by the journal | `TestTwoWorkersOnOneDevice`, `TestANewerFenceStopsTheOlderWorker`, `TestStoreRefusesOlderFences`; the `delivery-faults` phase | Unit verified. The phase checks that the site starts no assignment below the stored fence, with nothing sent |
| A TLS pin mismatch or an identity mismatch sends nothing | `TestPinMismatchSendsNothing`, `TestIdentityMismatchSendsNothing`; the `redfish-discovery-faults` phase | Unit verified against TLS servers. The Redfish run's phase checks that a key other than the pin reaches no request, and that a swapped or unknown identity sends only reads |
| A Machine deleted during installation; release waits for the installation | `TestLifecycle`; the `machine-delete`, `deadline-failed` and `deadline-released` phases | Envtest verified. The phases check that release holds the Device with the installation active and no wipe, that the release wipes after the installation fails, and that the Machine is gone |
| No staff role can read a bootstrap payload | `TestRolesKeepOneWriterAndKeepStaffFromCustomerSecrets`; the `staff-access` phase | Role definitions verified. The phase checks that staff are forbidden Secrets and every write. Payloads are delivered only to the site worker and installer; no staff role is granted read on them |
| A tenant cannot trigger an operation on hardware it does not hold (a review request beside #174's list) | `TestAdmissionPreconditions`; the `tenant-isolation` phase | Envtest verified. While consumer A holds the Device, the phase checks that consumer B's project serves no Device API, that the allocator refuses to install for B because B has no active allocation, and that an installation the Metal provider names for B's unheld allocation is refused for `HolderMismatch`, with the fence unchanged, nothing delivered and nothing sent |
| Importing a Device sends nothing and makes no capacity Available | `TestANewDeviceGetsFreeCustody`; the `import-inert` phase | Envtest verified. The phase checks that no operation, assignment, journal entry or, in the Redfish run, BMC effect exists. The capacity projector runs in the standalone, multi-plane and synthetic loops and writes capacity status from commissioning evidence; the fixture writes none |

The emulator lab cannot cover these:

- BMC TLS key rotation, or one key per server: the lab serves both targets from one BMC with one key, so only target A is a Device;
- vendor Redfish behavior, UEFI or real PXE firmware;
- real disks, wipe assurance or power reset evidence;
- clock skew between the coordinator and a site;
- more than one site serving a Device, or a site lost for good;
- true parallel races between processes, which envtest covers.

The multi-plane Milo registers no creator webhook, so the multi-plane runs do not prove it. None of these tests qualifies hardware.
