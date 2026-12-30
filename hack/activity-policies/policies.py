#!/usr/bin/env python3
# SPDX-License-Identifier: AGPL-3.0-only
"""Writes Fleet's ActivityPolicies and their kustomization.

Usage: hack/activity-policies/policies.py <output directory>

The policies share a handful of guards and phrases. Writing them from one
place keeps those identical; the YAML in config/milo/activity/policies is what
ships and what reviewers read. hack/validate-activity-policies.sh fails when
the YAML differs from this script's output. See
docs/development/activity-policies.md.
"""
import json
import os
import sys

R = "audit.responseObject"
Q = "audit.requestObject"

# ---- match conditions ----------------------------------------------------
# The activity processor evaluates every audit event, failed and dry-run ones
# included, and a matched rule always records an activity, so each rule
# repeats these two conditions. Milo's audit policy omits the RequestReceived
# stage, so every write event carries responseStatus and requestURI.
OK = ["audit.responseStatus.code < 300", "!audit.requestURI.contains('dryRun=')"]
MAIN = "!has(audit.objectRef.subresource)"
STATUS = ["has(audit.objectRef.subresource)", "audit.objectRef.subresource == 'status'"]
HUMAN = "!actor.startsWith('system:')"
CREATE = "audit.verb == 'create'"
DELETE = "audit.verb == 'delete'"
WRITE = "audit.verb in ['update', 'patch']"
PATCH = "audit.verb == 'patch'"
# Milo records request and response bodies only at the RequestResponse audit
# level. Rules that read the object require it; a later rule reads only
# objectRef, so the policy still describes the change without bodies.
BODY = f"has({R}.spec)"
NAMED = "has(audit.objectRef.name)"
# netbox-provider authenticates to Milo with a client certificate whose CN is
# this name, and Milo's x509 authenticator takes the username from the CN. The
# authenticated actor identifies its writes; a field manager in the request URI
# names nothing, since any caller can send one.
NETBOX_PROVIDER = "system:netbox-provider@netbox.miloapis.com"
IMPORTER = f"actor == '{NETBOX_PROVIDER}'"
SOURCED = [f"has({R}.metadata)", f"has({R}.metadata.labels)", f"'netbox.miloapis.com/id' in {R}.metadata.labels",
           f"'netbox.miloapis.com/type' in {R}.metadata.labels", f"has({R}.metadata.annotations)",
           f"'netbox.miloapis.com/mapping-revision' in {R}.metadata.annotations"]
DEVICE_UID = [f"has({R}.metadata.labels)", f"'fleet.datumapis.com/device-uid' in {R}.metadata.labels"]


def touches(field):
    """The request itself sets spec.<field>: a merge or apply patch names it,
    or a mutating JSON Patch targets it or a child."""
    return (f"(type({Q}) == map ? has({Q}.spec) && has({Q}.spec.{field})"
            f" : type({Q}) == list && {Q}.exists(op, op.op != 'test' && "
            f"(op.path == '/spec/{field}' || op.path.startsWith('/spec/{field}/'))))")


# ---- summary fragments ---------------------------------------------------
WHO = "{{ link(actor, actorRef) }}"
# Fleet's controllers authenticate as system:<name>@fleet.datumapis.com and
# read as "Datum", in both portals.
WHO_ANY = ("{{ actor.startsWith('system:') && actor.endsWith('@fleet.datumapis.com')"
           " ? 'Datum' : link(actor, actorRef) }}")
NAME = "{{ link(audit.objectRef.name, audit.objectRef) }}"
DELETED = "{{ audit.objectRef.name }}"
REASON_KEY = "fleet.datumapis.com/change-reason"
_ann = f"{Q}.metadata.annotations"
REASON = (f"{{{{ type({Q}) == map && has({Q}.metadata) && has({_ann}) && type({_ann}) == map"
          f" && '{REASON_KEY}' in {_ann} && type({_ann}['{REASON_KEY}']) == string"
          f" ? ': ' + {_ann}['{REASON_KEY}'] : '' }}}}")
L = f"{R}.metadata.labels"
A = f"{R}.metadata.annotations"
SOURCE = (f" ({{{{ {L}['netbox.miloapis.com/type'] }}}} #{{{{ {L}['netbox.miloapis.com/id'] }}}},"
          f" mapping {{{{ {A}['netbox.miloapis.com/mapping-revision'] }}}})")


def device(name, uid=False):
    """Link a Device named in the object's spec; with uid, carry the UID from
    the object's device-uid label so the History tab finds the activity by
    the Device's UID."""
    ref = (f"{{'apiGroup': 'fleet.datumapis.com', 'kind': 'Device',"
           f" 'namespace': audit.objectRef.namespace, 'name': {name}"
           + (f", 'uid': {L}['fleet.datumapis.com/device-uid']" if uid else "") + "}")
    return f"{{{{ link({name}, {ref}) }}}}"


def rule(name, match, summary, comment=None):
    if WRITE in match or PATCH in match or DELETE in match:
        match = [*match, NAMED]
    # A refused request's response is a Status: it has metadata, but no spec
    # and no labels, so a rule that requires either never matches one and
    # needs no status code check.
    if BODY in match or SOURCED[1] in match:
        match = [m for m in match if m != OK[0]]
    # Status is updated or patched; nothing creates or deletes it.
    if CREATE in match or DELETE in match:
        match = [m for m in match if m != MAIN]
    return {"name": name, "match": match, "summary": summary, "comment": comment}


# Inventory records carry spec.displayName, the name staff know them by. It is
# optional on Device and DeviceClaim, and an object stored before the schema
# required it may lack it on the other kinds, so the object name stands in.


def display(body_known=False):
    """The record's display name, linked, or its object name."""
    cond = ([] if body_known else [f"has({R}.spec)"]) + [f"has({R}.spec.displayName)"]
    return (f"{{{{ {' && '.join(cond)} ? link({R}.spec.displayName, audit.objectRef)"
            f" : link(audit.objectRef.name, audit.objectRef) }}}}")


def generated_display(named):
    """The name of a record created with generateName, which only the
    response carries: its display name if it has one."""
    fallback = f"link({R}.metadata.name, {R})"
    if not named:
        return f"{{{{ {fallback} }}}}"
    return f"{{{{ has({R}.spec) && has({R}.spec.displayName) ? link({R}.spec.displayName, {R}) : {fallback} }}}}"


def crud(word, *, create=True, update=True, specific=(), before_create=(), create_summary=None,
         delete_summary=None, update_summary=None, kind=None):
    name = display() if kind else NAME
    # A create with generateName has no objectRef.name; only the response
    # names it, so the create rules that read the name require one.
    rules = list(specific) + [dict(r, match=r["match"] + [NAMED]) for r in before_create]
    if create:
        rules.append(rule("create", [CREATE, MAIN, *OK, NAMED], create_summary or f"{WHO_ANY} added {word} {name}{REASON}"))
        rules.append(rule("create-generated", [CREATE, MAIN, *OK, f"has({R}.metadata)", f"has({R}.metadata.name)"],
                          f"{WHO_ANY} added {word} {generated_display(kind is not None)}{REASON}",
                          "A create with generateName is named only in the response."))
    rules.append(rule("delete", [DELETE, MAIN, *OK], delete_summary or f"{WHO_ANY} deleted {word} {DELETED}"))
    if update:
        rules.append(rule("update", [HUMAN, WRITE, MAIN, *OK],
                          update_summary or f"{WHO} changed {word} {name}{REASON}",
                          "Fleet's own writes, such as finalizers, are not described."))
    return rules


