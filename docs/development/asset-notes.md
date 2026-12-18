# Asset notes

[Documentation overview](../README.md) · [Implementation status](README.md)

An `AssetNote` is a note a person or tool writes about one physical record: a
disk swap, a wipe done by hand, a ticket, an as-built link. It replaces
NetBox's journal for Fleet's records. It is the API half of slice N6 in the
asset-clarity proposal, decided as D10 option A and taken out of the parked
NetBox scope by D18. The UI composer and History tab are separate work, and
`bm wipe-record` writing notes stays parked.

Status: **implemented**. Verified by unit tests, by tests against a real API
server with the packaged webhooks and the standalone policy, and by the
activity sentence tests. No portal writes notes yet.

## The record

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: AssetNote
metadata:
  generateName: note-
  namespace: default
spec:
  author:                 # set by admission; see below
    username: alice@example.com
    uid: 6c1f3d2e-0000-4000-8000-000000000001
  targetRef:              # the record the note is about, in the same namespace
    apiGroup: fleet.datumapis.com
    kind: Device
    name: srv2-rk01-dfw3
    uid: 00000000-0000-4000-8000-000000000001
  type: Note              # Note, WipeRecord or Ticket
  text: Swapped disk 2 after SMART errors.
  links:
    - url: https://tickets.example.com/OPS-1234
      title: OPS-1234
