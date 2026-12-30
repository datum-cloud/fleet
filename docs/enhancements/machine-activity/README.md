---
status: provisional
stage: alpha
---

# Machine activity

[Documentation overview](../../README.md) · [Functionality guide](../../functionality/README.md) · [Machine lifecycle](../machine-lifecycle/README.md)

- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-goals](#non-goals)
- [Proposal](#proposal)
  - [User stories](#user-stories)
  - [Reading a Machine's history](#reading-a-machines-history)
  - [After a release](#after-a-release)
  - [Notes, constraints, and caveats](#notes-constraints-and-caveats)
  - [Risks and mitigations](#risks-and-mitigations)
- [Design details](#design-details)
  - [API design](#api-design)
    - [Installation](#installation)
    - [Event](#event)
    - [ActivityPolicy](#activitypolicy)
  - [What the Activity service supports](#what-the-activity-service-supports)
  - [Request entries](#request-entries)
  - [Result entries](#result-entries)
  - [One row per operation](#one-row-per-operation)
  - [Actors](#actors)
  - [Retention](#retention)
  - [Logins removed](#logins-removed)
  - [Restarts and concurrency](#restarts-and-concurrency)
  - [Implementation decisions](#implementation-decisions)
  - [Acceptance tests](#acceptance-tests)
- [Production readiness review questionnaire](#production-readiness-review-questionnaire)
- [Implementation history](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure needed](#infrastructure-needed)

## Summary

A Machine's History and the project's Activity say who did what to a Machine
and how it ended, in one sentence per operation: the actor, a verb, the image
by its label, the Machine, and an outcome only when the operation did not
plainly succeed. "You installed Debian 12 on web-1". "You started an Ubuntu
24.04 install on db-2 · Install failed". "Datum erased the disks of web-1". The
person who asked is named from the platform's audit trail, Datum's own work
reads as Datum, and a released Machine's history stays in the project's
Activity for 60 days. This closes datum-cloud/fleet#940.

Before this design, Datum recorded requests only: an install's start was in
Activity, its end was not. Datum's own work read as "Fleet", and sentences
named images and installs by their object names. The cloud portal did not read
Activity at all. It built History from times on the Machine and its installs,
so it could not say who asked. Nothing about a released Machine stayed
readable. The [implementation status](../../development/README.md) and
[Activity policies](../../development/activity-policies.md) record what exists.

Status: the request sentences of the Machine and Installation policies, the
event rules, the install, replace, erase and release result Events, and the
cloud portal's History feed with the install and release fold are **implemented
and tested**; see [result
entries](../../development/activity-policies.md#result-entries). Proposed: the
label stamp in admission (request sentences name the image until it lands), the
remaining result reasons, "Datum" in the provider kinds' policies, the restart
fold, and the spinner on a row that still runs. Datum writes core/v1 Events,
which the Activity service reads as it reads `events.k8s.io/v1` ones; the event
rules match the reporter through `actor`, which both shapes set.

## Motivation

After a few install attempts, a customer cannot tell which History line belongs
to which attempt, which one succeeded or who asked for it. Two builds of one
image read the same, and the history ends when the Machine is released.

### Goals

- One History row per customer operation, naming who asked and, once known, how
  it ended.
- A row of its own for Datum's work: assigning a server, erasing its disks,
  taking it back.
- The same sentences in both portals and on the command line.
- A released Machine's rows stay in the project's Activity.
- No sentence names a site, server, serial, controller or install ID.

### Non-goals

- Install and erase steps. A row only opens them.
- An operation's outcome, cause and disk effect. This design only words them.
- Staff sentences for provider-side work, apart from the actor's name.
- History longer than the platform's Activity keeps it.

## Proposal

Every operation on a Machine becomes one sentence in one form. The request is
recorded when the customer asks, with the name of the person or service account
who asked. The result is recorded when Datum knows it. The portal folds the two
into one row that keeps the requester as its actor.

### User stories

- A customer reinstalls a Machine three times and sees three rows, each with
  the image and build it used and how it ended.
- A customer's teammate opens the Machine and sees which rows a colleague
  started and which ones Datum did on its own.
- A customer releases a Machine and later checks, in the project's Activity,
  that its disks were erased.
- A staff operator reads the same sentences the customer reads when answering a
  ticket about a Machine.
- A customer using the command line reads the same entries the portal folds.

### Reading a Machine's history

| Operation | While it runs | When it ends |
| --- | --- | --- |
| Request a Machine | | You requested web-1 |
| Server assigned | | Datum assigned a server to web-1 |
| Install | You started a Debian 12 install on web-1 | You installed Debian 12 on web-1 |
| Failed install | You started an Ubuntu 24.04 install on db-2 | You started an Ubuntu 24.04 install on db-2 · Install failed |
| Reinstall | You started a Debian 12 reinstall on web-1 | You reinstalled Debian 12 on web-1 |
| The install it replaced | | You installed Debian 12 on web-1 · Replaced |
| Power | | You set the power of web-1 to Off |
| Power restored after an outside change | | Datum set the power of web-1 back to Off |
| Restart | You started a restart of web-1 | You restarted web-1 |
| Release | You started a release of web-1 | You released web-1 |
| Erase proven | | Datum erased the disks of web-1 |
| Server taken back | | Datum took back the server of web-1 |

Only a success uses the finished verb. Any other ending keeps "started a …" and
adds its outcome: Install failed, Install not accepted, Install not confirmed,
Install interrupted, Install cancelled, Restart failed, Restart not confirmed,
Release stopped. A row that still runs shows a spinner. Its own actor reads
"You", another person by name, a service account by its name, and the platform
as Datum. The image label links to the install's steps and the Machine name to
the Machine.

### After a release

A released Machine leaves the list, and its rows stay in the project's Activity
for 60 days from each row's time. The customer finds them by the Machine's
name. "Datum erased the disks of web-1" appears only once the erase is proven,
and its steps still open from it.

### Notes, constraints, and caveats

- The platform keeps Activity for 60 days. A Machine older than that loses its
  oldest rows.
- The project's Activity page shows a request and its result as two rows. Only
  the Machine page folds them, until the platform's feed can.
- Sentences need the platform to record full request bodies for Metal. Without
  them, rows name the Machine but not the image or the power setting.

### Risks and mitigations

- **A result missing from History:** [Result entries](#result-entries) are
  recorded before the status that says so, and retried.
- **Duplicate rows after a restart:** [Restarts and concurrency](#restarts-and-concurrency)
  give each record one derived identity.
- **Wrong actor on a row:** [Actors](#actors) take the requester from the audit
  trail, never from request text.
- **An erase shown before it is proven:** [Result entries](#result-entries)
  record it only after the verified wipe closes the cleaning obligation.
- **Forged Datum rows:** [Implementation decisions](#implementation-decisions)
  ask Milo to record who created each record.

## Design details

### API design

Examples show selected fields; [complete examples](api-examples.md) give whole
objects. Names, UIDs and times are synthetic.

#### Installation

```yaml
apiVersion: metal.datumapis.com/v1alpha1
kind: Installation
metadata:
  name: web-1-x7k2p
  namespace: default
  annotations:
    # The audit trail sees only the request and its response, and the label
    # lives on the customer's MachineImage. Admission copies it here so the
    # request sentence can name "Debian 12" while the install runs.
    metal.datumapis.com/image-display-name: Debian 12
spec:
  # Set by admission today. Result records copy it so a sentence read on its
  # own still names who asked.
  creator: {username: alice@example.com, uid: user-3f9a}
  machineRef: {name: web-1}
  imageRef: {name: debian-12-20261215}
  # None reads "install"; any other predecessor reads "reinstall".
  expectedPredecessor: {type: None}
```

The Installation's mutating admission webhook, which already sets
`spec.creator`, sets `metal.datumapis.com/image-display-name` on create from
`status.resolved.displayName` of the customer `MachineImage` that
`spec.imageRef` names (see [OS images](../machine-images/README.md)). It writes the image
name when the image has no label or cannot be read; a failed read never refuses
the create. The validating webhook refuses a client value and any change after
create. The label is display text; nothing decides from it. The webhook gains
read access to `MachineImage` in consumer projects.

#### Event

```yaml
apiVersion: events.k8s.io/v1
kind: Event
metadata:
  # The Machine's name and 16 hex characters of a digest of the Machine's UID,
  # the reason and its key. A retry derives the same name.
  name: web-1.5d0c2e7a91b4f386
  namespace: default
  # A UUID made from the same digest, so storage drops a retried copy.
  uid: 6f1d2c3b-8a9e-5b40-9c71-2d4e6f8a0b13
  annotations:
    # What the sentence needs that the Event does not hold otherwise.
    metal.datumapis.com/requester: alice@example.com
    metal.datumapis.com/requester-uid: user-3f9a
    metal.datumapis.com/image-display-name: Debian 12
    metal.datumapis.com/reinstall: "false"
    # The customer steps, kept so a row opens them after its install or
    # Machine is gone. History only, never evidence.
    metal.datumapis.com/steps: '[{"name":"WaitingForSite","state":"Done","startedAt":"2026-12-24T14:20:02Z","endedAt":"2026-12-24T14:21:10Z"}]'
# Every result regards the Machine, so a filter by its name or UID finds it
# after release.
regarding: {apiVersion: metal.datumapis.com/v1alpha1, kind: Machine, name: web-1, uid: 0b6d9c4e-1f2a-4c3d-8e5f-7a9b0c1d2e3f}
# Install reasons name the Installation, which keys the row's fold.
related: {apiVersion: metal.datumapis.com/v1alpha1, kind: Installation, name: web-1-x7k2p, uid: 9e8d7c6b-5a4f-4e3d-2c1b-0a9f8e7d6c5b}
reason: InstallSucceeded
type: Normal
note: Debian 12 install finished.
# Customers can read it in raw output, so it names the service, not Fleet.
reportingController: metal.datumapis.com/platform
reportingInstance: metal.datumapis.com/platform
eventTime: "2026-12-24T14:43:12.000000Z"
```

Datum creates each result Event in the customer's project, through the same
Milo client that writes the Machine's status. `note` is a fixed sentence with
no actor. `eventTime` is when the fact happened. Requester annotations come from
the Installation's `spec.creator`; the label from `status.resolvedImage.displayName`
([OS images](../machine-images/README.md)), else the image name. Steps come from the Installation's
`progress.steps` ([operation progress](../operation-progress/README.md#the-kept-step-record)), or for `DisksErased` from the Machine's
`status.release.erase.step` ([erase progress](../machine-lifecycle/README.md#erase-progress-during-release)), at most five. `PowerReapplied`
carries `metal.datumapis.com/power: On` or `Off`. Power Events keep the names
the [power design](../machine-lifecycle/README.md#power-readings-and-settings) gives them, and like the result Events
each is read by name before it is created and carries a UID derived with its name.

#### ActivityPolicy

```yaml
apiVersion: activity.miloapis.com/v1alpha1
kind: ActivityPolicy
metadata:
  name: metal.datumapis.com-machine
spec:
  resource: {apiGroup: metal.datumapis.com, kind: Machine}
  # The audit rules keep their guards and change their words.
  auditRules:
    - name: release
      match: >-
        audit.verb == 'delete' && audit.responseStatus.code < 300
        && !audit.requestURI.contains('dryRun=') && has(audit.objectRef.name)
      summary: >-
        {{ actor.startsWith('system:') ? 'Datum' : link(actor, actorRef) }}
        started a release of {{ link(audit.objectRef.name, audit.objectRef) }}
  # New: one rule per result reason, only from Datum's reporting controller.
  eventRules:
    - name: disks-erased
      match: >-
        event.reportingController == 'metal.datumapis.com/platform'
        && event.reason == 'DisksErased'
      summary: >-
        Datum erased the disks of
        {{ link(event.regarding.name, event.regarding) }}
```

The generator writes every rule and its sentence tests. An event rule matches
only `metal.datumapis.com/platform` and a known reason; any other Event makes no
entry. Every annotation is read behind `has()`, because a summary error sends
the Event to the dead-letter queue. The Installation policy changes only its
audit rules.

### What the Activity service supports

Read from the public [milo-os/activity][activity] repository and the datum-ui
[activity component][ui-readme]. Behaviour in a running Milo was not tested.

| Question | Finding |
| --- | --- |
| Event rules | `spec.eventRules` sits beside `auditRules`, first match wins, chosen by the Event's `regarding` API group and kind. Both `core/v1` and `events.k8s.io/v1` Events are accepted. See the [ActivityPolicy guide][policy-guide]. |
| Fields read | The whole Event as `event`: `reason`, `type`, `note`, `regarding`, `related`, `metadata` with annotations, times. `actor` is `reportingController`, else `source.component`. |
| Actor and source | Always type `controller`, `changeSource` always `system`. Nothing checks who created the Event. |
| Tenant | The project whose control plane the Event was created through, stamped as `platform.miloapis.com/scope.type` and `scope.name`. |
| Related resources | `spec.relatedUIDs` holds the UIDs of the entry's resource, its `related` list and every link. datum-ui's `includeRelated` filters on it unless set to `false`. |
| Retention | Activities and Events: a 60-day delete TTL ([data model][data-model]). Audit logs: no delete TTL in the default schema. One query spans at most 30 days by default. |
| Deleted objects | An entry is a row of its own, removed only by the TTL. A deleted Machine's entries are still found by its UID or name. |
| Changes | Entries are read-only. A reindex rebuilds them from audit logs within the 60-day window. Folding is the reader's job. |
| Event names | Not unique. Create gives an Event without a UID a new one. Storage removes duplicates by namespace, name and UID; a client-set UID is kept by the backend. |
| datum-ui | The summary opens with the actor. A leading User link or actor name is dropped in a thread; a User link for the viewer reads "You" (`currentUser`). A controller is labelled "Datum". The default filter hides system activity. |

Not confirmed:

- whether Milo's project events proxy keeps a client-set `metadata.uid`;
- whether project members may create Events in their projects;
- whether the manager's role takes effect in every consumer project. It holds
  `core.miloapis.com/events.create` and `core.miloapis.com/events.get`, as the
  custody coordinator's role does in the provider project.

The custody coordinator's Events follow the same rule as the result Events: each
is read by name before it is created and carries a UID derived with its name, so a
retried pass or a restarted coordinator records a wipe step once.

### Request entries

Request entries come from the Machine and Installation policies' audit rules.
The guards stay: no dry runs, only 2xx responses unless the rule reads the
object, and a body-free fallback after each rule that reads one.

| Kind | Rule | Matches | Sentence |
| --- | --- | --- | --- |
| Machine | create | Create | `<actor> requested web-1` |
| Machine | power | A patch that sets `spec.powerState` | `<actor> set the power of web-1 to Off` |
| Machine | restart | A patch that sets `spec.restartRequest` | `<actor> started a restart of web-1` |
| Machine | release | Delete | `<actor> started a release of web-1` |
| Machine | update | Any other person's change | `<actor> changed web-1` |
| Installation | install | Create, `spec.expectedPredecessor.type` is `None` | `<actor> started a Debian 12 install on web-1` |
| Installation | reinstall | Create, any other predecessor | `<actor> started a Debian 12 reinstall on web-1` |
| Installation | delete | Delete | `<actor> deleted the record of a Debian 12 install on web-1` |
| Installation | update | Any other person's change | `<actor> changed a Debian 12 install on web-1` |

"a" becomes "an" before a label that starts with a vowel. The power rules cover
the portal and the command line, which both set `spec.powerState` under the
[power design](../machine-lifecycle/README.md#power-readings-and-settings). The location, kind nouns, Installation names and the
change-reason suffix leave customer sentences; provider kinds keep the suffix.
Datum's own writes stay undescribed.

Without request bodies, where Milo records `metal.datumapis.com` at the
`Metadata` audit level, the fallbacks read `<actor> changed web-1` and
`<actor> started an install`. The agreed sentences need the `RequestResponse`
level, step 1 of
[what has to happen before they run](../../development/activity-policies.md#what-has-to-happen-before-they-run).

### Result entries

| Reason | Type | When | Writer |
| --- | --- | --- | --- |
| `ServerAssigned` | Normal | The Machine's `Bound` condition first turns `True`. | Machine handler |
| `InstallSucceeded` | Normal | The Installation's `outcome.result` is written as `Installed`. | Installation handler |
| `InstallFailed`, `InstallNotAccepted`, `InstallNotConfirmed`, `InstallInterrupted`, `InstallCancelled` | Warning | `outcome.result` is written as `Failed`, `NotAccepted`, `NotConfirmed`, `Interrupted` or `Cancelled`. Outcomes are defined in [how an Installation ended](../machine-lifecycle/README.md#how-an-installation-ended); the reasons follow its names. | Installation handler |
| `InstallReplaced` | Normal | The Installation's phase is written as `Replaced` ([replaced Installations](../machine-lifecycle/README.md#replaced-installations)). | The writer of that phase |
| `PowerReapplied` | Normal | Datum starts a power operation to return the server to its setting after a change Datum did not make. | Power projector |
| `Restarted`, `RestartFailed`, `RestartNotConfirmed` | Normal, Warning, Warning | The latest restart's result is written: `Fulfilled`, `Failed` or `ResultUnknown` on `PowerRequestFulfilled`. | Power projector |
| `LoginsRemoved` | Normal | The last login on the Machine's Installations is removed, at release or after the provider took the server back. | Installation handler |
| `DisksErased` | Normal | The release's wipe succeeded and custody closed the Cleaning gate on its evidence. Progress and an unverified wipe never count. | Machine handler |
| `ReleaseStopped` | Warning | The Machine's `Ready` reason turns `ReleaseBlocked` or `ReleaseUnproven`. One per turn. | Machine handler |
| `Released` | Normal | The release has ended, just before the Machine's finalizer is removed. | Machine handler |
| `ServerTakenBack` | Warning | The provider took the server back. | Machine handler |

`PowerApplied` and `PowerPending` from the power design make no entries: the
power request already says what is true, and the Power card shows whether it is
met. The power projector records no `PowerReapplied` after Datum's own install.

Sentences:

| Reason | Sentence |
| --- | --- |
| `ServerAssigned` | Datum assigned a server to web-1 |
| `InstallSucceeded` | `<requester>` installed Debian 12 on web-1 (reinstalled when `reinstall` is true) |
| Other install reasons | `<requester>` started a Debian 12 install on web-1 · Install failed (or Install not accepted, Install not confirmed, Install interrupted, Install cancelled) |
| `InstallReplaced` | `<requester>` installed Debian 12 on web-1 · Replaced |
| `PowerReapplied` | Datum set the power of web-1 back to Off |
| `Restarted` | Datum restarted web-1 |
| `RestartFailed` | Datum couldn't restart web-1 · Restart failed |
| `RestartNotConfirmed` | Datum may not have restarted web-1 · Restart not confirmed |
| `LoginsRemoved` | Datum removed the logins of web-1 |
| `DisksErased` | Datum erased the disks of web-1 |
| `ReleaseStopped` | Datum couldn't finish the release of web-1 · Release stopped |
| `Released` | Datum released web-1 |
| `ServerTakenBack` | Datum took back the server of web-1 |

`<requester>` is a User link to `{apiGroup: iam.miloapis.com, kind: User, name:
<requester-uid>}` with the username as text, or the plain username for a Milo
service account (`…@<project>.identity.miloapis.com`), or "Datum" with no
requester. The Machine links with its UID from `regarding`, the label with the
Installation from `related`.

Each Event is written once per key: the Installation's UID for install reasons,
the restart token for restart reasons, the condition's transition time for
`ReleaseStopped`, the reason alone for the rest. A handler writes the Event
before the status write that records the fact. If the Event fails, the handler
requeues and holds the status for up to 2 minutes after the fact; then it writes
the status without the Event and logs it. A lost Event loses one History entry,
not a result. The Events API does not check that `regarding` exists, and
`Released` is written before the finalizer goes.

### One row per operation

Entries cannot change, so the portal folds them into one row per operation.

The diagram shows an install request reaching Activity through the audit log, its result arriving as an Event in the customer's project, and the portal folding both into one row:

![An install request enters Activity through the audit log, its result enters as an Event in the customer project, and the cloud portal folds both entries into one row](diagrams/result-fold.svg)

| Group | Request entry | Result entries |
| --- | --- | --- |
| An install attempt | The Installation's create, by its UID, or its name without bodies | Install reasons whose `related` is that Installation |
| A restart | The newest restart request on the Machine before the result | `Restarted`, `RestartFailed`, `RestartNotConfirmed` |
| A release | The Machine's delete | `Released`, `ReleaseStopped` |

Every other entry is its own row. The portal knows a request entry by its
sentence, from the table of words the policy generator writes the rules from.

A row reads:

1. With no result, the request as written, with a spinner while the live object
   says the operation runs.
2. With a result and no suffix, the request's actor and the result's sentence
   after its leading actor: "You released web-1".
3. With a suffix, the request's sentence and the suffix: "You started an Ubuntu
   24.04 install on db-2 · Install failed".
4. `InstallReplaced` adds " · Replaced".
5. With no request in the window, the newest result as written.

The row keeps the request's actor and time; the detail shows each entry's time.
The fold lives in the shared portal code. The Machine page runs the datum-ui
feed hook, folds, and hands the result to `Activity.Root` as its feed, filtered
to the Machine's UID or its Installations' UIDs in `spec.relatedUIDs`, with
system activity shown. The project Activity page does not fold. View all opens
it filtered to the Machine's name with `source=all`; there an install's request
appears only unfiltered, and its result carries the requester.

### Actors

| Who acted | Request entry | Result entry | Portal |
| --- | --- | --- | --- |
| The viewer | Their username, linked as a User | Install results: their User link | "You" (`currentUser`) |
| Another person | Their username, linked | Install results: their User link | Their name, as datum-ui shows people |
| A Milo service account | Its username | Install results: its username | Its name |
| Datum's controllers, or any other `system:` identity | "Datum" | "Datum" | "Datum" |

A request's actor is the authenticated caller in the audit log. A result names
the requester only from `spec.creator`, which admission sets from the same
caller. A row takes its actor from its request entry. "Datum" replaces "Fleet"
in every policy, the provider kinds included; the staff portal names each
controller through datum-ui's system details.

### Retention

| Record | Kept | Effect |
| --- | --- | --- |
| Activities | 60 days from the entry's time | A Machine's rows go one by one, whether or not it exists. |
| Events | 60 days | An entry's steps open for as long as the entry exists. |
| Audit logs | No delete TTL in the default schema | They rebuild request entries only within the 60-day window. |
| One query | 30 days by default | Rows from 30 to 60 days back need a second query; whether the datum-ui feed hook pages across windows is not known. |
| Installations | Until the customer deletes them; release deletes none | A row also opens steps from its Installation while it exists. |

The diagram shows a release recorded while the Machine exists and its rows found by name after it is gone:

![A Machine's release request and Datum's erase and release results become Activity entries, and the cloud portal finds them by name after the Machine is deleted](diagrams/released-history.svg)

A later Machine with a released one's name shares its name filter; its rows
carry a different UID. Datum keeps no copy of its own.

### Logins removed

Whether "Logins removed" gets its own entry at release is open. Datum always
records `LoginsRemoved`, visible in EventQuery and `kubectl describe`. The entry
exists only if the Machine policy has a `logins-removed` event rule. The fold
does not group it with the release, so either answer leaves the release row
unchanged.

### Restarts and concurrency

- Each Event has one writer under the manager's leader lease. A restarted
  handler derives the same name and UID, and storage drops the copy. If Milo's
  proxy drops the UID, the handler reads the Event by name first, which narrows
  but does not close the window.
- Each reason is written once per key; an Installation ends once and is
  replaced once.
- An Event whose status write failed is written again with the same UID.
- Events come from reconciles that watch the Machine, its Installations and the
  provider records that already wake them. No list or timer is added.
- A project being deleted drops its unwritten Events after the 2-minute hold.

### Implementation decisions

Decided on 2026-12-28:

- **Logins removed at release:** no rule at release; the release row already
  says the server is going. Revisit if customers ask why SSH stopped after a
  server was taken back.
- **A fold on the project Activity page:** ask Milo for an optional
  correlation key on an Activity, set by a rule's expression, and datum-ui to
  fold entries that share one. Until then, only the Machine page folds.
- **History longer than 60 days:** accept 60 days now and ask Milo for longer
  project retention. A Datum copy would be a second record of the same facts.
- **Forged Datum rows:** if project members may create Events, one can write a
  Datum row in their own project. Nothing decides from Activity. Ask Milo to
  record an Event's authenticated creator on its entry, and match on it.
- **The label stamp:** stamp. The alternative, a request sentence without the
  label, breaks the agreed form while the install runs.
- **People's names:** follow datum-ui, which shows a display name when set,
  with the email in the tooltip, though the agreed design says email.
- **Release stopped wording:** use "· Release stopped", with the Machine's
  message in the row's detail.

Left for later: boot and management session rows in the agreed form; datum-ui
knowing "Datum" as a leading actor and this design's verbs; Events for a
Machine that never got a server; derived UIDs for the custody coordinator's existing
Events.

### Acceptance tests

The [acceptance inventory](acceptance-tests.md) covers policy sentences,
admission, Event writes against a real API server, the fold and the portal.
The policy sentences, the records that make no entry, the requests without
bodies, customer words, one Event per fact, the Activity outage and the
release order are implemented, and so are the install and release fold and the
cloud portal's History. The label stamp and the restart fold are not.

## Production readiness review questionnaire

These controls and tests are proposed, not implemented or qualified. Reviewers
must approve this questionnaire before the enhancement becomes implementable.

### Feature enablement and rollback

#### How do operators enable or disable the feature in a live cluster?

Apply the new policies with the Fleet bundle's activity policies, grant the
Metal provider `core.miloapis.com/events.create` and
`core.miloapis.com/events.get` in consumer projects, and deploy the manager and
webhooks that write Events and the label. Removing the event rules stops result
entries; the Events are still recorded.

#### Does enabling the feature change any default behavior?

Sentences change words, and Datum writes new Events in customer projects.
No operation, status or decision changes.

#### Can operators disable the feature after enabling it?

Yes. Revert the policies and stop writing Events. Entries already recorded stay
until their 60 days pass.

#### What happens if operators reenable the feature after rollback?

New entries resume. Results that ended while disabled have no entry; the
Machine page still reads them from status.

#### Are there tests for feature enablement and disablement?

Not yet. Test that a policy without event rules records no result entries and
that status writes go on when Events cannot be written.

### Rollout, upgrade and rollback planning

#### How can a rollout or rollback fail? Can it impact running workloads?

A policy that errors sends entries to the dead-letter queue. A missing Events
permission holds each result's status write for 2 minutes. No running server is
affected.

#### What specific metrics should inform a rollback?

Milo's dead-letter count for Fleet's policies and a rising count of logged
Event write failures (proposed, no metric exists).

#### Have upgrade, rollback, and upgrade-downgrade-upgrade tests passed?

No. Entries carry no version, so old and new sentences sit side by side.

#### Does rollout deprecate or remove any features, APIs, fields, or flags?

It removes the change-reason suffix from customer sentences and the "Fleet"
actor word. No API field is removed.

### Monitoring requirements

#### How can an operator determine whether workloads use the feature?

Query Activity for event-origin entries of kind Machine in consumer projects.

#### How can a consumer tell whether the feature works for its instance?

Each ended install has a result row on the Machine page.

#### What service-level objectives are reasonable?

A result entry within 2 minutes of its status, for every ended operation. No
baseline exists.

#### Which service-level indicators show service health?

Event write success and Activity processing lag (proposed).

#### Which useful metrics are missing?

A count of Event write failures by reason, and of status writes released after
the 2-minute hold (proposed).

### Dependencies

#### Does the feature depend on specific services?

- **Milo Activity:** processes policies, stores entries and Events. An outage
  delays result status writes by up to 2 minutes and loses those entries.
- **Milo audit:** request entries need `RequestResponse` bodies for Metal.
- **datum-ui activity component:** renders and filters rows.

### Scalability

#### Does the feature add API calls?

One Event create per result, and one `MachineImage` read per Installation
create.

#### Does the feature introduce API types?

No. It adds annotations, Events and policy rules.

#### Does the feature add cloud-provider calls?

No.

#### Does the feature increase existing object sizes or counts?

One annotation per Installation, and a handful of Events per Machine lifetime.

#### Does the feature increase latency for operations with existing objectives?

Installation create waits for one image read in admission. A result's status
write can wait up to 2 minutes during an Activity outage.

#### Does the feature significantly increase component resource usage?

No.

#### Can the feature exhaust node resources?

No. Events are bounded by operations, and retries back off.

### Troubleshooting

#### How does the feature react when an API server becomes unavailable?

Event writes fail and requeue; status waits up to 2 minutes, then goes on. A
failed image read stamps the image name.

#### What other failure modes should operators investigate?

- **No result row:** check the manager log for a failed Event write and the
  Event in EventQuery.
- **Bare sentences:** check that Milo records Metal at `RequestResponse`.
- **Duplicate rows:** check that the events proxy keeps the Event UID.

#### How should operators investigate missed service-level objectives?

Compare the Installation's `outcome.result` time with its Event's
`eventTime`, then check Milo's dead-letter queue for the policy.

## Implementation history

- 2026-12-28: Drafted the Machine activity design for datum-cloud/fleet#940.
- 2026-12-29: Implemented the Machine and Installation request sentences, the
  event rules, and the install, replace, erase and release result Events.
- 2026-12-29: The cloud portal's Machine page shows History from the Activity
  feed, folding each install and release into one row.

## Drawbacks

Results depend on a second service: an Activity outage briefly holds status
writes and can lose History rows. The fold needs portal code that knows the
policy's words, and the project Activity page shows two rows per operation
until the platform folds.

## Alternatives

- **Describe status writes with audit rules:** statuses are rewritten as
  controllers observe them, so one result would read many times, and the actor
  would be Datum.
- **Stamp the requester on every request:** a delete cannot be changed in
  admission, so release could never name its requester. The fold takes the
  actor from the audit trail instead.
- **Keep History in Datum's own records:** a second store of the same facts,
  which the agreed design rules out.
- **A request sentence without the label:** breaks the agreed form while an
  install runs.
- **Rely on AlreadyExists for duplicate Events:** Milo's Events API does not
  check names.

## Infrastructure needed

None beyond Milo Activity with `RequestResponse` audit for
`metal.datumapis.com`, and the Events permission in consumer projects.

[activity]: https://github.com/milo-os/activity
[policy-guide]: https://github.com/milo-os/activity/blob/main/docs/guides/activity-policies.md
[data-model]: https://github.com/milo-os/activity/blob/main/docs/architecture/data-model.md
[ui-readme]: https://github.com/datum-cloud/datum-ui/blob/main/packages/datum-ui/src/components/features/activity/README.md