def imported(word, kind):
    name = display()
    created = [IMPORTER, "audit.verb in ['create', 'patch', 'update']", MAIN, NAMED, "audit.responseStatus.code == 201", OK[1]]
    changed = [IMPORTER, WRITE, MAIN, *OK]
    return [
        rule("import-create", [*created, *SOURCED],
             f"netbox-provider imported {word} {name} from NetBox{SOURCE}",
             "netbox-provider writes by server-side apply, so its create is a patch\n"
             "answered 201. Its rules require its authenticated identity, so another\n"
             "caller's write falls through to the rules that name that caller."),
        rule("import-create-without-body", created,
             f"netbox-provider imported {word} {name} from NetBox"),
        rule("import-update", [*changed, *SOURCED, f"has({R}.metadata.generation)", f"{R}.metadata.generation > 1"],
             f"netbox-provider updated {word} {name} from NetBox{SOURCE}",
             "After a create, netbox-provider writes once more to record its digest. The\n"
             "generation is still 1 then, so that write is not described. The API server\n"
             "sets generation on every object."),
        rule("release", [*changed, f"has({R}.metadata)",
                         f"!(has({R}.metadata.labels) && 'netbox.miloapis.com/id' in {R}.metadata.labels)"],
             f"netbox-provider released its fields on {word} {name}",
             "When another writer created the record first, netbox-provider applies an\n"
             "empty configuration to give up its fields, which removes its labels."),
        rule("import-update-without-body", [*changed, f"!has({R}.metadata)"],
             f"netbox-provider updated {word} {NAME} from NetBox"),
    ]


def policy(group, kind, comment, rules):
    return {"group": group, "kind": kind, "comment": comment, "rules": rules}


FLEET, METAL, PROVIDER = "fleet.datumapis.com", "metal.datumapis.com", "provider.metal.datumapis.com"
policies = []

# ---- inventory -------------------------------------------------------------
LIFE = f"{R}.spec.lifecycle"
DEVICE = display(body_known=True)
lifecycle = [
    rule("retire", [HUMAN, PATCH, MAIN, *OK, touches("lifecycle"), BODY, f"{LIFE} == 'Retired'"],
         f"{WHO} retired device {DEVICE}{REASON}"),
    rule("decommission", [HUMAN, PATCH, MAIN, *OK, touches("lifecycle"), BODY, f"{LIFE} == 'Decommissioning'"],
         f"{WHO} started decommissioning device {DEVICE}{REASON}"),
    rule("return-to-service", [HUMAN, PATCH, MAIN, *OK, touches("lifecycle"), BODY, f"{LIFE} == 'Active'"],
         f"{WHO} returned device {DEVICE} to service{REASON}"),
]

LANE = f"{R}.spec.lanes[0]"


def end(side):
    e = f"{LANE}.{side}"
    return f"{{{{ (has({e}.deviceRef) ? {e}.deviceRef.name : 'power feed ' + {e}.powerFeedRef.name) + ' ' + {e}.componentID }}}}"


ENDS = f" between {end('a')} and {end('b')}"
LANES = f" with {{{{ string(size({R}.spec.lanes)) }}}} lanes"
CABLE = display(body_known=True)
cable_reconnect = [
    rule("reconnect-one-lane", [HUMAN, PATCH, MAIN, *OK, touches("lanes"), BODY, f"size({R}.spec.lanes) == 1"],
         f"{WHO} reconnected cable {CABLE}{ENDS}{REASON}",
         "A lane end names a Device or a PowerFeed, and a component on it."),
    rule("reconnect", [HUMAN, PATCH, MAIN, *OK, touches("lanes"), BODY],
         f"{WHO} reconnected cable {CABLE}{LANES}{REASON}"),
]
cable_create = [
    rule("create-one-lane", [CREATE, MAIN, *OK, BODY, f"size({R}.spec.lanes) == 1"],
         f"{WHO_ANY} added cable {CABLE}{ENDS}{REASON}"),
    rule("create-lanes", [CREATE, MAIN, *OK, BODY], f"{WHO_ANY} added cable {CABLE}{LANES}{REASON}"),
]

inventory = [
    ("Device", "device", "A Device is any physical item with identity: server, switch, PDU or patch panel.", lifecycle, ()),
    ("DeviceClaim", "planned slot", "A DeviceClaim is a planned slot: a rack position before hardware arrives.", (), ()),
    ("Site", "site", "A Site is a group of facilities.", (), ()),
    ("Facility", "facility", "A Facility is a building or data-centre hall.", (), ()),
    ("Rack", "rack", "A Rack holds devices in a facility.", (), ()),
    ("PowerPanel", "power panel", "A PowerPanel is the electrical panel power feeds come from.", (), ()),
    ("PowerFeed", "power feed", "A PowerFeed is one circuit that powers devices in a rack.", (), ()),
    ("Manufacturer", "manufacturer", "Manufacturers and device types are the hardware models.", (), ()),
    ("DeviceType", "device type", "Manufacturers and device types are the hardware models.", (), ()),
    ("Cable", "cable", "A Cable joins device components; a change to its lanes is a reconnection.", cable_reconnect, cable_create),
]
for kind, word, comment, specific, before_create in inventory:
    policies.append(policy(FLEET, kind, comment + "\nnetbox-provider's rules come first; every later rule is a person's or Fleet's.",
                           imported(word, kind) + crud(word, specific=specific, before_create=before_create, kind=kind,
                                                       # Every Cable create with a body has lanes, so an earlier rule takes it.
                                                       create_summary=f"{WHO_ANY} added cable {NAME}{REASON}" if kind == "Cable" else None)))

