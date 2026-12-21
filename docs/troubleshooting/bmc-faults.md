# BMC fault catalog

[Troubleshooting](README.md) · [BMC discovery](../operations/bmc-discovery.md) ·
[Site execution](../operations/site-execution.md)

This page lists every BMC fault found under
[issue 666](https://github.com/datum-cloud/fleet/issues/666), which models show
it, how Fleet handles it, and whether that has worked on a real server. Check
it when a BMC misbehaves, and before you allow automatic resets for a model.

Passing tests run against a fake BMC. Only the **On hardware** column says that
a fix worked on an affected server, and it says no more than the issue does.

| On hardware | Meaning |
| --- | --- |
| `worked` | The fix did its whole job on an affected server. |
| `partly` | Some of the fix has worked there. The entry says which part. |
| `unproven` | No run of the fix on an affected server is recorded. |

| Fixture | Meaning |
| --- | --- |
| `recorded` | The test replays what a real BMC returned, with identifiers replaced. |
| `partly` | Some responses were recorded and the rest are made up. |
| `described` | The test was built from a description or a guess. |

`unknown` means the issue does not say. `any` means the fault was in Fleet and
does not depend on the BMC.

## Faults

The list is generated from [bmc-faults.yaml](bmc-faults.yaml). Do not edit it
here.

<!-- faults:begin -->

| Issue | Fault | Vendor and model | Fix | On hardware |
| --- | --- | --- | --- | --- |
| [312](https://github.com/datum-cloud/fleet/issues/312) | A rejected BMC credential is sent again before its interval | any, any | `merged` | `unproven` |
| [384](https://github.com/datum-cloud/fleet/issues/384) | The HTTP boot override stays set when the vendor name changes | MSI, CX171-S4056 | `merged` | `unproven` |
| [401](https://github.com/datum-cloud/fleet/issues/401) | A firmware setting that never applies is retried without limit | unknown, unknown | `merged` | `unproven` |
| [439](https://github.com/datum-cloud/fleet/issues/439) | A BMC endpoint given as a hostname is never discovered | any, any | `merged` | `unproven` |
| [473](https://github.com/datum-cloud/fleet/issues/473) | A USB drive that reports no capacity is left out of a wipe | unknown, unknown | `merged` | `unproven` |
| [493](https://github.com/datum-cloud/fleet/issues/493) | One unreadable BMC document blocks a server's power | unknown, unknown | `partial` | `unproven` |
| [517](https://github.com/datum-cloud/fleet/issues/517) | A firmware setting that never applies is retried after a restart | unknown, unknown | `merged` | `unproven` |
| [558](https://github.com/datum-cloud/fleet/issues/558) | Fleet cannot drive Supermicro controllers | Supermicro, AS-1126HS-TN | `partial` | `partly` |
| [562](https://github.com/datum-cloud/fleet/issues/562) | The controller stops serving the System after about 780 reads | MSI, CX171-S4056 | `partial` | `partly` |
| [587](https://github.com/datum-cloud/fleet/issues/587) | HTTP boot goes out of the first NIC whatever NIC was asked for | Supermicro, AS-1126HS-TN | `merged` | `unproven` |
| [600](https://github.com/datum-cloud/fleet/issues/600) | The BMC refuses to restore the boot order | Supermicro, AS-1126HS-TN | `merged` | `unproven` |
| [665](https://github.com/datum-cloud/fleet/issues/665) | Redfish refuses everyone and looks like a wrong password | Supermicro, unknown | `merged` | `unproven` |
| [690](https://github.com/datum-cloud/fleet/issues/690) | Fleet cannot reset a BMC whose Redfish service has failed | Supermicro, MSI, unknown | `merged` | `unproven` |
| [693](https://github.com/datum-cloud/fleet/issues/693) | A hung BMC on an idle server stays hung | MSI, CX171-S4056 | `merged` | `worked` |
| [709](https://github.com/datum-cloud/fleet/issues/709) | An install can use up the reads the controller serves | MSI, CX171-S4056 | `partial` | `unproven` |

### 312: A rejected BMC credential is sent again before its interval

- **Seen on:** vendor any, model any, BMC firmware any
- **Symptom:** A BMC that locks an account after a few failed logins can lock the one Fleet uses, because Fleet sent a credential the BMC had already refused again after a restart, a failed status write or an unclear answer.
- **Fix:** `merged` in [685](https://github.com/datum-cloud/fleet/pull/685). A refused credential waits the full interval on every path, unless its Secret or the BMC endpoint changes.
- **Tests:**
  - `TestARestartDoesNotResendARejectedCredential` in `internal/bmcdiscovery`, proves the fix
  - `TestAFailedStatusWriteKeepsTheRejection` in `internal/bmcdiscovery`, proves the fix
  - `TestALoginTheBMCDidNotAcceptIsNotRetriedBeforeTheInterval` in `internal/bmcdiscovery`, proves the fix
- **Fixture:** `described`. The issue was found in review. No locked account was recorded.
- **On hardware:** `unproven`. The issue records no run on hardware.

### 384: The HTTP boot override stays set when the vendor name changes

- **Seen on:** vendor MSI, model CX171-S4056, BMC firmware unknown
- **Symptom:** The BMC refuses a null boot URL with HTTP 400 and needs an empty string. Fleet chose the empty string by exact vendor name, so a BMC that reports another name kept its one-time HTTP boot override.
- **Fix:** `merged` in [509](https://github.com/datum-cloud/fleet/pull/509). A clear refused with HTTP 400 is sent once more in the other form.
- **Tests:**
  - `TestHTTPSInstallRestoresAfterManufacturerRename` in `internal/site/redfishwork`, proves the fix
- **Fixture:** `described`. The refusal of a null boot URL was seen on this model. The changed vendor name is a guess.
- **On hardware:** `unproven`. No BMC that reports another vendor name has been seen, and whether a refused clear changes nothing has not been checked on hardware.

### 401: A firmware setting that never applies is retried without limit

- **Seen on:** vendor unknown, model unknown, BMC firmware unknown
- **Symptom:** Every HTTPS install powers the server on for up to 10 minutes to apply the firmware HTTP boot setting, however often that has failed.
- **Fix:** `merged` in [514](https://github.com/datum-cloud/fleet/pull/514). After a failed attempt Fleet refuses to power the server on for that setting until the settings change or a person clears the hold.
- **Tests:**
  - `TestHTTPSInstallHoldsASettingThatDidNotApply` in `internal/site/redfishwork`, proves the fix
- **Fixture:** `described`. The issue was found in review. It names no server that did this.
- **On hardware:** `unproven`. The issue records no run on hardware.

### 439: A BMC endpoint given as a hostname is never discovered

- **Seen on:** vendor any, model any, BMC firmware any
- **Symptom:** Inventory accepted a BMC address given as a hostname, and discovery then reported the BMC as unreachable for good.
- **Fix:** `merged` in [518](https://github.com/datum-cloud/fleet/pull/518). Inventory refuses any BMC address other than an IPv4 address with a port over HTTPS.
- **Tests:**
  - `TestBMCEndpointsDiscoveryRefusesAreRejected` in `internal/api/inventory/v1alpha1`, proves the fix
- **Fixture:** `described`. The fault is in Fleet's own checks, so the test uses made-up addresses and no BMC.
- **On hardware:** `unproven`. The issue records no run on hardware.

### 473: A USB drive that reports no capacity is left out of a wipe

- **Seen on:** vendor unknown, model unknown, BMC firmware unknown
- **Symptom:** A USB stick or SD module whose BMC omits its capacity looked like an empty slot, so Fleet left it out of the wipe and its data could reach the next customer.
- **Fix:** `merged` in [686](https://github.com/datum-cloud/fleet/pull/686). Fleet skips a drive with no capacity only when the BMC reports the bay empty or the drive is the BMC's own virtual media. It refuses the server for any other.
- **Tests:**
  - `TestDiscoveredPopulatedDriveWithoutCapacityIsNotDropped` in `internal/bmcdiscovery`, proves the fix
- **Fixture:** `described`. Built from the issue. No populated drive without a capacity has been seen.
- **On hardware:** `unproven`. The issue records no run on hardware.

### 493: One unreadable BMC document blocks a server's power

- **Seen on:** vendor unknown, model unknown, BMC firmware unknown
- **Symptom:** The BMC answers HTTP 500 for one document and every other read works. Fleet dropped the whole read, so power requests waited with no reason shown on the Machine.
- **Fix:** `partial` in [689](https://github.com/datum-cloud/fleet/pull/689). Discovery leaves out a document it can spare and names it. The Machine does not yet show why a request waits, and still shows an old power state as current.
- **Tests:**
  - `TestAnUnreadableDriveLeavesDiscoveryCurrentAndNamesTheDocument` in `internal/bmcdiscovery`, proves the fix
  - `TestInventoryLeavesOutAnUnreadableDocumentAndNamesIt` in `internal/redfish`, proves the fix
- **Fixture:** `described`. Built from the issue's account of the HTTP 500.
- **On hardware:** `unproven`. Three lab servers read in full with the fix. No server with an unreadable drive or Manager document has been found to try it on.

### 517: A firmware setting that never applies is retried after a restart

- **Seen on:** vendor unknown, model unknown, BMC firmware unknown
- **Symptom:** The site kept its hold on a server whose firmware setting never applies only in memory, so each site restart powered the server on again.
- **Fix:** `merged` in [653](https://github.com/datum-cloud/fleet/pull/653). The hold is stored with the Device's report, where it outlives the site process and operators can read it.
- **Tests:**
  - `TestAHoldOutlivesTheSiteProcessOnTheDevicesReport` in `internal/coordination`, proves the fix
- **Fixture:** `described`. The issue follows from the code for issue 401. It names no server that did this.
- **On hardware:** `unproven`. The issue records no run on hardware.

### 558: Fleet cannot drive Supermicro controllers

- **Seen on:** vendor Supermicro, model AS-1126HS-TN, BMC firmware 01.07.05.04
- **Symptom:** The BIOS ships with HTTP boot off, so the BMC refuses a one-time HTTP boot with HTTP 400 although it lists the value. The BIOS reports the setting by display name, which Fleet did not recognize.
- **Fix:** `partial` in [561](https://github.com/datum-cloud/fleet/pull/561). Fleet reads and writes the setting in the form the BIOS reports. Installs from virtual media, and power and reset as operations of their own, have not been tried.
- **Tests:**
  - `TestFindHTTPBootSettingInTheSupermicroRegistry` in `internal/redfish`, proves the fix
  - `TestFindHTTPBootSettingAcrossValueForms` in `internal/redfish`, proves the fix
- **Fixture:** `recorded`. A trimmed BIOS attribute registry from this model.
- **On hardware:** `partly`. Fleet discovered four servers of this model and installed an OS over HTTPS five times. On at least two of them staff had turned HTTP boot on by hand first.

### 562: The controller stops serving the System after about 780 reads

- **Seen on:** vendor MSI, model CX171-S4056, BMC firmware 1.46.20260616
- **Symptom:** The System answers HTTP 500 and the rest of Redfish answers. It starts after about 780 reads of the System since the controller last restarted, whatever the rate, the connections or the fields asked for.
- **Fix:** `partial` in [681](https://github.com/datum-cloud/fleet/pull/681), [695](https://github.com/datum-cloud/fleet/pull/695), [727](https://github.com/datum-cloud/fleet/pull/727). A site that allows it resets the controller before an operation starts. Telemetry built from main reads the System at most once an hour, which delays the hang and does not end it.
- **Tests:**
  - `TestControllerResetRecoversABMCWhoseManagerNamesNoServer` in `internal/site`, proves the fix
  - `TestWhatASiteRecordsForEachBMCFault` in `internal/site/bmcwork`, proves the fix
  - `TestWhatDiscoveryRecordsForEachBMCFault` in `internal/bmcdiscovery`, proves the fault
- **Fixture:** `partly`. The Manager and System documents and the text of the HTTP 500 were recorded from this model. The rest of the service is made up.
- **On hardware:** `partly`. Fleet reset a hung controller of this model and the waiting install finished. The System answered after 2m29s. A 72-hour staging run with the hourly System read kept every controller healthy, but thermal telemetry had two gaps of five and seven minutes whose cause is not known, so no long run without a hang is shown yet.

### 587: HTTP boot goes out of the first NIC whatever NIC was asked for

- **Seen on:** vendor Supermicro, model AS-1126HS-TN, BMC firmware unknown
- **Symptom:** The BMC binds a one-time HTTP boot to the first NIC. When only another NIC reaches the boot network, a burn-in waited out its whole window and failed without saying why.
- **Fix:** `merged` in [684](https://github.com/datum-cloud/fleet/pull/684). The burn-in's failure names the NIC the firmware used. The BMC still chooses the NIC.
- **Tests:**
  - `TestHTTPSBurnInNothingFetchedNamesTheArmedNIC` in `internal/site/redfishwork`, proves the fix
- **Fixture:** `described`. Built from what an install on this model showed.
- **On hardware:** `unproven`. The issue records no burn-in on this model with the fix.

### 600: The BMC refuses to restore the boot order

- **Seen on:** vendor Supermicro, model AS-1126HS-TN, BMC firmware unknown
- **Symptom:** The BMC shows the boot order and refuses to change it with the Redfish error PropertyUnknown, so the HTTP boot entry stays first after a failed install.
- **Fix:** `merged` in [602](https://github.com/datum-cloud/fleet/pull/602). Fleet sends the change once and says that this BMC does not allow it, what that costs, and that a successful install fixes it.
- **Tests:**
  - `TestRestoreBootOrderOnABMCThatRefusesIt` in `internal/redfish`, proves the fix
  - `TestHTTPSInstallSendsARefusedBootOrderOnce` in `internal/site/redfishwork`, proves the fix
- **Fixture:** `partly`. The fake BMC returns the error this model returned. The other refusals are made up.
- **On hardware:** `unproven`. The refusal was seen on this model. The issue records no run of the new message on it.

### 665: Redfish refuses everyone and looks like a wrong password

- **Seen on:** vendor Supermicro, model unknown, BMC firmware unknown
- **Symptom:** Redfish refuses every request, even the anonymous one, while the BMC's web page loads and IPMI accepts the same login.
- **Fix:** `merged` in [687](https://github.com/datum-cloud/fleet/pull/687). Discovery names a stuck Redfish service apart from a rejected password and asks for a reset out of band. Issue 690 covers the reset.
- **Tests:**
  - `TestStuckRedfishIsNotAWrongPassword` in `internal/bmcdiscovery`, proves the fix
  - `TestWhatDiscoveryRecordsForEachBMCFault` in `internal/bmcdiscovery`, proves the fix
- **Fixture:** `described`. Built from the issue. The status code is not stated, so the tests try both 401 and 403.
- **On hardware:** `unproven`. An IPMI cold reset sent by hand cleared two servers. The issue records no run of Fleet's diagnosis on one.

### 690: Fleet cannot reset a BMC whose Redfish service has failed

- **Seen on:** vendor Supermicro, MSI, model unknown, BMC firmware unknown
- **Symptom:** Redfish refuses every request, accepts the connection and never replies, or refuses the reset itself, so no reset sent through it can work.
- **Fix:** `merged` in [714](https://github.com/datum-cloud/fleet/pull/714). A site that allows it sends an IPMI cold reset. A BMC that answers nothing over Redfish gets one only when staff ask for IPMI by name.
- **Tests:**
  - `TestWhatASiteRecordsForEachBMCFault` in `internal/site/bmcwork`, proves the fix
  - `TestStaffCanColdResetABMCThatNeverReplies` in `internal/site/bmcwork`, proves the fix
  - `TestIPMITakesOverOnlyWhereRedfishCannotReset` in `internal/site/bmcwork`, proves the fix
  - `TestAColdResetIsSentOnce` in `internal/ipmi`, proves the fix
- **Fixture:** `described`. Built from the issue's table of faults. No failed Redfish service was recorded.
- **On hardware:** `unproven`. One IPMI cold reset recovered a controller that answered HTTP 500 for its System, after 2m29s. Redfish had not failed completely there, and the issue does not say that Fleet sent the reset.

### 693: A hung BMC on an idle server stays hung

- **Seen on:** vendor MSI, model CX171-S4056, BMC firmware 1.46.20260616
- **Symptom:** Fleet reset a hung BMC only when an operation started, and an operation starts only after a good read in the last two hours. A BMC hung for longer was never reset and its operations expired.
- **Fix:** `merged` in [713](https://github.com/datum-cloud/fleet/pull/713). Fleet orders a reset when discovery finds a hung BMC, for the server models and firmware a site's settings name.
- **Tests:**
  - `TestAHungBMCOnAnIdleServerGetsOneReset` in `internal/bmcrecovery`, proves the fix
  - `TestWhatDiscoveryRecordsForEachBMCFault` in `internal/bmcdiscovery`, proves the fix
- **Fixture:** `partly`. Discovery reads the documents recorded from this model. The recovery test starts from a condition written by hand.
- **On hardware:** `worked`. An idle server's hung controller of this model recovered with nobody ordering a reset, after discovery's next hourly read found it hung.

### 709: An install can use up the reads the controller serves

- **Seen on:** vendor MSI, model CX171-S4056, BMC firmware 1.46.20260616
- **Symptom:** Installs, wipes, power operations and BMC sessions read the System while they wait, so a few in a row can reach the limit in issue 562.
- **Fix:** `partial` in [710](https://github.com/datum-cloud/fleet/pull/710), [726](https://github.com/datum-cloud/fleet/pull/726). Every operation stays within a tested number of reads, and a first install takes 95. A graceful restart the OS ignores still takes 304, and a customer's BMC session has no limit.
- **Tests:**
  - `TestSystemReadsOfAWholeOperation` in `internal/site/redfishwork`, proves the fix
  - `TestSystemReadsOfAPowerOperation` in `internal/site/powerwork`, proves the fix
  - `TestSystemReadsOfASessionRequest` in `internal/site/sessionwork`, proves the fix
  - `TestPollingTheSystemUsesUpTheReadsAnMSIControllerServes` in `internal/bmcdiscovery`, proves the fault
- **Fixture:** `partly`. The documents were recorded from this model. The fake BMC's limit is lower than the real one, to keep the test short.
- **On hardware:** `unproven`. The counts come from a test BMC on a simulated clock. No real operation has been counted.

<!-- faults:end -->

## Add a fault

1. Before anyone resets the BMC,
   [capture what it answers](../operations/bmc-discovery.md#capture-a-faulty-bmc-with---capture).
2. Open an issue for the fault as a sub-issue of the one above.
3. Add an entry to `bmc-faults.yaml`. Write `unknown` or `unproven` for what
   nobody has seen. Take a hardware result only from the issue.
4. Name at least one test. `proves: fix` is a test that fails without the fix.
   `proves: fault` is one that only shows what the fault does. An entry with a
   fix needs at least one of the first kind.
5. Build the test on `internal/bmctest` where it fits. It serves the documents
   recorded from a real controller and can fail the System, refuse everyone,
   never reply, or hang after a number of reads. It can also serve the pages of
   a capture. Assert the exact condition status and reason Fleet writes, read
   back from the code that writes them.
6. Regenerate this page:

   ```sh
   go test ./internal/bmctest -run TestFaultPage -update
   ```

`go test ./internal/bmctest` runs in CI. It fails when an entry lacks a field,
names no test, names a test that does not exist, or when the catalog is empty
or this page is out of date.

A fault that nobody can test yet sets `untested` to the reason instead of
`tests`. Its issue number must also go in `untestedFaults` in
`internal/bmctest/catalog_test.go`, so a reviewer sees each one. Only a fault
with no fix may do this, and none does today.
