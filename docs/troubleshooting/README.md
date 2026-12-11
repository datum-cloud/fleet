# Fleet troubleshooting guide

[Product overview](../README.md) · [Functionality](../functionality/README.md) ·
[Architecture](../architecture/README.md) · [Operations](../operations/README.md)

Identify your environment first: standalone smoke, synthetic staging, physical
staging or production. Each supports different operations. The
[implementation status](../development/README.md#production-readiness) says
what each runs. Check it before treating a missing integration as a bug.

## Manager and deployment

| Symptom | What to check | Reference |
| --- | --- | --- |
| The manager stays unready | Readiness needs discovery, every consuming project's cache and the private cache to sync. A consuming project that is unreachable or lacks a watched API blocks it | [Readiness boundary](../../config/README.md#current-readiness-boundary), [Operations: diagnose](../operations/README.md#diagnose) |
| The manager Pod cannot start | Check `fleet-manager-config`, the Milo kubeconfig Secrets and the flag combination; missing inputs fail closed | [Environment-owned inputs](../../config/README.md#environment-owned-inputs) |
| A Machine has no condition | Its project is not engaged | [Operations: diagnose](../operations/README.md#diagnose) |
| A Machine stays `Pending` for a network | No network owner is configured, or NSO has no physical attachment mode | [Network attachment](../operations/network-attachment.md) |
| Milo live acceptance returns `Blocked` | The harness does not run the live scenario | [Acceptance commands](../../test/acceptance/milo/README.md#commands) |
| Acceptance evidence cannot be written or verified | Check the absent-or-empty destination, permissions and the three-file contract | [Acceptance evidence](../../test/acceptance/milo/README.md#evidence) |

## Local environments

| Symptom | What to check | Reference |
| --- | --- | --- |
| The smoke script refuses a cluster | Existing Fleet APIs, fixture namespaces, controllers or a context mismatch; use a fresh dedicated cluster | [Smoke prerequisites](../operations/standalone-smoke.md#run-with-kind-and-colima) |
| One standalone claim stays pending | The fixture offers one machine to two consumers; the second binds after the first releases and the wipe is verified | [Standalone smoke](../operations/standalone-smoke.md) |
| Smoke output has blank network columns | The fixture requests no interface | [Standalone smoke](../operations/standalone-smoke.md) |
| Synthetic staging does not publish or allocate | Check the publication contract, distinct projects, allowed profile and the networkless, power-off claim restriction | [Staging configuration](../../config/README.md) |
| A multi-plane run exits nonzero | Exit codes are 1 failed, 2 preflight, 3 blocked, 4 timeout. Read the failed phase in the run's evidence, and resume or clean up | [Failed or interrupted runs](../operations/multiplane.md#failed-or-interrupted-runs), [Redfish lab](../operations/redfish-lab.md) |

## Hardware paths

| Symptom | What to check | Reference |
| --- | --- | --- |
| An HTTPS install ends `Failed` or is refused | The refusal or installer failure code names the step; check whether the server was left in a changed boot state | [Refusals and failures](../operations/https-install.md#refusals-and-failures), [installer failure codes](../operations/https-install.md#installer-failure-codes) |
| An install window is answered with 503 or the loader never fetches | The endpoint cannot be sure, a replica lacks the build's files, or the address is wrong | [What can still fail an install](../operations/boot-endpoint.md#what-can-still-fail-an-install) |
| A boot never reaches the loader | Run the diagnostic: five journaled Redfish steps with snapshot and restore | [HTTPS boot diagnostic](../operations/https-boot-diagnostic.md#after-a-failure) |
| A burn-in ends with no verdict, or capacity stays not `Prepared` | A hang or restart ends with no verdict; a failed verdict names what failed | [Failed verdict](../operations/https-burnin.md#failed-verdict), [refusals](../operations/https-burnin.md#refusals) |
| A server gets no DHCP reservation | Reservations exist only while a boot is admitted; check the feed, the applied report and the Kea synchronizer | [Boot network](../operations/boot-network.md#feed-and-reports) |
| A Device shows no discovery data | Check the BMC credential Secret, the approved TLS pin and the Device's `Discovered` condition | [BMC discovery status](../operations/bmc-discovery.md#status), [TLS pinning](../operations/bmc-discovery.md#tls-pinning) |
| A site rejects work or a result is lost | An older fence is refused; an operation whose deadline passes, evidence is invalid or result is lost ends `Failed` | [Authority and failure contract](../operations/site-execution.md#authority-and-failure-contract) |
| A Redfish worker fails against a BMC | Check the per-Device credential, the pinned TLS key and the lab adapter | [Redfish lab](../operations/redfish-lab.md) |
| A Device's import differs from inventory | Compare the sanitized snapshot offline | [Import diagnostic](../operations/import-diagnostic.md) |

## Recover safely

If you cannot verify an operation or cleanup result, treat it as unknown, not
successful. Keep the operation and allocation records so recovery can check the
original request. Do not force readiness, remove finalizers, delete ownership
records, or mark occupied capacity as available to unblock a test or rollout.

The [provider execution and recovery contract](../enhancements/machine-lifecycle/README.md#provider-execution-and-recovery)
and [release contract](../enhancements/machine-lifecycle/README.md#release-and-project-lifecycle)
describe the intended guarantees. Compare them with the
[implemented allocation library](../development/device-custody.md#allocation-and-release)
and [known gaps](../development/README.md#explicit-gaps) before choosing a recovery
action. Real-provider recovery procedures are not established by these fixtures.

## Capture useful evidence

Record the environment mode, source revision or image digest, failing command or
phase, expected outcome, and sanitized observed result. For Milo acceptance, use
the harness's allow-listed evidence files and preserve `Blocked`, `NotRun`, and
`Failed` as distinct outcomes. Do not attach kubeconfigs, tokens, Secret contents,
rendered secret-bearing configuration, or unsanitized logs to reports.