# ---- sale settings ---------------------------------------------------------
# Planned capacity has no Device yet, so it is named by its slot.
SERVER = f"{{{{ has({R}.spec.deviceRef) ? {R}.spec.deviceRef.name : 'in slot ' + {R}.spec.deviceClaimRef.name }}}}"
POOL_KEY = "fleet.datumapis.com/capacity-pool"
IN_POOL = [f"has({L})", f"'{POOL_KEY}' in {L}"]
ALLOC = f"{R}.spec.allocationPolicy"
cap_specific = [
    rule("put-up-for-sale-in-pool", [HUMAN, PATCH, MAIN, *OK, touches("allocationPolicy"), BODY, f"{ALLOC} == 'Enabled'", *IN_POOL],
         f"{WHO} put server {SERVER} up for sale in pool {{{{ {L}['{POOL_KEY}'] }}}}{REASON}"),
    rule("put-up-for-sale", [HUMAN, PATCH, MAIN, *OK, touches("allocationPolicy"), BODY, f"{ALLOC} == 'Enabled'"],
         f"{WHO} put server {SERVER} up for sale{REASON}"),
    rule("take-off-sale", [HUMAN, PATCH, MAIN, *OK, touches("allocationPolicy"), BODY, f"{ALLOC} == 'Disabled'"],
         f"{WHO} took server {SERVER} off sale{REASON}"),
    rule("location", [HUMAN, PATCH, MAIN, *OK, touches("locationRef"), BODY],
         f"{WHO} set the location of server {SERVER} to {{{{ has({R}.spec.locationRef) ? {R}.spec.locationRef.name : 'none' }}}}{REASON}"),
    rule("reserve", [HUMAN, PATCH, MAIN, *OK, touches("reservedFor"), BODY, f"has({R}.spec.reservedFor)"],
         f"{WHO} reserved server {SERVER} for project {{{{ {R}.spec.reservedFor.name }}}}{REASON}"),
    rule("end-reservation", [HUMAN, PATCH, MAIN, *OK, touches("reservedFor"), BODY],
         f"{WHO} ended the reservation of server {SERVER}{REASON}"),
    rule("update-with-body", [HUMAN, WRITE, MAIN, *OK, BODY],
         f"{WHO} changed the sale settings of server {SERVER}{REASON}"),
]
policies.append(policy(METAL, "MachineCapacity",
    "A MachineCapacity is a server's sale settings. Staff say \"put up for sale\" and\n"
    "\"take off sale\", never \"enable allocation\". A capacity is named from its\n"
    "slot, the DeviceClaim, so sentences name the server from spec.deviceRef, or\n"
    "the slot from spec.deviceClaimRef while the capacity is planned.",
    crud("sale settings", specific=cap_specific,
         before_create=[rule("create-with-body", [CREATE, MAIN, *OK, BODY],
                             f"{WHO_ANY} created the sale settings of server {SERVER},"
                             f" {{{{ {ALLOC} == 'Enabled' ? 'for sale' : 'off sale' }}}}{REASON}")],
         create_summary=f"{WHO_ANY} created sale settings {NAME}",
         delete_summary=f"{WHO_ANY} deleted sale settings {DELETED}",
         update_summary=f"{WHO} changed sale settings {NAME}")))

# ---- allocation ------------------------------------------------------------
policies.append(policy(METAL, "MachineAllocation",
    "A MachineAllocation binds one Machine to one server. Fleet creates and deletes it;\n"
    "its status is rewritten as Fleet observes the server and is not described.",
    crud("allocation", before_create=[
        rule("allocate", [CREATE, MAIN, *OK, BODY, *DEVICE_UID],
             f"{WHO_ANY} allocated server {device(f'{R}.spec.deviceRef.name', uid=True)}"
             f" to machine {{{{ {R}.spec.machineRef.name }}}} in project {{{{ {R}.spec.consumerRef.name }}}}",
             "The Device link carries the UID from the device-uid label.")],
        create_summary=f"{WHO_ANY} created allocation {NAME}")))

# ---- operations ------------------------------------------------------------
OP_SERVER = device(f"{R}.spec.deviceRef.name", uid=True)
PLAIN_SERVER = f"{{{{ {R}.spec.deviceRef.name }}}}"
FAILURE = (f"{{{{ has({R}.status.message) ? ': ' + {R}.status.message"
           f" : has({R}.status.reason) ? ': ' + {R}.status.reason : '' }}}}")
ACTION = f"{R}.spec.action"
POWER_VERB = (f"{{'On': 'power on', 'ForceOff': 'force off', 'ForceRestart': 'force-restart',"
              f" 'GracefulRestart': 'gracefully restart', 'PowerCycle': 'power-cycle'}}[{ACTION}]")
POWER_DONE = (f"{{'On': 'powered on', 'ForceOff': 'forced off', 'ForceRestart': 'force-restarted',"
              f" 'GracefulRestart': 'gracefully restarted', 'PowerCycle': 'power-cycled'}}[{ACTION}]")
POWER_RUN = (f"{{'On': 'power-on', 'ForceOff': 'force-off', 'ForceRestart': 'force restart',"
             f" 'GracefulRestart': 'graceful restart', 'PowerCycle': 'power cycle'}}[{ACTION}]")
POWER_NOUN = (f"{{'On': 'Power-on', 'ForceOff': 'Force-off', 'ForceRestart': 'Force restart',"
              f" 'GracefulRestart': 'Graceful restart', 'PowerCycle': 'Power cycle'}}[{ACTION}]")
STAFF = f"has({R}.spec.authority.serviceRequest)"
STAFF_REASON = f": {{{{ {R}.spec.authority.serviceRequest.reason }}}}"
FOR_ALLOCATION = f" for allocation {{{{ {R}.spec.authority.allocationRef.name }}}}"
# Allocation installs record the label of the image Fleet admitted on the
# operation; a staff install, or one created before Fleet recorded it, names
# its image.
OP_IMAGE_LABEL = "fleet.datumapis.com/image-display-name"
_op_ann = f"{R}.metadata.annotations"
OP_LABEL = (f"(has({R}.metadata) && has({_op_ann}) && '{OP_IMAGE_LABEL}' in {_op_ann} && {_op_ann}['{OP_IMAGE_LABEL}'] != ''"
            f" ? {_op_ann}['{OP_IMAGE_LABEL}'] : {R}.spec.image.name)")
PROFILE_WORDS = "{'Observe': 'an observe-only', 'Power': 'a power-control', 'Boot': 'a boot-control'}"
PROFILE = (f"{{{{ has({R}.spec.profile) && {R}.spec.profile in {PROFILE_WORDS}"
           f" ? {PROFILE_WORDS}[{R}.spec.profile] : 'a' }}}}")


def article(label):
    """"a" or "an" before the label."""
    return f"({label}.matches('^[AEIOUaeiou]') ? 'an ' : 'a ')"