```

- **Kind and project.** `AssetNote` is in `fleet.datumapis.com`, namespaced,
  with no status, and lives only in provider projects, beside the records it
  describes. The CRD is
  `config/components/device-operations/crds/assetnotes.yaml`; the Go types are
  in `internal/api/operations/v1alpha1/notes.go`.
- **Target.** `targetRef` names one record by API group, kind, name and UID. A
  note may name `Device`, `DeviceClaim`, `Site`, `Facility`, `Rack`,
  `PowerPanel`, `PowerFeed`, `Cable`, `Manufacturer` or `DeviceType` in
  `fleet.datumapis.com`, or `MachineCapacity` in `metal.datumapis.com`. The UID
  is required: a record later created under the same name is a different asset
  and does not inherit the notes. Nothing checks the target: admission does
  not read it, so a note can name a record that does not exist, or a UID that
  is not the current record's. The writer copies both from the record it
  shows, and a reader must not take a note as proof that its record exists.
- **Type.** `Note` is a free note. `WipeRecord` records a wipe done outside
  Fleet's own `DeviceWipe`, such as one by hand or by another tool. `Ticket`
  links the record to a ticket.
- **Text and links.** `text` is plain text, 1 to 8192 characters, and not
  blank. `links` holds up to 16 HTTPS addresses, each with an optional title of
  up to 200 characters. Photos and documents stay where they are (a drive, an
  issue); Fleet stores only the address.
- **No limit on how many.** Nothing limits how many notes a record or a
  project holds; each is up to 8 KiB of text. There is no quota for notes
  yet.

## Who wrote it

`spec.author` is the authenticated caller who created the note, and nobody can
write a note in another person's name.

- In Milo, `config/components/device-operations/asset-note-webhook.yaml`
  routes note creates to two webhooks that `fleet-registration` serves
  (`internal/assetnote`). The mutating webhook writes the caller's username, and
  UID when the credential has one, into `spec.author`, replacing anything the
  client sent. The validating webhook, which runs after it, refuses a create
  whose author is not the caller and any update that changes the spec. Both
  refuse a create from a caller outside the configured provider projects, as
  the operation creator webhook does. Both are fail-closed and match only
  `assetnotes`: the mutating one on create, the validating one on create and
  update. If `fleet-registration` is down, only note creates and updates
  fail.
- A third webhook, `deletes.assetnotes.fleet.datumapis.com`, admits every
  note delete and records the deleted note's record in the delete's audit
  event; see [Activity](#activity). It fails open, so a delete, a namespace's
  cascade included, never waits on `fleet-registration`.
  `TestWebhooksMatchOnlyNotes` pins all three rules.
- On a plain cluster, `config/standalone/asset-note-author.yaml` is a
  ValidatingAdmissionPolicy. A plain cluster has no mutating webhook, so it
  refuses a create whose author is not the caller instead of correcting it.
- `config/milo-synthetic` installs no webhooks, as for every other kind in the
  component, so there the stored author is whatever the client sent.

A client should send its own identity as the author. Production replaces it
anyway, and the synthetic and standalone roots need it.

## Immutable, and who may delete

The spec cannot change after create: the CRD rule `self == oldSelf` refuses it,
and the validating webhook refuses it again. A correction is a new note.

Only the note admin role may delete a note. A note author cannot delete their
own note, so a note cannot be quietly withdrawn after others have read it. The
admin removes notes written on the wrong record or holding something that must
not stay. Deleting a note removes it from the API, not from the audit log:
see [Deleting does not erase the text](#deleting-does-not-erase-the-text).

No role grants `update` or `patch` on notes, so labels and annotations are not
editable either.

| Role | Grants |
| --- | --- |
| `fleet.datumapis.com-asset-note-viewer` | `get`, `list` and `watch` on notes |
| `fleet.datumapis.com-asset-note-author` | `create`; inherits the note viewer and the device operations viewer |
| `fleet.datumapis.com-asset-note-admin` | `create` and `delete`; inherits the note viewer and the device operations viewer |

Reading notes needs the note viewer. The device operations viewer does not
grant it, so the roles that inherit that viewer, such as the power and disk
wipe operators, do not read notes: a note can hold details that not every
operator should see. Bind the note viewer to each operator who needs notes.

## Listing a record's notes

The CRD declares `spec.targetRef.apiGroup`, `spec.targetRef.kind`,
`spec.targetRef.name`, `spec.targetRef.uid` and `spec.type` as selectable
fields, so a record's notes list with a field selector and no labels to keep in
step:

```sh
kubectl get assetnotes --field-selector spec.targetRef.uid=<record UID>
kubectl get assetnotes --field-selector spec.targetRef.kind=Rack,spec.type=Ticket
```

Select on the UID to get one record's notes; the name also matches notes about
an earlier record of the same name.

## Activity

`config/milo/activity/policies/assetnote-policy.yaml` describes a new note as
`alice@example.com added a note to device srv2-rk01-dfw3`, with the note and the
record linked, and the record's link carrying its UID so the History tab finds
it. See [Activity policies](activity-policies.md#how-the-history-tab-finds-a-servers-changes).
A deletion names the record too, as in `admin@example.com deleted wipe record
note-x7k2p from device srv2-rk01-dfw3`, so a deleted note leaves a trace on that
record's History. The API server answers a delete with a Status that names
only the note, so the delete webhook copies the note's type and record into
the delete's audit annotations: `note-type`, `target-api-group`,
`target-kind`, `target-name` and `target-uid`, each prefixed with
`deletes.assetnotes.fleet.datumapis.com/`. A Kubernetes API server records
audit annotations at every level, Metadata included, so this sentence needs
no request bodies. That is tested against the upstream API server and not
yet seen on Milo. A delete without those annotations, from a root without
the webhook or while `fleet-registration` is down, reads
`admin@example.com deleted note note-x7k2p`.

### Deleting does not erase the text

No Activity sentence includes a note's text, but the audit log keeps it. The
sentence for a new note reads the created object, so Milo must record
`fleet.datumapis.com` creates at the `RequestResponse` level (see
[Activity policies](activity-policies.md)), and that audit event holds the
whole note, text included. Deleting the note leaves that event in place. A
note that held a password or another secret still exposed it to everyone who
can read the audit log: change the secret, do not rely on the delete.

## Where it ships

The component `config/components/device-operations` holds the CRD, the
ProtectedResource, the roles and the webhooks. `config/milo` installs all of
it; `config/milo-synthetic` installs the kind, ProtectedResource and roles
without webhooks; `config/standalone` installs the CRD and its author policy.

The webhook configurations in `asset-note-webhook.yaml` ship without a CA
bundle, as the other registration webhooks do. Before a root API server can
call them, patch each of the three webhooks' `clientConfig.caBundle` to the
CA that signs `fleet-registration`'s serving certificate, along with the
other inputs in the
[registration rollout](inventory-capacity-registration.md#production-packaging-and-rollout).
Until then every note create and edit is refused, and every note delete
goes ahead without naming its record in Activity.

## Tests

```sh
go test ./internal/assetnote/ ./internal/api/operations/v1alpha1/
./hack/validate-activity-policies.sh
```

`internal/assetnote` tests the handlers alone, then against a real API server
(needs `KUBEBUILDER_ASSETS`; see [Build, test, and run](README.md#build-test-and-run)):
the stored author is the caller whatever the client sent, the spec does not
change, a caller outside the provider projects is refused, the schema refuses
bad targets, types, text and links, field selectors list a record's notes, and
the standalone policy refuses a forged author. With a real audit log, a
note's delete carries the record in the webhook's audit annotations.
`internal/api/operations/v1alpha1` pins the CRD contract, the target kinds and
selectable fields against the Go types, and the roles.
