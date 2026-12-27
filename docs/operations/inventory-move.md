# Moving inventory records to random IDs

[Operations guide](README.md) · [Inventory names proposal](../enhancements/inventory-names/README.md) ·
[Physical devices](physical-inventory.md) · [BMC discovery](bmc-discovery.md)

This runbook moves every inventory record in one provider project to the
random-ID names of the [inventory names proposal](../enhancements/inventory-names/README.md#moving-existing-records).
A Kubernetes object cannot be renamed, so each record is saved, deleted and
created again. The move changes records only. No step powers, boots, installs,
wipes or writes to a server or its BMC.

The steps follow the proposal's numbering. Where the code needs a different
order or adds a step, the step says so.

> [!WARNING]
> Read these before you plan the move. Each is a limit of the code today, not
> of this procedure.
>
> - **No moved server can be sold until it passes commissioning again.** A
>   capacity is `Prepared` only from a commissioning that ran on its current
>   Device, matched by name and UID. Every recreated Device has neither, so its
>   capacity reports `Prepared=False` with reason `NotCommissioned`, and
>   allocation never picks it. Commissioning boots the server, so it is not
>   part of this move. Adopted capacity is the exception: it binds without
>   commissioning.
> - **System UUIDs come back slowly, or not at all.** The importer creates
>   Devices with a serial and no system UUID. Only the
>   [UUID completer](../development/imported-device-uuid.md#complete-automatically)
>   adds one, at most four an hour. Without it a Device stays serial-only, and
>   capacity registration refuses it.
> - **Retiring a Device cannot be undone.** `Retired` is terminal. Step 3 is
>   the point after which the old records cannot be kept.
> - **The name-format check is turned on once, in the Milo root.** Step 11
>   waits until every provider project it reaches has moved, because it
>   refuses creates under old names.

## Preconditions

Do not start until each of these holds.

- **No allocation holds a server.** Fleet cannot finish releasing a server
  whose Device was deleted, and deleting a Machine first wipes the server.
  Wait for every release to reach `Released`. A server that runs a workload
  Fleet has not adopted can be moved.
- **The releases that create random IDs are deployed.** The NetBox importer
  must be the version that names new records with random IDs, finds existing
  ones by its labels and reserves names in `status.reservedNames`. The staff
  portal must be the version that creates records with random IDs and refuses
  Device display names.
- **The UUID completer serves this provider project and has recorded a UUID
  in it**, if any Device records a system UUID today. The manager's
  `--uuid-completer-project` must name this project. Prove the rest with
  [the check below](#prove-the-uuid-completer-works). Step 3 retires every
  Device, and a recreated Device gets its UUID back only from the completer.
  If the completer cannot write, no server can be registered again.
- **You hold the roles below**, scoped to the provider project.
- **Nothing else writes inventory.** List the field managers of the
  inventory kinds with the command below, after the
  [shell setup](#shell-setup). A manager other than
  `netbox-provider`, `fleet-staff-inventory-ui`, `fleet-uuid-completer` and
  `kubectl-*` is another writer. Stop it before step 4, or it recreates the
  deleted records under their old names.

  Flux's `kustomize-controller` is the exception, but only for Facilities
  and Sites: step 2 suspends its Kustomization, and step 5 renames them in
  the deploying repository. If Flux
  applies any other inventory kind, move that kind out of Flux first, or
  rename it in the deploying repository in step 5 as well.

  The command prints how many field entries each manager holds, its name
  and the date of its last write. A manager whose last write is old, such as
  a one-time migration, is no longer writing. Confirm that nothing still
  runs under that name.

  ```sh
  for kind in $INVENTORY; do
    pk get "$kind.fleet.datumapis.com" -o json --show-managed-fields \
      | jq -r '.items[].metadata.managedFields[]? | select(.subresource == null) | "\(.manager | gsub(" "; "_")) \((.time // "-")[0:10])"'
  done | sort -k2 | awk '{n[$1]++; last[$1] = $2} END {for (m in n) print n[m], m, last[m]}' | sort -k2
  ```

  `kubectl get` leaves out field managers unless `--show-managed-fields` is
  given. Without it, this prints nothing.

- **A private directory for the saved records**, outside any Git checkout. It
  holds serial numbers, endpoints and identities.

### Permissions

| Task | Role or access |
| --- | --- |
| Retire Devices, delete and create inventory records | `fleet.datumapis.com-inventory-editor`. No other inventory role can delete. |
| Delete DeviceHostReports | `fleet.datumapis.com-inventory-host-reporter` |
| Disable, delete and register capacity | `metal.datumapis.com-provider`, plus `get` on Devices |
| Delete reserved or adopted capacity in step 3, and set reservations, their release policy and adoptions in step 10 | `metal.datumapis.com-capacity-reserver` as well |
| Read operations, custody, cleaning policies and commissioning plans for steps 1 and 2 | `fleet.datumapis.com-device-operations-viewer` |
| Read AssetNotes and ServerStatuses for step 2 | `fleet.datumapis.com-asset-note-viewer`, `fleet.datumapis.com-server-status-viewer` |
| Edit NetBoxSource and NetBoxMapping | The importer's namespace on the management cluster, `netbox-provider-system` by default |
| Edit BMC and telemetry credentials | Discovery's credential namespace on the management cluster, `fleet-site` on each cell, and the hardware telemetry namespace |
| Operation role bindings, manager configuration, importer image | The deploying repository |

### Prove the UUID completer works

Run this after the [shell setup](#shell-setup). Two things must hold.

1. **A Device in this project holds a UUID the completer wrote.** This lists
   each such Device, from the field ownership the API server records. It
   must print at least one name. Anyone who can write Devices can forge this
   record, so treat it as a sign, not proof against tampering.

   ```sh
   pk get devices.fleet.datumapis.com -o json --show-managed-fields | jq -r '.items[]
     | select(.spec.identity.systemUUID != null)
     | select(any(.metadata.managedFields[]?;
         .manager == "fleet-uuid-completer" and .operation == "Update" and .subresource == null
         and (.fieldsV1."f:spec"."f:identity"."f:systemUUID" != null)))
     | .metadata.name'
   ```

   If it prints nothing, the completer has never completed a Device here.
   Do not start the move. Import one new server without a UUID, for
   example the next one racked, and wait until the completer records its
   UUID. This works only before step 2 suspends the importer. Completion
   needs what a recreated Device needs in step 9:
   - a BMC credential that names the Device, as in
     [step 8](#8-point-each-bmc-credential-at-its-new-device);
   - a discovery pass with `Authenticated`, `Discovered`, `IdentityMatched`
     and `PublicKeyUnique` all `True`, less than 15 minutes old;
   - a serial in the record that equals the BMC's serial exactly;
   - a free slot in the limit of four an hour.

   If the UUID does not appear, see
   [When a UUID does not appear](../development/imported-device-uuid.md#when-a-uuid-does-not-appear).

2. **The completer runs and can write now.** In the manager's
   [metrics](../development/imported-device-uuid.md#metrics):
   - `fleet_device_uuid_completer_configured` is 1;
   - the largest `fleet_device_uuid_completer_last_sync_timestamp_seconds`
     across replicas is less than five minutes old;
   - `increase(fleet_device_uuid_completion_refusals_total{reason="denied"}[1h])`
     is 0. A write refused for any reason but a conflict
     or a duplicate UUID counts as `denied`, for example a revoked grant or
     a changed username. It counts only writes the completer tries, so it
     shows nothing while no Device waits for a UUID.

The first check shows the path worked once. The second shows it still works.
Neither says how long the move takes: at four an hour, a hundred Devices
take about 25 hours, as step 9 says.

### Shell setup

Run the commands in bash, with `kubectl` and `jq`. Every command uses these
functions and variables; replace the placeholders with your own values.

```sh
pk() { kubectl --context "<provider-project-context>" -n default "$@"; }
mk() { kubectl --context "<management-cluster-context>" -n netbox-provider-system "$@"; }
CREDS=<discovery credential namespace>
SOURCE=<NetBoxSource name>
SOURCE_ID=<the source's spec.sourceID>
BACKUP=<private directory>

INVENTORY="manufacturers devicetypes sites facilities racks powerpanels powerfeeds cables deviceclaims devices devicehostreports"
OPERATIONS="devicepoweroperations deviceinstallations devicewipes devicecommissionings devicediskwipes devicebmcresets devicemanagementsessions"

# A new ID: a letter, then nine lowercase Crockford base32 characters.
new_id() {
  printf '%s%s\n' \
    "$(LC_ALL=C tr -dc 'abcdefghjkmnpqrstvwxyz' </dev/urandom | head -c 1)" \
    "$(LC_ALL=C tr -dc '0123456789abcdefghjkmnpqrstvwxyz' </dev/urandom | head -c 9)"
}
```

## 1. Confirm nothing is running and block new work

Fleet has no switch that pauses all work. Block each source of work instead.

1. **Save the capacity, then disable it and clear every adoption.**
   Disabled capacity is never picked for sale, and disabling is always
   admitted. Adopted capacity is the exception: a reserved-only Machine of
   its project binds it only while it is `Disabled`. Clear `spec.adoption`
   so nothing binds it during the move. Step 10 restores it from the saved
   copy.

   ```sh
   pk get machinecapacities.metal.datumapis.com -o json > "$BACKUP/machinecapacities.json"
   pk get machinecapacities.metal.datumapis.com -o name | while read -r c; do
     pk patch "$c" --type merge -p '{"spec":{"allocationPolicy":"Disabled"}}'
   done
   jq -r '.items[] | select(.spec.adoption != null) | .metadata.name' "$BACKUP/machinecapacities.json" \
     | while read -r c; do
         pk patch machinecapacity "$c" --type merge -p '{"spec":{"adoption":null}}'
       done
   ```

2. **Turn off automatic BMC resets.** Remove `bmcRecovery` from the
   manager's physical site configuration and roll the manager. Recovery
   orders a `DeviceBMCReset` for a hung BMC by itself. It counts its budget
   per Device UID, so every recreated Device would start with a fresh one.
3. **Stop staff operations.** In the deploying repository, remove the
   bindings of these roles in the provider project until the move ends:
   `fleet.datumapis.com-device-power-operator`,
   `fleet.datumapis.com-device-power-requester`,
   `fleet.datumapis.com-device-installation-requester`,
   `fleet.datumapis.com-device-commissioning-operator`,
   `fleet.datumapis.com-device-disk-wipe-operator`,
   `fleet.datumapis.com-device-bmc-reset-operator`,
   `fleet.datumapis.com-device-session-requester` and
   `fleet.datumapis.com-device-wipe-requester`. Moving a Device to
   `Decommissioning` alone does not stop power operations or BMC resets.
4. **Confirm that nothing runs or waits.** Define this function, then run
   it. It must print nothing. Step 3 runs it again.

   ```sh
   idle_check() {
     # Allocations that are not Released.
     pk get machineallocations.metal.datumapis.com -o json | jq -r \
       '.items[] | select(.status.phase != "Released") | "allocation \(.metadata.name) \(.status.phase)"'
     # Custody with a holder or a running operation.
     pk get devicecustodies.fleet.datumapis.com -o json | jq -r \
       '.items[] | select(.spec.activeOperation != null or (.spec.holder.type | IN("None","Retired") | not))
        | "custody \(.metadata.name) \(.spec.holder.type)"'
     # Operations that have not ended.
     for kind in $OPERATIONS; do
       pk get "$kind.fleet.datumapis.com" -o json | jq -r --arg k "$kind" \
         '.items[] | select((.status.phase // "Pending") | IN("Succeeded","Failed","Cancelled") | not)
          | "\($k)/\(.metadata.name) \(.status.phase // "Pending")"'
     done
     # Capacity that is enabled or adopted.
     pk get machinecapacities.metal.datumapis.com -o json | jq -r \
       '.items[] | select(.spec.allocationPolicy != "Disabled" or .spec.adoption != null) | "capacity \(.metadata.name)"'
   }
   idle_check
   ```

   A staff operation that waits is cancelled after five minutes. An operation
   that an allocation or a release created waits with no time limit. Do not
   continue while one is listed.

**Check:** `idle_check` prints nothing, and the manager runs without
`bmcRecovery`.

## 2. Stop the importer and save every record

1. Suspend the source. It then neither reads nor writes.

   ```sh
   mk patch netboxsource "$SOURCE" --type merge -p '{"spec":{"suspend":true}}'
   ```

   If Flux applies any Facility or Site, also suspend the Flux Kustomization
   that applies them, for example with `flux suspend kustomization <name>`.
   Suspending only its GitRepository is not enough: the Kustomization keeps
   applying the last revision it fetched, and would recreate the records
   step 4 deletes. Step 5 resumes it.

2. Save the records as JSON.

   ```sh
   for kind in $INVENTORY $OPERATIONS devicecustodies serverstatuses assetnotes cleaningpolicies \
       devicecommissioningplans devicecommissioningplanapprovals; do
     pk get "$kind.fleet.datumapis.com" -o json --show-managed-fields > "$BACKUP/$kind.json"
   done
   pk get machineallocations.metal.datumapis.com -o json > "$BACKUP/machineallocations.json"
   kubectl --context "<provider-project-context>" get \
     machineofferings.provider.metal.datumapis.com,machineofferingassignments.provider.metal.datumapis.com \
     -o json > "$BACKUP/offerings.json"
   mk get netboxsources,netboxmappings -o json > "$BACKUP/importer.json"
   ```

   The saved records keep their field managers, so step 7 can find the
   fields people set by hand. A Device's saved record includes its status: the observed system UUID and
   the BMC key discovery recorded. Steps 8 and 9 compare against them.

3. Save which Device each BMC credential names. This keeps the pins and
   leaves the passwords where they are.

   ```sh
   kubectl --context "<management-cluster-context>" -n "$CREDS" get secrets \
     -l fleet.datumapis.com/bmc-credential=true -o json | jq \
     '[.items[] | {secret: .metadata.name,
       device: .metadata.annotations["fleet.datumapis.com/device-name"],
       pin: ((.data.tlsPublicKeySHA256 // "") | @base64d)}]' > "$BACKUP/bmc-credentials.json"
   kubectl --context "<cell-context>" -n fleet-site get secret fleet-site-bmc -o json \
     | jq -r '.data | keys[]' > "$BACKUP/site-bmc-keys.txt"
   ```

4. Save the configuration that names inventory records: the manager's
   physical site configuration (`facilitySites[].facilities`), and any
   environment file that names a Device, Facility or Site.

**Check:** the source reports `Ready=False` with reason `Suspended`, and each
saved file holds as many items as the live list.

```sh
for kind in $INVENTORY; do
  echo "$kind $(jq '.items | length' "$BACKUP/$kind.json") $(pk get "$kind.fleet.datumapis.com" -o json | jq '.items | length')"
done
```

## 3. Retire the Devices and delete the capacity

Run the second part of
[Prove the UUID completer works](#prove-the-uuid-completer-works) again
first. Past this step, a completer that has stopped leaves every server
without a UUID until it is fixed. If it fails, stop here. No Device is
`Retired` yet, so fix the completer, or undo the move as the first row of
[Abort and recovery](#abort-and-recovery) says.

The proposal deletes capacity before retiring Devices. Admission refuses that
order: capacity is deleted only once it is `Disabled`, its Device is gone or
`Retired`, and no allocation that is not `Released` names it.

1. Move every Device to `Decommissioning`. This step can still be undone:
   `Decommissioning` moves back to `Active`. A Device that is not `Active`
   is not allocated, adopted or commissioned.

   ```sh
   pk get devices.fleet.datumapis.com -o json \
     | jq -r '.items[] | select((.spec.lifecycle // "Active") == "Active") | .metadata.name' \
     | while read -r d; do
         pk patch device "$d" --type merge -p '{"spec":{"lifecycle":"Decommissioning"}}'
       done
   ```

2. Run `idle_check` from step 1 again. Something may have started between
   step 1 and now. Do not continue until it prints nothing.
3. Retire every Device. Only `Decommissioning` moves to `Retired`, and
   `Retired` cannot be undone.

   ```sh
   pk get devices.fleet.datumapis.com -o json \
     | jq -r '.items[] | select(.spec.lifecycle == "Decommissioning") | .metadata.name' \
     | while read -r d; do
         pk patch device "$d" --type merge -p '{"spec":{"lifecycle":"Retired"}}'
       done
   ```

   Custody moves each free, retired Device's holder to `Retired`. No operation
   is admitted on it after that.

4. Delete the capacity. This includes planned capacity, which names a
   DeviceClaim and no Device. Step 10 registers both kinds again from the
   copy saved in step 1.

   ```sh
   pk delete machinecapacities.metal.datumapis.com --all
   ```

**Check:** every Device reports `Retired`, every custody holder is `Retired`,
and no capacity is left.

```sh
pk get devicecustodies.fleet.datumapis.com -o json \
  | jq -r '.items[] | select(.spec.holder.type != "Retired") | .metadata.name'
pk get machinecapacities.metal.datumapis.com
```

## 4. Delete the inventory records

Delete in this order. Cables name Devices and feeds, Devices name their
claims, and Sites name Facilities.

```sh
for kind in cables devices devicehostreports deviceclaims powerfeeds powerpanels \
    racks sites facilities devicetypes manufacturers; do
  pk delete "$kind.fleet.datumapis.com" --all
done
```

Device deletion protection, where it is installed, admits the delete because
each Device is `Retired`. The DeviceClaim guard admits a claim's delete once
no capacity names it.

Deleting these records sends nothing to a server:

- **No finalizer** is set on any inventory kind or on capacity, and nothing
  is owned by a Device, so no delete cascades.
- **Custody** is deleted with its Device, except custody of a server an
  allocation once held. That custody stays under the old name, with its
  record of the server's serial, system UUID and drives.
- **Server status summaries** of the deleted Devices are deleted.
- **BMC discovery** stops reading a deleted Device. Its credential Secret is
  left in place.
- **The site's DHCP reservations** come from admitted boot records, not from
  Devices, so they do not change.

**Check:** every inventory list is empty. The custody coordinator deletes
the custody of each deleted Device on its next pass, so wait until the
second command prints nothing: the only custody left records a held server.

```sh
for kind in $INVENTORY; do echo "$kind $(pk get "$kind.fleet.datumapis.com" -o json | jq '.items | length')"; done
pk get devicecustodies.fleet.datumapis.com -o json | jq -r '.items[] | select(.spec.held == null) | .metadata.name'
```

## 5. Create the Facilities and Sites with new IDs

The importer creates neither, and needs each Facility to exist before it
writes a Rack or a claim in it.

Where Flux applies a Facility or a Site, its manager is
`kustomize-controller`, and its source is a manifest in the deploying
repository. Change it there, not with `pk create`:

1. Confirm the Flux Kustomization that applies them is still suspended, as
   step 2 left it.
2. In the manifest, replace the record's name with a new ID, and replace each
   Facility name a Site's `spec.facilityRefs` lists.
3. Add each Facility's old and new names to `$BACKUP/names.tsv`, as the
   loop below does.
4. Check everything else the Kustomization applies. Resuming it applies all
   of it again, so a NetBoxSource, NetBoxMapping or manager configuration it
   owns must already hold this move's state: suspended, with the new
   Facility names.
5. Resume the Kustomization, and wait until it reports `Ready`. It creates
   the records under their new names. With pruning on, it would also delete
   the old ones, and step 4 has already done that.

The loop in step 1 skips the records Flux applies.

1. Create each Facility under a new ID, from its saved record, and record the
   old and new names.

   ```sh
   jq -r '.items[] | select(any(.metadata.managedFields[]?; .manager == "kustomize-controller") | not)
     | .metadata.name' "$BACKUP/facilities.json" | while read -r old; do
     new=$(new_id)
     jq --arg o "$old" --arg n "$new" '.items[] | select(.metadata.name == $o)
       | del(.metadata.uid, .metadata.resourceVersion, .metadata.creationTimestamp,
             .metadata.generation, .metadata.managedFields, .status)
       | .metadata.name = $n' "$BACKUP/facilities.json" | pk create -f - \
       && printf 'facilities\t%s\t%s\n' "$old" "$new" >> "$BACKUP/names.tsv"
   done
   ```

2. Create each Site Flux does not apply the same way, with every name in
   `spec.facilityRefs` replaced by the Facility's new name.
3. Update every reference to a Facility:
   - each `spec.facilities[].facilityRef.name` in the NetBoxMapping, with a
     new `spec.revision`;
   - `facilitySites[].facilities` in the manager's physical site
     configuration. A Device whose Facility is not listed there is served by
     the primary cell, which may have no route to its BMC or no credential
     for it. Update the configuration and restart the manager before step 6
     creates any Device;
   - any file in the deploying repository that holds a Facility or Site
     record or name. Where the importer runs with shared write authority,
     step 6 pins the new mapping revision and resource version.

**Check:** every `facilityRef` in the mapping names a Facility that exists,
every new name matches the ID format, and the manager runs with the new
`facilitySites`.

```sh
mk get netboxmapping <mapping> -o json | jq -r '.spec.facilities[].facilityRef.name' \
  | while read -r f; do pk get facility "$f" -o name; done
```

## 6. Start the importer in Create mode

1. In the deploying repository, move the importer to the random-ID release
   while the source is still suspended.
2. Resume the source in Create mode.

   ```sh
   mk patch netboxsource "$SOURCE" --type merge -p '{"spec":{"mode":"Create","suspend":false}}'
   ```

3. Where the importer runs with shared write authority
   (`fleet.sharedPhysicalWrite` in its manager configuration), pin the source
   and mapping again. Suspending in step 2 and resuming here each raise the
   source's `metadata.generation`, and step 5 changed the mapping. After the
   resume, and after the restart in item 1, the source reports
   `Applied=Unknown` with `shared write authority does not match source` and
   writes nothing until the pins match. That hold is expected.

   Where the deploying repository applies the NetBoxSource through Flux,
   commit the suspend in step 2 and the resume here to it as well, or Flux
   reverts them and raises the generation again. Read the values below only
   once the live source matches Git.

   Review the shared plan as the importer's runbook describes. Then set
   `generation`, `mappingRevision` and `mappingResourceVersion` in the
   deploying repository to the values below. Keep `sites` and every other
   pin as it is. Restart the importer under its existing Lease.

   ```sh
   mk get netboxsource "$SOURCE" -o jsonpath='{.metadata.generation}{"\n"}'
   mk get netboxmapping <mapping> -o jsonpath='{.spec.revision} {.metadata.resourceVersion}{"\n"}'
   ```

   Change neither the source nor the mapping after reading them, or pin
   them again.

The importer creates Racks, PowerFeeds, the hardware catalog, claims, Devices
and Cables. It does not create Sites, Facilities or PowerPanels. It reserves
each new name in `status.reservedNames` before it creates the record, and
holds at most 2,000 reservations. A larger import lands in batches, about a
minute apart: records past the limit stay `Unresolved` with reason
`NameReservationLimit` until the next reconcile. Until the last batch,
`Ready=False` with reason `ReviewRequired` is expected.

Watch it:

```sh
mk get netboxsource "$SOURCE" -o json | jq '{reserved: (.status.reservedNames | length),
  plan: .status.plan, conditions: [.status.conditions[] | {type, status, reason, message}]}'
```

The import is complete when `Applied=True` reads `no records to write`,
`Ready=True` reads `complete observation with no conflicts`,
`status.plan.create` is 0 and `status.reservedNames` is empty. Under shared
write authority, `Applied=True` reads
`no outstanding writes in verified shared plan` and `Ready=True` reads
`shared plan converged`.

A `Quarantined` or `Unresolved` record that does not clear needs the
importer's own runbook. Do not delete records to make the importer retry. A
Device NetBox records as planned, with no chassis serial, stays
`Excluded/AwaitingIdentity`. That is expected.

**Check:** compare the number of imported records of each kind before and
after, and list every name that is not a new ID. The second command must
print nothing.

```sh
for kind in racks powerfeeds manufacturers devicetypes deviceclaims devices cables; do
  echo "$kind" \
    "$(jq --arg s "$SOURCE_ID" '[.items[] | select(.metadata.labels["netbox.miloapis.com/source"] == $s)] | length' "$BACKUP/$kind.json")" \
    "$(pk get "$kind.fleet.datumapis.com" -l "netbox.miloapis.com/source=$SOURCE_ID" -o json | jq '.items | length')"
done
for kind in $INVENTORY; do
  pk get "$kind.fleet.datumapis.com" -o json \
    | jq -r --arg k "$kind" '.items[].metadata.name | select(test("^[a-hjkmnp-tv-z][0-9a-hjkmnp-tv-z]{9}$") | not) | "\($k)/\(.)"'
done
```

A difference in the count is a record NetBox no longer has. The old importer
kept such records, reported as `RetainedMissingSource`. The new import does
not create them again.

Then add each imported record to the name map, matched on the importer's
labels:

```sh
for kind in racks powerfeeds manufacturers devicetypes deviceclaims devices cables; do
  key='.items[] | select(.metadata.labels["netbox.miloapis.com/id"])
    | [.metadata.labels["netbox.miloapis.com/type"] + "/" + .metadata.labels["netbox.miloapis.com/id"], .metadata.name] | @tsv'
  join -t "$(printf '\t')" \
    <(jq -r "$key" "$BACKUP/$kind.json" | sort) \
    <(pk get "$kind.fleet.datumapis.com" -o json | jq -r "$key" | sort) \
    | awk -F '\t' -v k="$kind" '{print k "\t" $2 "\t" $3}' >> "$BACKUP/names.tsv"
done
```

## 7. Restore the details people entered by hand

Compare each saved record with its new one and restore what the importer did
not write. Names in references differ, so translate them with
`$BACKUP/names.tsv` first.

```sh
diff <(jq -S --arg o "<old name>" '.items[] | select(.metadata.name == $o) | {labels: .metadata.labels, spec}' "$BACKUP/devices.json") \
     <(pk get device "<new name>" -o json | jq -S '{labels: .metadata.labels, spec}')
```

Restore these where the saved record has them:

- **Records the importer does not create:** PowerPanels, and any record
  created through the staff portal or by hand, with no
  `netbox.miloapis.com/id` label. Create each under a new ID, as in step 5,
  and add its `kind`, old name and new name to `$BACKUP/names.tsv`.
- **PowerFeed `spec.panelRef`:** the importer writes no PowerPanels and no
  `panelRef`. Set it on every PowerFeed whose saved record has one, to the new
  PowerPanel's name and UID.
- **Device labels** that a `DeviceCommissioningPlan` selects on. A plan
  selects Devices by label, so a Device without them has no current plan.
- **Device `spec.reportedPlacement`**, with its Facility and Rack names
  translated.
- **Device `spec.externalWorkload`**, before step 8 and before any staff role
  binding returns. Without it Fleet would let staff wipe a server that runs a
  workload. Keep `state`, `reason` and `reference`, and set `revision` to 1.
- **Display names on records the portal created.** Devices get none.
- **Any other field someone set outside the importer**, such as a
  DeviceType's `spec.class`. This lists each saved record with a manager
  other than the importer, Flux or the UUID completer, and the top-level
  `spec` fields that manager owns:

  ```sh
  for kind in $INVENTORY; do
    jq -r --arg k "$kind" '.items[] | .metadata.name as $n | .metadata.managedFields[]?
      | select(.subresource == null)
      | select(.manager | IN("netbox-provider", "kustomize-controller", "fleet-uuid-completer") | not)
      | ((.fieldsV1."f:spec" // {}) | keys - ["."] | map(ltrimstr("f:"))) as $f
      | select($f | length > 0)
      | "\($k)/\($n) \(.manager) \($f | join(","))"' "$BACKUP/$kind.json"
  done
  ```

  Restore only a field the new record does not have. Leave out:
  - a field the importer writes on the new record;
  - identity, `claimRef` and placement, which cannot change;
  - a Device's `displayName`, because Devices no longer have one.

  Fields Flux owns come back from the deploying repository in step 5. The
  completer adds each UUID again in step 9.

Write under your own field manager, for example
`--field-manager=fleet-inventory-move`, and never change a field the
importer owns. Identity, `claimRef` and placement are immutable, so they
cannot be restored; the importer writes them.

AssetNotes stay on the old records, because a note names its record by UID
and cannot be edited. To carry a note over, write a new note on the new
record.

**Check:** the diff of each restored record shows only the fields the
importer writes differently, and translated names.

## 8. Point each BMC credential at its new Device

The approved pin stays valid. It is the SHA-256 of the BMC's TLS public key,
held in the credential, and names no Device. Only the reference to the
Device changes.

1. For each Device, confirm that the new record names the same BMC and the
   same server as the old one. Discovery's first accepted read can record a
   system UUID permanently, so do not repoint a credential whose endpoint or
   serial differs.

   ```sh
   jq -r --arg o "<old name>" '.items[] | select(.metadata.name == $o) | "\(.spec.bmc.endpoint) \(.spec.identity.serial)"' "$BACKUP/devices.json"
   pk get device "<new name>" -o json | jq -r '"\(.spec.bmc.endpoint) \(.spec.identity.serial)"'
   ```

2. Repoint discovery's credential Secret.

   ```sh
   kubectl --context "<management-cluster-context>" -n "$CREDS" annotate secret "<secret>" \
     --overwrite fleet.datumapis.com/device-name="<new name>"
   ```

   The change starts a new discovery attempt at once.

3. Rename the Device's keys in each cell's `fleet-site-bmc` Secret, where the
   environment keeps its source: `default_<old>.username`, `.password` and
   `.tlsPublicKeySHA256` become `default_<new>.*`. The older
   `<old>.*` form, with no prefix, is deprecated: rename it to
   `default_<new>.*` too. The site reads the keys on every use and
   needs no restart. See [credential names](site-execution.md#credential-names).
   A Redfish-mode site instead reads a Secret named `bmc-` and the first 20 hex
   digits of the SHA-256 of `default/<name>`. Create it under the new Device's
   name, with the label `fleet.datumapis.com/bmc-credential: "true"` and the
   same three annotations as discovery's Secret. The site ignores a Secret
   without the label.

   ```sh
   printf 'bmc-%s\n' "$(printf '%s' "default/<new name>" | shasum -a 256 | cut -c 1-20)"
   ```

4. Where the manager runs hardware telemetry, repoint each Secret labelled
   `fleet.datumapis.com/telemetry-credential: "true"`. The controller matches
   it to a Device on five annotations, and two of them change:
   `fleet.datumapis.com/device-name` and `fleet.datumapis.com/device-uid`.

   ```sh
   uid=$(pk get device "<new name>" -o jsonpath='{.metadata.uid}')
   kubectl --context "<telemetry-cluster-context>" -n "<telemetry namespace>" annotate secret "<secret>" --overwrite \
     fleet.datumapis.com/device-name="<new name>" fleet.datumapis.com/device-uid="$uid"
   ```

   `fleet.datumapis.com/project`, `fleet.datumapis.com/project-uid` and
   `fleet.datumapis.com/device-namespace` stay as they are.

Re-approve a pin only if discovery reports `PinMismatch`. That means the BMC
presents another key than the one approved, and needs the out-of-band check
in [Approving a pin](bmc-discovery.md#approving-a-pin).

**Check:** each new Device reports `Authenticated=True` and
`PublicKeyUnique=True`, and no Device reports `CredentialConflict`.

```sh
pk get device "<new name>" -o json \
  | jq '.status.conditions[] | select(.type | IN("Authenticated","Discovered","IdentityMatched","PublicKeyUnique")) | {type, status, reason}'
```

`PublicKeyUnique=False` while an old Device exists means it was not deleted
in step 4.

## 9. Wait for discovery to record each system UUID

Discovery writes what the BMC reports to the Device's status and compares it
with the record. It sends Redfish `GET` requests only.

The importer creates Devices without a system UUID. Where the
[UUID completer](../development/imported-device-uuid.md#complete-automatically)
runs, it adds the UUID discovery observed once `Authenticated`, `Discovered`,
`IdentityMatched` and `PublicKeyUnique` are all `True`, and the BMC's serial
equals the Device's exactly. It completes one Device at a time and at most
four an hour, so a hundred Devices take about 25 hours.

> [!WARNING]
> **Not possible without the completer.** Device identity is immutable, and
> while the completer's admission is installed a Device cannot be created with
> a UUID. Without the completer, a recreated Device stays serial-only, and
> step 10 refuses it.

A Device is done when `IdentityMatched=True` with reason `Matched` and
`spec.identity.systemUUID` equals the UUID saved in step 2.

**Check:** this lists each Device whose UUID is missing or differs from the
saved one. When it prints nothing, step 9 is done.

```sh
join -a 1 -a 2 -e missing -o 0,1.2,2.2 \
  <(jq -r '.items[] | "\(.spec.identity.serial) \(.spec.identity.systemUUID // "-")"' "$BACKUP/devices.json" | sort) \
  <(pk get devices.fleet.datumapis.com -o json | jq -r '.items[] | "\(.spec.identity.serial) \(.spec.identity.systemUUID // "-")"' | sort) \
  | awk '$2 != $3 && !($2 == "-" && $3 != "missing")'
```

Each line is a serial, the saved UUID and the new one. `missing` in the
second column is a Device that did not exist before, and in the third a
Device that was not created again or whose serial changed. A Device saved
with `-` had no UUID before, so the check skips whatever UUID it has now.

A UUID that differs from the saved one is a wrong server or a wrong record.
Stop for that Device: a UUID cannot be changed without retiring and
recreating the Device again.

## 10. Register the capacity and its reservations again

Capacity takes its DeviceClaim's name, so each one is new. Register again
only the capacity saved in step 1. It is one of two kinds:

- **Installed capacity** names a Device in `spec.deviceRef`.
- **Planned capacity** names only a DeviceClaim, and an expected
  MachineProfile in `spec.expectedMachineProfileRef`. It holds a slot, and
  often a reservation, for a server that has not arrived.

List each kind with its old name:

```sh
jq -r '.items[] | "\(if .spec.deviceRef then "installed" else "planned" end) \(.metadata.name)"' \
  "$BACKUP/machinecapacities.json"
```

1. Register each installed capacity. The staff portal's registration form
   sends this same request.

   ```sh
   pk get device "<new name>" -o json | jq --arg op "$(new_id)" '{
     apiVersion: "metal.datumapis.com/v1alpha1", kind: "MachineCapacity",
     metadata: {name: .spec.claimRef.name, namespace: "default", annotations: {
       "fleet.datumapis.com/registration-device-uid": .metadata.uid,
       "fleet.datumapis.com/registration-device-version": .metadata.resourceVersion,
       "fleet.datumapis.com/registration-operation": $op}},
     spec: {deviceClaimRef: {name: .spec.claimRef.name}, deviceRef: {name: .metadata.name},
       allocationPolicy: "Disabled", reclaimPolicy: "Retain", cleaningPolicyRef: {name: ""}}}' \
     | pk create --field-manager=fleet-capacity-registration -f -
   ```

   Admission requires the Device's current resourceVersion. Discovery's status
   writes change it, so run the command again when it is refused for that.

   Register each planned capacity under its slot's new DeviceClaim name,
   from `$BACKUP/names.tsv`. MachineProfiles are not inventory records, so
   the saved profile name still holds.

   If `names.tsv` lists no new DeviceClaim, the slot was not imported:
   - **NetBox has the slot:** list it as `Physical` in the NetBox mapping,
     with a new `revision`, as the importer's runbook says for planned
     slots. Placement cannot change once the claim exists, so correct it in
     NetBox first. When the importer has created the claim, add it to the
     name map:

     ```sh
     printf 'deviceclaims\t%s\t%s\n' "<old claim name>" "<new claim name>" >> "$BACKUP/names.tsv"
     ```

   - **NetBox lacks the slot:** create the claim by hand under a new ID, as
     in step 5, and add it to `names.tsv` the same way.

   ```sh
   old="<old claim name>"
   new="$(awk -F '\t' -v o="$old" '$1 == "deviceclaims" && $2 == o {print $3}' "$BACKUP/names.tsv")"
   jq --arg o "$old" --arg n "$new" --arg op "$(new_id)" '.items[] | select(.metadata.name == $o) | {
     apiVersion: "metal.datumapis.com/v1alpha1", kind: "MachineCapacity",
     metadata: {name: $n, namespace: "default", annotations: {
       "fleet.datumapis.com/registration-operation": $op}},
     spec: ({deviceClaimRef: {name: $n}, expectedMachineProfileRef: .spec.expectedMachineProfileRef,
       expectedDelivery: .spec.expectedDelivery,
       allocationPolicy: "Disabled", reclaimPolicy: "Retain", cleaningPolicyRef: {name: ""}}
       | with_entries(select(.value != null)))}' "$BACKUP/machinecapacities.json" \
     | pk create --field-manager=fleet-capacity-registration -f -
   ```

   Planned capacity carries only the operation annotation, because it pins
   no Device.

2. Restore the saved settings, with the capacity still `Disabled`: the
   `fleet.datumapis.com/capacity-pool` label, `spec.cleaningPolicyRef`,
   `spec.locationRef`, `spec.reservedFor`, `spec.reservationReleasePolicy`
   and `spec.httpsInstall`. Planned capacity has no `httpsInstall`, so the
   patch leaves it out.

   ```sh
   jq --arg o "<old claim name>" '.items[] | select(.metadata.name == $o)
     | {metadata: {labels: {"fleet.datumapis.com/capacity-pool": .metadata.labels["fleet.datumapis.com/capacity-pool"]}},
        spec: (.spec | {cleaningPolicyRef, locationRef, reservedFor, reservationReleasePolicy, httpsInstall}
                     | with_entries(select(.value != null)))}' \
     "$BACKUP/machinecapacities.json" > "$BACKUP/patch.json"
   pk patch machinecapacity "<new claim name>" --type merge --patch-file "$BACKUP/patch.json"
   ```

Leave the capacity `Disabled`. Enabling it for sale is a separate decision,
and it is not `Available` until the server passes commissioning again.

3. **Restore adoption last, as a deliberate change.** Adopted capacity that is
   `Disabled` and reserved binds a reserved-only Machine of its project, with
   no commissioning. Restoring `spec.adoption` therefore reopens binding for
   that server. Do it only once the steps above are checked, and only when
   the project may take the server again. Patch each capacity that had it on
   its own: adoption needs the reservation to name a Project first.

   ```sh
   jq --arg o "<old claim name>" '.items[] | select(.metadata.name == $o) | {spec: {adoption: .spec.adoption}}' \
     "$BACKUP/machinecapacities.json" > "$BACKUP/adoption.json"
   pk patch machinecapacity "<new claim name>" --type merge --patch-file "$BACKUP/adoption.json"
   ```

**Check:** each reservation names the same project as before, and each
offering grants the same projects.

```sh
diff <(jq -r '.items[] | "\(.spec.deviceRef.name // "-") \(.spec.reservedFor.name // "-")"' "$BACKUP/machinecapacities.json" | sort -k2) \
     <(pk get machinecapacities.metal.datumapis.com -o json | jq -r '.items[] | "\(.spec.deviceRef.name // "-") \(.spec.reservedFor.name // "-")"' | sort -k2)
```

Device names differ between the two lists. Translate them with
`$BACKUP/names.tsv`, or compare the project column alone.

## 11. Turn on the name-format check

The `config/components/inventory-name-format` component refuses to create an
inventory record whose name is not a random ID. It checks creates only, so a
record with an old name can still be updated and deleted. See the
[deployment guide](../../config/README.md).

1. Confirm every provider project the Milo root serves has finished this
   move. Run step 6's check in each one. Where the component applies, it
   refuses any create under an old name, including an older importer's.
2. In the deploying repository, add the component to the Milo root and let
   Flux apply it.

**Check:** in each provider project, creating a record with an old-style
name is refused, and nothing is created. Run this with `pk` pointed at each
project in turn. A project that accepts it is not covered by the check.

```sh
pk create --dry-run=server -f - <<'YAML'
apiVersion: fleet.datumapis.com/v1alpha1
kind: Facility
metadata: {name: name-check-test, namespace: default}
spec: {displayName: Name check test}
YAML
```

The refusal must start `An inventory record must be named with a random ID`.
A server-side dry run passes through admission and stores nothing.

## Afterwards

1. Restore the operation role bindings removed in step 1, and `bmcRecovery`
   in the manager's configuration.
2. Remove the old keys from `fleet-site-bmc` once each new Device reads its
   BMC.
3. Keep `$BACKUP` with the environment's private records. Never commit it.

History stays under the old names. Operations, activity, AssetNotes and the
custody of servers an allocation held keep the names they were made with.
Custody of a held server still recognizes the server by its serial, system
UUID and drives, so the server needs a verified wipe before another customer
installs on it, as before the move.

## Abort and recovery

| Where it stopped | What to do |
| --- | --- |
| Before any Device is `Retired` | Nothing is lost. Move each `Decommissioning` Device back to `Active`, resume the source as it was, restore the bindings and `bmcRecovery`, and restore each capacity's `allocationPolicy` and `spec.adoption` from the saved records. |
| Some Devices `Retired` in step 3 | Those Devices cannot return to `Active`. Finish the move for the whole inventory: references between records need every record moved at once. |
| During step 4 | Run the delete loop again. Each delete is safe to repeat. |
| An old-version importer, or Flux, recreated deleted records under old names | Suspend that writer, then retire and delete those records again. The new importer would otherwise find them by their labels and keep their names. |
| The importer stalls in step 6 | Read `status.records` and follow the importer's runbook. Do not edit `status.reservedNames` while a create's outcome is unknown: that can duplicate a record. |
| A Device's endpoint, serial or UUID differs from the saved record | Leave its credential where it is and register no capacity for it. Correct the source record, then retire and delete the Device so the importer creates it again. |
| A failure after step 4, with every old record deleted | Start again from step 5. The saved JSON holds everything the later steps restore. |
| A record NetBox no longer has, so the importer does not create it again | Create it by hand from the saved JSON under a new ID, as in step 5, then restore its details as in step 7. |
| Capacity registration says another capacity `has unresolved physical identity` | A capacity whose Device is gone still exists. Delete it as in step 3. |