# Each result reads "<actor> <done>" when the operation succeeded, and
# "<actor> started <run> · <noun> <how it ended>" otherwise. {s} is the server.
# noun is a word, or a CEL expression in a tuple.
ops = [
    ("DevicePowerOperation", "power operation",
     "A DevicePowerOperation sends one power command to a server's BMC. Staff create it\n"
     "with a reason; Fleet creates it from a Machine's power intent.",
     f"asked to {{{{ link({POWER_VERB}, {R}) }}}} server {OP_SERVER}",
     f"{{{{ {POWER_DONE} }}}} {{s}}", f"a {{{{ link({POWER_RUN}, {R}) }}}} of {{s}}", (POWER_NOUN,), False),
    ("DeviceWipe", "wipe", "A DeviceWipe erases a released server's disks, or a free server's, under its\ncleaning policy.",
     f"asked to {{{{ link('wipe', {R}) }}}} server {OP_SERVER} under cleaning policy {{{{ {R}.spec.policy.name }}}}",
     "wiped {s}", f"a {{{{ link('wipe', {R}) }}}} of {{s}}", "Wipe", True),
    ("DeviceInstallation", "install run", "A DeviceInstallation is the install run behind a customer's OS install.",
     f"asked for {{{{ link('an install run', {R}) }}}} on server {OP_SERVER} with image {{{{ {R}.spec.image.name }}}}",
     f"installed {{{{ link({OP_LABEL}, {R}) }}}} on {{s}}",
     f"{{{{ {article(OP_LABEL)} + link({OP_LABEL}, {R}) }}}} install on {{s}}", "Install", True),
    ("DeviceCommissioning", "qualification run",
     "A DeviceCommissioning qualifies a server under an approved plan. Staff say\n\"qualify\"; the API says \"commission\".",
     f"asked to {{{{ link('qualify', {R}) }}}} server {OP_SERVER} under plan {{{{ {R}.spec.plan.name }}}}",
     "qualified {s} · Passed", f"a {{{{ link('qualification', {R}) }}}} of {{s}}", "Qualification", True),
    ("DeviceDiskWipe", "disk wipe",
     "A DeviceDiskWipe clears the signatures of named disks on a free server.",
     f"asked to {{{{ link('wipe disks', {R}) }}}} on server {OP_SERVER}",
     "wiped disks on {s}", f"a {{{{ link('disk wipe', {R}) }}}} of {{s}}", "Disk wipe", True),
    ("DeviceBMCReset", "BMC reset",
     "A DeviceBMCReset restarts a server's management controller and leaves the\nserver running.",
     f"asked to {{{{ link('reset the BMC', {R}) }}}} of server {OP_SERVER}",
     "reset the BMC of {s}", f"a {{{{ link('BMC reset', {R}) }}}} of {{s}}", "BMC reset", True),
    ("DeviceReleaseRecovery", "release recovery",
     "A DeviceReleaseRecovery asks Fleet to wipe and release a server whose release\nstopped, or that nothing releases. Staff create it with a reason; the release\ncontroller writes its status.",
     f"asked to {{{{ link('recover', {R}) }}}} server {OP_SERVER}",
     "recovered {s}", f"a {{{{ link('recovery', {R}) }}}} of {{s}}", "Recovery", False),
    ("DeviceWipeRequest", "wipe request",
     "A DeviceWipeRequest asks Fleet to give a free server a verified wipe. Staff\ncreate it with a reason; the release controller writes its status.",
     f"asked to {{{{ link('wipe', {R}) }}}} free server {OP_SERVER}",
     f"completed a {{{{ link('wipe request', {R}) }}}} for {{s}}", f"a {{{{ link('wipe request', {R}) }}}} for {{s}}", "Wipe request", False),
]
# What shows that an operation was let in. One that Failed without it was
# refused, and nothing ran. Custody writes admission just before it admits and
# admittedAt after, and custody.MayHaveRun reads either one as admitted.
ADMITTED = [f"{R}.status.admittedAt", f"{R}.status.admission"]
ACCEPTED = [f"{R}.status.acceptance"]
# The custody coordinator decides an outcome once, in the write that ends the
# operation. An operation that ended before it recorded outcomes has only its
# phase. Any outcome without a result of Succeeded is not a success, and one
# without a known result reads as unknown.
OUTCOME = f"has({R}.status.outcome)"
RESULT = f"{R}.status.outcome.result"
OUTCOME_SUCCEEDED = f"has({RESULT}) && {RESULT} == 'Succeeded'"
RESULT_WORDS = [("Failed", "failed"), ("Refused", "refused"), ("Interrupted", "interrupted"), ("Unknown", "result unknown"),
                ("Stopped", "stopped"), ("Cancelled", "cancelled")]
FINAL = [f"has({R}.status)", f"has({R}.status.phase)"]


def ended_as(noun, words):
    """The suffix "<noun> <words>" as CEL."""
    return f"'{noun} {words}'" if isinstance(noun, str) else f"{noun[0]} + ' {words}'"


def suffix(noun, marks, outcome):
    """How an operation that did not succeed ended: from its outcome, else
    from its phase and whether it was let in."""
    admitted = " || ".join(f"has({mark})" for mark in marks)
    by_phase = (f"{R}.status.phase == 'Cancelled' ? {ended_as(noun, 'cancelled')}"
                f" : {admitted} ? {ended_as(noun, 'failed')} : {ended_as(noun, 'refused')}")
    if not outcome:
        return f"{{{{ {by_phase} }}}}{FAILURE}"
    # A missing or unexpected result reads as Unknown.
    known = "[" + ", ".join(f"'{r}'" for r, _ in RESULT_WORDS) + "]"
    key = f"[has({RESULT}) && {RESULT} in {known} ? {RESULT} : 'Unknown']"
    if isinstance(noun, str):
        by_result = "{" + ", ".join(f"'{r}': '{noun} {w}'" for r, w in RESULT_WORDS) + "}" + key
    else:
        by_result = f"{noun[0]} + {{" + ", ".join(f"'{r}': ' {w}'" for r, w in RESULT_WORDS) + "}" + key
    # An outcome says why through its cause, which a cancellation carries too
    # but does not need: the requester stopped it.
    cause = f"{R}.status.outcome.cause"
    because = (f"has({cause}) && has({cause}.message) && {cause}.message != ''"
               f" && !(has({RESULT}) && {RESULT} == 'Cancelled') ? ': ' + {cause}.message : ''")
    detail = (f"{{{{ {OUTCOME} ? ({because}) : has({R}.status.message) ? ': ' + {R}.status.message"
              f" : has({R}.status.reason) ? ': ' + {R}.status.reason : '' }}}}")
    return f"{{{{ {OUTCOME} ? {by_result} : {by_phase} }}}}{detail}"


def result_rules(done, run, noun, marks, outcome, writer):
    """The rules for how an operation ended. Success needs a Succeeded outcome,
    or for an operation without one, the Succeeded phase."""
    if outcome:
        succeeded = [f"({OUTCOME} ? {OUTCOME_SUCCEEDED} : has({R}.status.phase) && {R}.status.phase == 'Succeeded')"]
        ended = [f"({OUTCOME} ? !({OUTCOME_SUCCEEDED})"
                 f" : has({R}.status.phase) && {R}.status.phase in ['Failed', 'Cancelled'])"]
        base = [*STATUS, WRITE, *OK, BODY, f"has({R}.status)"]
        how = ("The custody coordinator decides an outcome once, in the write that ends the\n"
               "operation. Only an outcome of Succeeded, or the Succeeded phase of an\n"
               "operation that ended before outcomes were recorded, reads as success.")
    else:
        succeeded = [f"{R}.status.phase == 'Succeeded'"]
        ended = [f"{R}.status.phase in ['Failed', 'Cancelled']"]
        base = [*STATUS, WRITE, *OK, BODY, *FINAL]
        how = f"The {writer} writes status once per phase; only the final phase\nis described."
    end = (" · " + suffix(noun, marks, outcome))
    return [
        rule("succeeded", [*base, *DEVICE_UID, *succeeded], f"{WHO_ANY} {done.replace('{s}', OP_SERVER)}", how),
        rule("ended", [*base, *DEVICE_UID, *ended], f"{WHO_ANY} started {run.replace('{s}', OP_SERVER)}{end}",
             "Fleet records when it lets an operation in. One that failed without that\n"
             "record was refused, and nothing ran."),
        rule("succeeded-without-device-uid", [*base, *succeeded], f"{WHO_ANY} {done.replace('{s}', PLAIN_SERVER)}",
             "The coordinator fails an operation without the device-uid label, so these\n"
             "name the server without a link."),
        rule("ended-without-device-uid", [*base, *ended], f"{WHO_ANY} started {run.replace('{s}', PLAIN_SERVER)}{end}"),
    ]


