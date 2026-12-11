# Acceptance tests

Required validation for the [machine lifecycle contract](README.md). Each row
names the scenario, the tests that cover it today, and what remains. Tests named
without a path are Go tests in `internal/`. The envtest suites run against a real
API server, and the standalone and multi-plane runs add end-to-end phases; see
the [implementation status](../../development/README.md#build-test-and-run) and
[acceptance coverage](../../../test/acceptance/coverage.md).

The proposed PXE and Redfish extension has its own [cross-system acceptance
scenarios](../pxe-installation/README.md#acceptance-tests). They are not
implemented.

The end-to-end scenario uses two consumer projects competing for one provider
machine. One Machine binds while the other stays pending. The winner installs,
reinstalls, and releases; the waiting consumer acquires the machine only after
cleanup. The simulator persists state independently of Fleet. The multi-plane
runs restart components, lose responses, and delay old workers to verify
recovery. They run through native Milo project APIs, but not through Milo's IAM,
entitlement, or quota services.

"No test yet" means the scenario is required and nothing covers it. Scenarios
that depend on Milo IAM, entitlement, or quota ordering stay blocked until those
services take part in a live run.

## Tenancy and access

| Scenario | Covered by | State |
| --- | --- | --- |
| Projects reuse object names, or recreate projects and namespaces: isolate CRUD, caches, and status; reject stale-lifetime work | `TestTwoProjectsRemainIsolated`, `TestNothingIsReleasedThroughARecreatedProject`, `TestRouteRejectsRecreatedDependencyLifetime`, `TestAMachineRecreatedUnderTheNameDoesNotKeepTheEarlierOnesServer` | Covered. Forged project context through real Milo: no test yet |
| A consumer lacks source use, or two principals hold different grants: deny effects and disclosure | `TestAcquisitionFollowsEachProjectsGrants`, `TestNamingAnUngrantedOfferingRevealsNothing`, `TestSuspendingAccessBlocksOnlyNewAllocations` | Covered for assignments and reservations. Milo IAM source use: no test yet |
| One profile serves several classes or projects | `TestPublisherGivesEachConsumerOnlyWhatItsAssignmentsGrant`, `TestPublisherSelectedVersusAllSupported` | Covered |
| References are names; no spec holds an object UID | `TestTheAllocationAuthorityNamesNoIncarnation`, `TestNoPublicationSpecHoldsAUID` | Covered |
| A consumer copies a named profile or reuses its name | `TestAPublishedProfileUnderAnotherNameIsNotAcquired`, `TestPublisherDoesNotAdoptConflictingConsumerObjects`, `TestForgedPublicationProvenanceGrantsNothing` | Covered |
| A provider recreates an allowed profile under the same name | `TestARecreatedOfferingReplacesThePublishersOwnClass`, `TestStagingPreservesPinnedRequestAndRejectsConflictingProfile` | Partly: the recreated offering and the pinned request are covered, not an edited profile entry |
| Custom profiles are disabled or unsupported | `TestAcquisitionFollowsEachProjectsGrants` | Covered for grants. An unverifiable provider configuration has no model |
| Inactive entitlement or suspension blocks new work and keeps cleanup | `TestMetalEntitlementFailsClosed`, `TestSuspendingAccessBlocksOnlyNewAllocations` | Partly: the unpackaged preflight check and assignment suspension. Project suspension: no test yet |

## Requests, supply and allocation

| Scenario | Covered by | State |
| --- | --- | --- |
| Profiles require exact cores and memory | `TestMachineProfileAcceptsOnlyExactCPUAndMemory` | Covered for CPU and memory |
| Profiles require per-device GPU memory or several disks: reject aggregate-only matches and missing observations | none | No test yet |
| Profile deletion, hardware drift, or catalog changes after admission | `TestStagingPreservesPinnedRequestAndRejectsConflictingProfile`, `TestPinnedRequestedHardwareSurvivesRestart`, `TestABoundAllocationKeepsItsServerWhenTheCapacityMoves` | Covered |
| Two projects, overlapping classes, or duplicate enrollment target one asset: commit one allocation | `TestConcurrentAllocatorsOneWinner`, `TestConcurrency` (custody), `TestADuplicateDeviceWithdrawsTheOffer`, `TestADuplicateInAnotherNamespaceCounts` | Covered |
| Replicas reconcile one Machine after a lost response: one allocation, one server | `TestConcurrency`, `TestAnAllocationThatLostItsDeviceIsReplaced`, `TestTheRecordIsWrittenBeforeTheClaim` | Covered |
| Revocation, deletion, or policy withdrawal races allocation | `TestAReservationMadeAfterSelectionWithdrawsTheAllocation`, `TestAnAllocationOnDisabledCapacityIsWithdrawn`, `TestDisablingAfterTheLastCheckDoesNotStopTheClaim` | Partly: capacity and reservation races. IAM, entitlement, and quota ordering through real Milo: no test yet |
| Quota is held while a Machine waits and released when it goes | `TestAMachineDeletedWhileWaitingReleasesItsQuota`, `TestAWaitingMachinesQuotaIsReleasedWhenItGoes`, `TestTheQuotaClaimIsNamedFromTheMachineAndGrantedOnce` | Covered for the claim. No packaged mode configures quota, so no end-to-end run exists |
| A denied quota claim produces no effects and settles the same hold | none | No test yet |
| Evidence goes stale without a spec change: `Healthy=False` with `DiscoveryNotCurrent`, and the server is not offered | `TestOnlyEvidenceOffersCapacity`, `TestAServerWithoutAHardwareIDIsNeverOffered` | Partly: the offer follows live evidence. The `DiscoveryNotCurrent` condition has no test; no projector-staleness safeguard exists |
| A stopped capacity projector cannot make a server allocatable | `TestOnlyEvidenceOffersCapacity` | Covered: the allocator reads evidence, not conditions |

## Networking

| Scenario | Covered by | State |
| --- | --- | --- |
| Existing project networks, namespace reuse, or a foreign reference: check use in the named namespace | `TestCheckRefusesAnotherTenantsNetworkAndFailsClosed`, `TestMachineInterfacesAttachThroughNSO` | Covered |
| Several interfaces, or an unsupported address family: report per interface | `TestNSOHasNoPhysicalAttachmentMode`, `TestInterfacesWithoutANetworkOwnerReserveNothing` | Partly: no multi-interface per-family test yet |
| An address without programming is not attached | none | No test yet |
| Lost network responses recover the same assignments | `TestAttachKeepsProvenUIDsWhenALaterInterfaceFails` | Covered |
| Assignment drift or stale network evidence blocks effects | none | No test yet |
| Reinstall, network deletion, or release with a reserved address | `TestAllocateInstallReleaseReuse`, `TestAnNSOReleaseIsVerifiedAfterTheClaimIsGone` | Covered |
| A consumer lists its Machines without access to MachineCapacity | none | No test yet |

## Installation

| Scenario | Covered by | State |
| --- | --- | --- |
| A Machine with no installation is ready once bound and its network is ready; a later first Installation names `None` | `TestOneMachineAllocatesExclusivelyThenReusesAfterRelease`, `TestInstallationCreatesOneOperationAndReportsItsResult` | Covered |
| `spec.initialInstallationRef` is refused | `TestHandlerServesPowerWhereTheSiteDoes` | Covered, as a refusal with `InitialInstallationUnsupported` |
| A reinstall names the current Installation and keeps the allocation | `TestInstallationCreatesOneOperationAndReportsItsResult` | Covered by the first Installation's result; no test of the successor's admission |
| Two first installs name `None`, or two reinstalls name one predecessor: one runs | none | No test yet |
| A stale or foreign predecessor is refused with `PredecessorMismatch` and causes no effects | `TestInstallationRefusalsAreFinalAndCreateNoOperation` | Covered for refusals in general; no test names a stale predecessor |
| Admission succeeds but its response is lost: the same operation is found | `TestInstallationCreatesOneOperationAndReportsItsResult`, `TestAnInstallationNameHeldByAnotherOperationIsAConflict` | Covered |
| Installation success names the Installation as current | `TestInstallationCreatesOneOperationAndReportsItsResult`, `TestHandlerStatusWritesPreserveCurrentInstallationRef` | Covered. Several code paths write the field |
| An installation that fails without proof withholds a usable predecessor; only `None` follows | none | Not implemented: the failure leaves the previous Installation current and a successor naming it is admitted |
| Cancellation or failure that proves nothing ran leaves the predecessor in place | none | Behaviour holds, since every failure leaves it in place; no test |
| Inputs change or names recur after resolution: execute the retained inputs | `TestAnInstallationNameHeldByAnotherOperationIsAConflict`, `TestBootstrapReachesTheServerAndEveryCopyIsDeleted` | Covered |
| An executor response disappears, or a retired worker returns: reject stale effects | `TestANewerFenceStopsTheOlderWorker`, `TestAHigherFenceStopsTheOlderWorker`, `TestAStaleAssignmentIsRefusedAndStoresNothing`; the `delivery-faults` phase | Covered |
| A deadline passes: the operation ends `Failed` and the fence is raised | `TestAWorkerStoppedAtItsDeadlineClosesItsAdmission`; the `deadline-failed` phase | Covered |
| Deleting an unfinished Installation | none | Not implemented: deletion does nothing |
| Deleting a completed Installation keeps the OS and allocation | none | No test yet |

## Release and recovery

| Scenario | Covered by | State |
| --- | --- | --- |
| A Machine, namespace, or project disappears during work: release continues from the provider records | `TestAStartingManagerReleasesAnOrphanedAllocation`, `TestARestartedManagerFinishesAnOrphansRelease`, `TestAMachineDeletedWithoutItsFinalizerReleasesItsServer`, `TestNothingIsReleasedUnlessALiveReadShowsTheMachineGone` | Covered |
| A wipe fails or a drive cannot be cleaned: the server and quota stay held | `TestAFailingWipeGetsNewStepsThenStops`, `TestADriveThatStaysMissingFailsTheWipeAndBlocksReuse`, `TestReleaseWaitsWhileADriveCannotBeCleaned` | Covered |
| Release that cannot show nothing ran is refused with `ReleaseUnproven` | `TestARefusedReclaimLeavesTheServerHeldAndSaysWhy`, `TestAMachineWhoseServerRanAnOperationKeepsItAndSaysWhy`, `TestAnAllocationOnlyReleaseIsRefusedOnceAnOperationWasAdmitted` | Covered |
| Quota is released last, and reported free only once the claim is gone | `TestReleaseIsObservedNotAssumed`, `TestTheClaimIsHeldUntilFleetReleasesIt` | Covered |
| Custody is lost under an active or releasing allocation | `TestCustodyLostUnderAnActiveAllocationStaysHeld`, `TestCustodyLostUnderAReleasingAllocationKeepsTheCleaningGate`, `TestLostCustodyKeepsTheMachinePendingWithItsOwnReason` | Covered |
| Fleet, the API server, or the site restarts: recover the same identities | `TestARestartedManagerFinishesAnOrphansRelease`, `TestARestartedSiteAdoptsTheResultItAlreadyReported`; the multi-plane restart phases | Covered |
| Provider retirement races allocation, quota, or operation admission | none | Not implemented: no retirement guard |
| Provider project or namespace deletion is requested while obligations remain | none | Not implemented |
| Provider retirement with unproven operations, held servers, or unsettled quota | none | Not implemented |
| Provider API outage or forced storage loss: absence is never release | `TestCustodyFollowsARecreatedDevice`, `TestAReleaseGoesOnAfterCustodyWasLost` | Partly: custody recovery. Backup restoration: no test yet |

## Lifecycle reference

The tests cover these allocation transitions, including later installation and
reinstallation on an active allocation, and the [release
gates](README.md#release-and-project-lifecycle). A MachineAllocation's phase is
`Pending`, `Active`, `Releasing` or `Released`; the gates below live on its
server's custody.

```mermaid
stateDiagram-v2
    [*] --> Pending
    Pending --> Active: custody claimed
    Pending --> [*]: withdrawn before custody
    Active --> Releasing: Machine deleted or reclaimed
    Releasing --> Releasing: gates close with evidence
    Releasing --> Released: custody returned to None
    Released --> [*]
```