for kind, word, comment, request, done, run, noun, outcome in ops:
    article_word = "an" if word[0] in "aeiou" else "a"
    # Staff alone request a recovery, and the release controller writes its
    # status.
    staff_only = kind in ("DeviceReleaseRecovery", "DeviceWipeRequest")
    writer = "release controller" if staff_only else "custody coordinator"
    marks = ACCEPTED if staff_only else ADMITTED
    rules = [
        rule("request-by-staff", [CREATE, MAIN, *OK, BODY, *DEVICE_UID, STAFF], f"{WHO_ANY} {request}{STAFF_REASON}",
             "The Device link carries the UID from the device-uid label. The coordinator\n"
             "fails an operation without one; the without-device-uid rules describe that\n"
             "result."),
        *([] if staff_only else [rule("request-for-allocation", [CREATE, MAIN, *OK, BODY, *DEVICE_UID], f"{WHO_ANY} {request}{FOR_ALLOCATION}")]),
        rule("request", [CREATE, MAIN, *OK],
             f"{WHO_ANY} requested {article_word} {word}{{{{ has(audit.objectRef.name) ? ' ' + link(audit.objectRef.name, audit.objectRef) : '' }}}}",
             "A staff request uses generateName, so without bodies it has no name."),
        rule("delete", [DELETE, MAIN, *OK], f"{WHO_ANY} deleted {word} {DELETED}"),
        *result_rules(done, run, noun, marks, outcome, writer),
    ]
    policies.append(policy(FLEET, kind, comment + "\nAn operation's spec is immutable, so only its request and result are described.", rules))

# A management session is opened only for an allocation, by the Metal
# provider. Its one spec change is the creator's stop request.
SESSION = f"{PROFILE} {{{{ link('BMC session', {R}) }}}}"
FLEET_ACTOR = "actor.startsWith('system:') && actor.endsWith('@fleet.datumapis.com')"
session_rules = [
    rule("open", [CREATE, MAIN, *OK, BODY, *DEVICE_UID],
         f"{WHO_ANY} opened {SESSION} on server {OP_SERVER}{FOR_ALLOCATION}",
         "The Device link carries the UID from the device-uid label. The coordinator\n"
         "fails an operation without one; the without-device-uid rules describe that\n"
         "result."),
    rule("request", [CREATE, MAIN, *OK],
         f"{WHO_ANY} requested a management session{{{{ has(audit.objectRef.name) ? ' ' + link(audit.objectRef.name, audit.objectRef) : '' }}}}"),
    rule("stop", [WRITE, MAIN, *OK, BODY, touches("stopRequested"), f"{R}.spec.stopRequested == true", f"!({FLEET_ACTOR})"],
         f"{WHO} asked to end management session {NAME}",
         "Only the creator may set the stop request, once. Fleet's own writes,\nsuch as finalizers, are not described."),
    rule("delete", [DELETE, MAIN, *OK], f"{WHO_ANY} deleted management session {DELETED}"),
    *result_rules(f"ended {SESSION} on {{s}}", f"{SESSION} on {{s}}", "BMC session", ADMITTED, False, "custody coordinator"),
]
policies.append(policy(FLEET, "DeviceManagementSession",
    "A DeviceManagementSession lets a customer reach their server's BMC through Fleet\n"
    "for a bounded time. The Metal provider opens it for an allocation and may ask\n"
    "to end it; its spec is otherwise immutable.", session_rules))

policies.append(policy(FLEET, "DeviceCommissioningPlan", "A qualification plan says what qualifying a server runs.",
    crud("qualification plan", create_summary=f"{WHO_ANY} proposed qualification plan {NAME}{REASON}")))
policies.append(policy(FLEET, "DeviceCommissioningPlanApproval", "An approval lets a qualification plan run. It is immutable.",
    crud("qualification plan approval", update=False,
         before_create=[rule("approve", [CREATE, MAIN, *OK, BODY],
                             f"{WHO_ANY} approved qualification plan {{{{ {R}.spec.planRef.name }}}}")],
         delete_summary=f"{WHO_ANY} withdrew qualification plan approval {DELETED}")))
# ---- notes -------------------------------------------------------------------
# A note links the record it is about, with that record's UID, so the History
# tab finds it by UID. The sentence never carries the note's text: deleting a
# note, say one holding a secret, must remove the text, and activity is kept.
T = f"{R}.spec.targetRef"
TARGET_WORDS = ("{'Device': 'device', 'DeviceClaim': 'planned slot', 'Site': 'site', 'Facility': 'facility',"
                " 'Rack': 'rack', 'PowerPanel': 'power panel', 'PowerFeed': 'power feed', 'Cable': 'cable',"
                " 'Manufacturer': 'manufacturer', 'DeviceType': 'device type', 'MachineCapacity': 'sale settings'}")
NOTE_NOUNS = "{'Note': 'a note', 'WipeRecord': 'a wipe record', 'Ticket': 'a ticket'}"
NOTE_TARGET = (f"{{{{ {T}.kind in {TARGET_WORDS} ? {TARGET_WORDS}[{T}.kind] : {T}.kind }}}}"
               f" {{{{ link({T}.name, {{'apiGroup': {T}.apiGroup, 'kind': {T}.kind,"
               f" 'namespace': audit.objectRef.namespace, 'name': {T}.name, 'uid': {T}.uid}}) }}}}")
NOTE_WORDS = "{'Note': 'note', 'WipeRecord': 'wipe record', 'Ticket': 'ticket'}"
NOTE_NOUN = f"{{{{ link({R}.spec.type in {NOTE_NOUNS} ? {NOTE_NOUNS}[{R}.spec.type] : 'a note', {R}) }}}}"
NOTE_AUDIT = "deletes.assetnotes.fleet.datumapis.com/"
TARGET_KEYS = ["target-api-group", "target-kind", "target-name", "target-uid"]
AN = {k: f"audit.annotations['{NOTE_AUDIT}{k}']" for k in TARGET_KEYS + ["note-type"]}
DELETED_WORD = (f"{{{{ '{NOTE_AUDIT}note-type' in audit.annotations && {AN['note-type']} in {NOTE_WORDS}"
                f" ? {NOTE_WORDS}[{AN['note-type']}] : 'note' }}}}")
DELETED_TARGET = (f"{{{{ {AN['target-kind']} in {TARGET_WORDS} ? {TARGET_WORDS}[{AN['target-kind']}] : {AN['target-kind']} }}}}"
                  f" {{{{ link({AN['target-name']}, {{'apiGroup': {AN['target-api-group']}, 'kind': {AN['target-kind']},"
                  f" 'namespace': audit.objectRef.namespace, 'name': {AN['target-name']}, 'uid': {AN['target-uid']}}}) }}}}")
policies.append(policy(FLEET, "AssetNote",
    "An AssetNote is a note a person or tool writes about one physical record. It is\n"
    "immutable, so only its creation and deletion are described.",
    crud("note", update=False,
         specific=[rule("add", [CREATE, MAIN, *OK, BODY, f"has({T})"], f"{WHO_ANY} added {NOTE_NOUN} to {NOTE_TARGET}",
                        "Staff create notes with generateName, so this rule does not need a name.\n"
                        "The target link carries the record's UID."),
                   rule("delete-from-target", [DELETE, MAIN, *OK, "has(audit.annotations)", *[f"'{NOTE_AUDIT}{k}' in audit.annotations" for k in TARGET_KEYS]],
                        f"{WHO_ANY} deleted {DELETED_WORD} {DELETED} from {DELETED_TARGET}",
                        "The API server answers a delete with a Status that names only the note. The\n"
                        "note delete webhook copies the note's type and record into the delete's audit\n"
                        "annotations, which are recorded at every audit level, so the sentence names\n"
                        "the record and its UID and a deleted note stays on that record's History.")])))
policies.append(policy(FLEET, "DeviceCustody",
    "DeviceCustody records who holds a server and has the server's name. The custody\n"
    "coordinator rewrites it for every operation, which the operation kinds already\n"
    "describe, so only people's changes and its creation and deletion appear here.",
    crud("custody record", create_summary=f"{WHO_ANY} created the custody record of server {NAME}",
         delete_summary=f"{WHO_ANY} deleted the custody record of server {DELETED}",
         update_summary=f"{WHO} changed the custody record of server {NAME}{REASON}")))
policies.append(policy(FLEET, "CleaningPolicy", "A CleaningPolicy says how a released server is wiped.", crud("cleaning policy")))

# ---- offerings and grants --------------------------------------------------
AUDIENCE = (f"{{{{ has({R}.spec.audience.projectRef) ? 'project ' + {R}.spec.audience.projectRef.name"
            f" : 'every entitled project' }}}}")
OFFER = f"{{{{ {R}.spec.machineOfferingRef.name }}}}"
GRANT = f"(access grant {NAME})"
policies.append(policy(PROVIDER, "MachineOffering", "An offering is a product staff sell from a pool of servers.", crud("offering")))
policies.append(policy(PROVIDER, "MachineOfferingAssignment",
    "A MachineOfferingAssignment is an access grant: the right to buy an offering.",
    crud("access grant",
         specific=[
             rule("suspend", [HUMAN, PATCH, MAIN, *OK, touches("state"), BODY, f"{R}.spec.state == 'Suspended'"],
                  f"{WHO} suspended the access of {AUDIENCE} to offering {OFFER} {GRANT}{REASON}"),
             rule("resume", [HUMAN, PATCH, MAIN, *OK, touches("state"), BODY, f"{R}.spec.state == 'Active'"],
                  f"{WHO} resumed the access of {AUDIENCE} to offering {OFFER} {GRANT}{REASON}"),
         ],
         before_create=[rule("grant", [CREATE, MAIN, *OK, BODY],
                             f"{WHO_ANY} gave {AUDIENCE} access to offering {OFFER}{REASON}")],
         delete_summary=f"{WHO_ANY} revoked access grant {DELETED}")))
policies.append(policy(METAL, "MachineProfile", "A hardware profile is hardware a customer can ask for.", crud("hardware profile")))
policies.append(policy(METAL, "MachineClass",
    "A machine class is the customer's view of an offering, published into each project.", crud("machine class")))

# ---- consumer kinds --------------------------------------------------------
# Customer sentences use customer words only: no kind nouns, Installation
# names, locations or change reasons. Datum's controllers, and any other
# system identity, read as "Datum", and their own writes stay undescribed.
WHO_DATUM = "{{ actor.startsWith('system:') ? 'Datum' : link(actor, actorRef) }}"
# Admission copies the image's label into this annotation, so a request
# sentence names "Debian 12" while the install runs. An Installation made
# before it names its image.
IMAGE_LABEL = "metal.datumapis.com/image-display-name"
LABEL = (f"(has({R}.metadata) && has({R}.metadata.annotations) && '{IMAGE_LABEL}' in {R}.metadata.annotations"
         f" ? {R}.metadata.annotations['{IMAGE_LABEL}'] : {R}.spec.imageRef.name)")


# The schema requires both references, and the guards keep a summary from
# erroring on a response that lacks them.
INSTALL_BODY = [BODY, f"has({R}.spec.imageRef)", f"has({R}.spec.machineRef)"]
# The label links the Installation with its UID, so a row finds its result.
A_LABEL = f"{{{{ {article(LABEL)} + link({LABEL}, {R}) }}}}"
ON_MACHINE_LINK = (f" on {{{{ link({R}.spec.machineRef.name, {{'apiGroup': '{METAL}', 'kind': 'Machine',"
                   f" 'namespace': audit.objectRef.namespace, 'name': {R}.spec.machineRef.name}}) }}}}")
policies.append(policy(METAL, "Machine",
    "A Machine is the customer's handle on one server, in the customer's project, so\n"
    "these sentences use customer words only, and any system identity reads as\n"
    "\"Datum\". Its event rules describe the result Events Datum records on the\n"
    "Machine; the portal folds each with its request into one row.",
    [
        rule("restart", [HUMAN, PATCH, MAIN, *OK, touches("restartRequest"), BODY, f"has({R}.spec.restartRequest)"],
             f"{WHO} started a restart of {NAME}"),
        rule("power", [HUMAN, PATCH, MAIN, *OK, touches("powerState"), BODY, f"has({R}.spec.powerState)"],
             f"{WHO} set the power of {NAME} to {{{{ {R}.spec.powerState }}}}"),
        rule("create", [CREATE, MAIN, *OK, NAMED], f"{WHO_DATUM} requested {NAME}"),
        rule("create-generated", [CREATE, MAIN, *OK, f"has({R}.metadata)", f"has({R}.metadata.name)"],
             f"{WHO_DATUM} requested {{{{ link({R}.metadata.name, {R}) }}}}",
             "A create with generateName is named only in the response."),
        rule("release", [DELETE, MAIN, *OK], f"{WHO_DATUM} started a release of {NAME}"),
        rule("update", [HUMAN, WRITE, MAIN, *OK], f"{WHO} changed {NAME}",
             "Datum's own writes, such as finalizers, are not described."),
    ]))
policies.append(policy(METAL, "Installation",
    "An Installation is a customer's OS install on a Machine. Its sentences use\n"
    "customer words only, and any system identity reads as \"Datum\". Its results\n"
    "are Events on the Machine.",
    [
        rule("install", [CREATE, MAIN, *OK, *INSTALL_BODY, f"has({R}.spec.expectedPredecessor)", f"{R}.spec.expectedPredecessor.type == 'None'"],
             f"{WHO_DATUM} started {A_LABEL} install{ON_MACHINE_LINK}",
             "An install with no predecessor reads \"install\", any other \"reinstall\"."),
        rule("reinstall", [CREATE, MAIN, *OK, *INSTALL_BODY], f"{WHO_DATUM} started {A_LABEL} reinstall{ON_MACHINE_LINK}"),
        rule("create", [CREATE, MAIN, *OK, NAMED], f"{WHO_DATUM} started an install"),
        rule("delete-with-body", [DELETE, MAIN, *OK, *INSTALL_BODY], f"{WHO_DATUM} deleted the record of {A_LABEL} install{ON_MACHINE_LINK}"),
        rule("delete", [DELETE, MAIN, *OK], f"{WHO_DATUM} deleted the record of an install"),
        rule("update-with-body", [HUMAN, WRITE, MAIN, *OK, *INSTALL_BODY], f"{WHO} changed {A_LABEL} install{ON_MACHINE_LINK}",
             "Datum's own writes, such as finalizers, are not described."),
        rule("update", [HUMAN, WRITE, MAIN, *OK], f"{WHO} changed an install"),
    ]))

# ---- result events ---------------------------------------------------------
# Datum records each result as an Event on the Machine in the customer's
# project, reported by metal.datumapis.com/platform. Only that reporter and
# a known reason make an entry. Every annotation is read behind a check,
# because a summary that errors sends the Event to the dead-letter queue.
PLATFORM = "metal.datumapis.com/platform"
EV = "event.metadata.annotations"


def annotated(key):
    return f"(has(event.metadata) && has({EV}) && '{key}' in {EV})"


REQUESTER, REQUESTER_UID = "metal.datumapis.com/requester", "metal.datumapis.com/requester-uid"
# A person links as a User by UID; a Milo service account reads as its name;
# an install nobody asked for reads as Datum.
EV_REQUESTER = (f"{{{{ {annotated(REQUESTER)} ? ({annotated(REQUESTER_UID)}"
                f" && !{EV}['{REQUESTER}'].endsWith('.identity.miloapis.com')"
                f" ? link({EV}['{REQUESTER}'], {{'apiGroup': 'iam.miloapis.com', 'kind': 'User', 'name': {EV}['{REQUESTER_UID}']}})"
                f" : {EV}['{REQUESTER}']) : 'Datum' }}}}")
EV_LABEL = f"({annotated(IMAGE_LABEL)} ? {EV}['{IMAGE_LABEL}'] : 'OS')"
# The label links the Installation, which keys the row's fold.
EV_LABEL_LINK = f"(has(event.related) ? link({EV_LABEL}, event.related) : {EV_LABEL})"
EV_REINSTALL = f"({annotated('metal.datumapis.com/reinstall')} && {EV}['metal.datumapis.com/reinstall'] == 'true')"
EV_MACHINE = "{{ link(event.regarding.name, event.regarding) }}"
EV_INSTALLED = f"{EV_REQUESTER} {{{{ {EV_REINSTALL} ? 'reinstalled' : 'installed' }}}} {{{{ {EV_LABEL_LINK} }}}} on {EV_MACHINE}"
EV_STARTED = (f"{EV_REQUESTER} started {{{{ {article(EV_LABEL)} + {EV_LABEL_LINK} }}}}"
              f" {{{{ {EV_REINSTALL} ? 'reinstall' : 'install' }}}} on {EV_MACHINE}")


def event_rule(name, reason, summary, comment=None):
    return {"name": name, "match": [f"actor == '{PLATFORM}'", f"event.reason == '{reason}'"], "summary": summary, "comment": comment}


machine_events = [
    event_rule("install-succeeded", "InstallSucceeded", EV_INSTALLED,
               "Install results name the requester from the Installation's creator."),
    event_rule("install-replaced", "InstallReplaced", f"{EV_INSTALLED} · Replaced"),
    *[event_rule(f"install-{suffix}", f"Install{reason}", f"{EV_STARTED} · Install {words}")
      for suffix, reason, words in (("failed", "Failed", "failed"), ("not-accepted", "NotAccepted", "not accepted"),
                                    ("not-confirmed", "NotConfirmed", "not confirmed"), ("interrupted", "Interrupted", "interrupted"),
                                    ("cancelled", "Cancelled", "cancelled"))],
    event_rule("power-reapplied", "PowerReapplied",
               f"Datum set the power of {EV_MACHINE} back to {{{{ {annotated('metal.datumapis.com/power')}"
               f" ? {EV}['metal.datumapis.com/power'] : 'its setting' }}}}"),
    event_rule("disks-erased", "DisksErased", f"Datum erased the disks of {EV_MACHINE}",
               "Recorded only once custody accepted the wipe's evidence."),
    event_rule("released", "Released", f"Datum released {EV_MACHINE}"),
]
next(p for p in policies if p["kind"] == "Machine")["events"] = machine_events

# A customer opens a BMC session, often with generateName, so the response
# names it. Fleet writes its status as the session runs; only its start and
# its end are described.
BMC_SESSION = f"{{{{ link({R}.metadata.name, {R}) }}}}"
ON_MACHINE = f" on machine {{{{ {R}.spec.machineRef.name }}}}"
SESSION_STATUS = [*STATUS, WRITE, *OK, BODY, f"has({R}.status)", f"has({R}.status.phase)"]
policies.append(policy(METAL, "MachineManagementSession",
    "A MachineManagementSession is a customer's short-lived BMC session on a Machine.\n"
    "Its spec is immutable. It records no keys, BMC addresses or Redfish bodies.",
    crud("BMC session",
         specific=[
             rule("open", [CREATE, MAIN, *OK, BODY, f"has({R}.metadata)", f"has({R}.spec.profile)", f"has({R}.spec.machineRef)"],
                  f"{WHO_ANY} opened {PROFILE} BMC session {BMC_SESSION}{ON_MACHINE}"),
             rule("ready", [*SESSION_STATUS, f"{R}.status.phase == 'Ready'", f"has({R}.status.expiresAt)"],
                  f"BMC session {NAME}{ON_MACHINE} is ready until {{{{ {R}.status.expiresAt }}}}",
                  "Fleet writes status as the session runs. It is Ready once and Ended once."),
             rule("ended", [*SESSION_STATUS, f"{R}.status.phase == 'Ended'", f"has({R}.status.result)"],
                  f"BMC session {NAME}{ON_MACHINE}"
                  f" {{{{ {{'Succeeded': 'ended', 'Failed': 'failed', 'Cancelled': 'was cancelled'}}[{R}.status.result.outcome] }}}}"
                  f"{{{{ has({R}.status.result.reason) ? ': ' + {R}.status.result.reason : '' }}}}"),
         ])))


# ---- write -----------------------------------------------------------------
WIDTH = 88


def operator_split(text):
    """Split CEL text before each " && ", " ? ", " : " and " in " outside string
    literals. Joining the parts with single spaces gives the text back."""
    parts, start, quoted, i = [], 0, False, 0
    while i < len(text):
        if text[i] == "'":
            quoted = not quoted
        elif not quoted:
            for op in (" && ", " ? ", " : ", " in "):
                if text.startswith(op, i):
                    parts.append(text[start:i])
                    start = i + 1
                    break
        i += 1
    parts.append(text[start:])
    return parts


def space_split(text):
    """Split CEL text at spaces outside string literals."""
    parts, word, quoted = [], "", False
    for c in text:
        if c == "'":
            quoted = not quoted
        if c == " " and not quoted:
            parts.append(word)
            word = ""
        else:
            word += c
    parts.append(word)
    return parts


def wrap(text, width):
    """Fold text at single spaces, preferring spaces outside {{ }} blocks. A
    YAML folded scalar turns each line break back into one space, so the
    value is unchanged."""
    assert "  " not in text and not text.startswith(" ") and "\n" not in text, text
    words, word, depth, i = [], "", 0, 0
    while i < len(text):
        two = text[i:i + 2]
        if two in ("{{", "}}"):
            depth += 1 if two == "{{" else -1
            word += two
            i += 2
            continue
        if text[i] == " " and depth == 0:
            words.append(word)
            word = ""
        else:
            word += text[i]
        i += 1
    words.append(word)
    pieces = []
    for w in words:
        # A template block too long for a line breaks before its operators,
        # and only then at other spaces.
        pieces.extend([w] if len(w) <= width else
                      [q for part in operator_split(w) for q in ([part] if len(part) <= width else space_split(part))])
    return fill(pieces, width)


def fill(pieces, width):
    lines, line = [], ""
    for w in pieces:
        if line and len(line) + 1 + len(w) > width:
            lines.append(line)
            line = w
        else:
            line = f"{line} {w}" if line else w
    lines.append(line)
    return lines


def scalar(key, value, indent):
    pad = " " * indent
    if isinstance(value, list):
        text = " && ".join(value)
        if indent + len(key) + 4 + len(text) <= WIDTH:
            return f"{pad}{key}: {json.dumps(text)}\n"
        # One condition per line. Each line starts with && or the first
        # condition, never with a space, so folding keeps the value.
        lines = []
        for i, cond in enumerate(value):
            text = ("&& " if i else "") + cond
            if len(text) <= WIDTH - indent - 2:
                lines.append(text)
            else:
                lines.extend(fill(operator_split(text), WIDTH - indent - 2))
        return f"{pad}{key}: >-\n" + "".join(f"{pad}  {line}\n" for line in lines)
    if indent + len(key) + 4 + len(value) <= WIDTH:
        return f"{pad}{key}: {json.dumps(value)}\n"
    return f"{pad}{key}: >-\n" + "".join(f"{pad}  {line}\n" for line in wrap(value, WIDTH - indent - 2))


KUSTOMIZATION = """\
# SPDX-License-Identifier: AGPL-3.0-only
#
# Written by hack/activity-policies/policies.py; do not edit by hand.
#
# ActivityPolicies for Fleet's records, so each change reads as a sentence with
# who made it and why. They are applied to the Milo control plane, where the
# activity.miloapis.com API is served, separately from config/milo: that API
# comes from the activity-system aggregated apiserver, which config/milo must
# not wait for. See docs/development/activity-policies.md.
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization

# The owner the activity processor reads to route a failing policy's alerts.
# This repository's code owner is sre.
labels:
  - pairs:
      meta.datumapis.com/service: fleet
      meta.datumapis.com/team: sre

resources:
"""

HEADER = """\
# SPDX-License-Identifier: AGPL-3.0-only
#
# Written by hack/activity-policies/policies.py; do not edit by hand.
#
{comment}
#
# Rules are tried in order and the first match wins. The activity processor
# sees failed and dry-run requests too, so every rule requires no dryRun, and a
# code below 300 unless it reads the object. Milo records request and response
# bodies only at the RequestResponse audit level: a rule that reads the object
# requires has(audit.responseObject.spec), which a refused request's Status
# lacks, and a later rule describes the same change from its name alone.
#
# A reason is read from the change-reason annotation in the request, so a
# later write cannot inherit an old one; a JSON Patch request is a list, hence
# its type check. Fleet's controllers authenticate as
# system:<name>@fleet.datumapis.com and read as "Datum".
#
# Some summaries run past 400 characters. The reason suffix alone is lengthy,
# because this CEL has no variables or optional fields to shorten it. Device
# links carry the Device's UID so the History tab can find them, and map
# lookups turn an action or phase into words.
"""


def render(p):
    comment = "\n".join("# " + line for line in p["comment"].strip().split("\n"))
    out = HEADER.format(comment=comment)
    out += "apiVersion: activity.miloapis.com/v1alpha1\nkind: ActivityPolicy\nmetadata:\n"
    out += f"  name: {p['group']}-{p['kind'].lower()}\n"
    out += f"spec:\n  resource:\n    apiGroup: {p['group']}\n    kind: {p['kind']}\n  auditRules:\n"
    for i, r in enumerate(p["rules"]):
        if i:
            out += "\n"
        if r["comment"]:
            out += "".join(f"    # {line}\n" for line in r["comment"].split("\n"))
        out += f"    - name: {r['name']}\n"
        out += scalar("match", r["match"], 6)
        out += scalar("summary", r["summary"], 6)
    if p.get("events"):
        out += "  eventRules:\n"
        for i, r in enumerate(p["events"]):
            if i:
                out += "\n"
            if r["comment"]:
                out += "".join(f"    # {line}\n" for line in r["comment"].split("\n"))
            out += f"    - name: {r['name']}\n"
            out += scalar("match", r["match"], 6)
            out += scalar("summary", r["summary"], 6)
    return out


def main(out, expected=None):
    """Write the policies to out; with expected, also write every rule's
    match and summary as JSON, for checking that the YAML folds back to it."""
    os.makedirs(out, exist_ok=True)
    files, values = [], {}
    for p in policies:
        name = f"{p['kind'].lower()}-policy.yaml"
        files.append(name)
        with open(os.path.join(out, name), "w") as f:
            f.write(render(p))
        values[f"{p['group']}-{p['kind'].lower()}"] = [
            {"name": r["name"], "match": " && ".join(r["match"]), "summary": r["summary"]} for r in p["rules"] + p.get("events", [])]
    with open(os.path.join(out, "kustomization.yaml"), "w") as f:
        f.write(KUSTOMIZATION + "".join(f"  - {name}\n" for name in files))
    if expected:
        with open(expected, "w") as f:
            json.dump(values, f, indent=1)


if __name__ == "__main__":
    if len(sys.argv) not in (2, 3):
        sys.exit(__doc__)
    main(*sys.argv[1:])
