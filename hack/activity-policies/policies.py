#!/usr/bin/env python3
# SPDX-License-Identifier: AGPL-3.0-only
"""Writes Fleet's ActivityPolicies and their kustomization.

Usage: hack/activity-policies/policies.py <output directory>

The policies repeat long CEL guards in every rule: only 2xx, non-dry-run writes
count, and every field is checked for presence and type before it is read,
because an audit rule that errors sends the event to the processor's
dead-letter queue. Writing them from one place keeps those guards identical.
The YAML in config/milo/activity/policies is what ships and what reviewers
read; hack/validate-activity-policies.sh fails when it differs from this
script's output. See docs/development/activity-policies.md.
"""
import json
import os
import sys

R = "audit.responseObject"
Q = "audit.requestObject"

# ---- match guards -------------------------------------------------------
OK = ("has(audit.responseStatus.code) && audit.responseStatus.code >= 200 && audit.responseStatus.code < 300"
      " && !(has(audit.requestURI) && audit.requestURI.contains('dryRun='))")
MAIN = "!has(audit.objectRef.subresource)"
STATUS = "has(audit.objectRef.subresource) && audit.objectRef.subresource == 'status'"
IMPORTER = "has(audit.requestURI) && audit.requestURI.matches('[?&]fieldManager=netbox-provider(&|$)')"
NOT_IMPORTER = "!(" + IMPORTER + ")"
HUMAN = "!actor.startsWith('system:')"
CREATE = "audit.verb == 'create'"
DELETE = "audit.verb == 'delete'"
WRITE = "audit.verb in ['update', 'patch']"
PATCH = "audit.verb == 'patch'"
# The importer's second write after a create only records the applied digest
# annotation; a CRD with a status subresource keeps generation 1 for it.
CONFIRM = (f"has({R}.metadata) && has({R}.metadata.generation) && {R}.metadata.generation == 1"
           " && audit.responseStatus.code == 200")


def has_r(*path):
    """has() chain on the response object, guarding each level is a map."""
    parts, cur = [], R
    for p in path:
        parts.append(f"has({cur}.{p})")
        cur = f"{cur}.{p}"
    return " && ".join(parts)


def touches(*path):
    """The request body itself sets this field: a merge or apply patch names
    it, or a JSON Patch operation's path starts with it."""
    m, cur = [f"type({Q}) == map"], Q
    for i, p in enumerate(path):
        m.append(f"has({cur}.{p})")
        cur = f"{cur}.{p}"
        if i < len(path) - 1:
            m.append(f"type({cur}) == map")
    pointer = "/" + "/".join(path)
    lst = (f"type({Q}) == list && {Q}.exists(op, type(op) == map && has(op.path) && type(op.path) == string"
           f" && (op.path == '{pointer}' || op.path.startsWith('{pointer}/')))")
    return "((" + " && ".join(m) + ") || (" + lst + "))"


# ---- summary fragments ---------------------------------------------------
ACTOR = ("{{ actor.startsWith('system:') ? (actor.endsWith('@fleet.datumapis.com') ? 'Fleet'"
         " : actor.endsWith('@netbox.miloapis.com') ? 'netbox-provider' : 'System') : link(actor, actorRef) }}")

NAME = (f"({has_r('spec')} && type({R}.spec) == map && has({R}.spec.displayName) && type({R}.spec.displayName) == string"
        f" && {R}.spec.displayName != '' ? {R}.spec.displayName"
        f" : {has_r('metadata', 'name')} ? {R}.metadata.name"
        " : has(audit.objectRef.name) ? audit.objectRef.name : 'a new record')")
OBJNAME = ("(has(audit.objectRef.name) ? audit.objectRef.name"
           f" : {has_r('metadata', 'name')} ? {R}.metadata.name : 'a new record')")
REF = f"({has_r('metadata', 'name')} ? {R} : audit.objectRef)"
HAS_NAME = f"(has(audit.objectRef.name) || {has_r('metadata', 'name')})"
NS = "(has(audit.objectRef.namespace) ? audit.objectRef.namespace : '')"


def link(text, ref=REF):
    return f"link({text}, {ref})"


REASON_KEY = "fleet.datumapis.com/change-reason"
REASON_POINTER = "/metadata/annotations/fleet.datumapis.com~1change-reason"
_ann = f"{Q}.metadata.annotations"
_map_reason = (f"type({Q}) == map && has({Q}.metadata) && type({Q}.metadata) == map"
               f" && has({_ann}) && type({_ann}) == map && '{REASON_KEY}' in {_ann}"
               f" && type({_ann}['{REASON_KEY}']) == string && {_ann}['{REASON_KEY}'] != ''")
_op = (f"type(op) == map && has(op.path) && op.path == '{REASON_POINTER}' && has(op.value)"
       " && type(op.value) == string && op.value != ''")
_list_reason = f"type({Q}) == list && {Q}.exists(op, {_op})"
# The reason travels in the request that makes the change, never read back
# from the stored object, so a later write cannot inherit an old reason.
REASON = ("{{ (" + _map_reason + ") ? ': ' + " + f"{_ann}['{REASON_KEY}']"
          + " : (" + _list_reason + ") ? ': ' + " + f"{Q}.filter(op, {_op})[0].value" + " : '' }}")

L = f"{R}.metadata.labels"
A = f"{R}.metadata.annotations"
SOURCE = ("{{ (" + f"{has_r('metadata', 'labels')} && 'netbox.miloapis.com/type' in {L} && 'netbox.miloapis.com/id' in {L}"
          + ") ? ' (' + " + f"{L}['netbox.miloapis.com/type'] + ' #' + {L}['netbox.miloapis.com/id']"
          + f" + (({has_r('metadata', 'annotations')} && 'netbox.miloapis.com/mapping-revision' in {A})"
          + f" ? ', mapping ' + {A}['netbox.miloapis.com/mapping-revision'] : '') + ')' : '' }}}}")


def device_link(name_expr, uid_label=None, uid_annotation=None):
    base = f"{{'apiGroup': 'fleet.datumapis.com', 'kind': 'Device', 'namespace': {NS}, 'name': {name_expr}}}"
    for src, key in ((L, uid_label), (A, uid_annotation)):
        if key:
            holder = "labels" if src == L else "annotations"
            cond = f"{has_r('metadata', holder)} && '{key}' in {src}"
            with_uid = (f"{{'apiGroup': 'fleet.datumapis.com', 'kind': 'Device', 'namespace': {NS},"
                        f" 'name': {name_expr}, 'uid': {src}['{key}']}}")
            return f"link({name_expr}, ({cond}) ? {with_uid} : {base})"
    return f"link({name_expr}, {base})"


def rule(name, match, summary):
    return {"name": name, "match": " && ".join(match) if isinstance(match, list) else match, "summary": summary}


def generic(word, *, create=True, update=True, human_updates_only=True, delete=True, importer=False,
            create_summary=None, update_summary=None, delete_summary=None, specific=()):
    rules = []
    if importer:
        rules.append(rule("import-create", [IMPORTER, "audit.verb in ['create', 'patch']", MAIN, OK,
                                            "audit.responseStatus.code == 201"],
                          f"netbox-provider imported {word} {{{{ {link(NAME)} }}}} from NetBox{SOURCE}"))
        rules.append(rule("import-update", [IMPORTER, WRITE, MAIN, OK, f"!({CONFIRM})"],
                          f"netbox-provider updated {word} {{{{ {link(NAME)} }}}} from NetBox{SOURCE}"))
    gate = [NOT_IMPORTER] if importer else []
    if create:
        rules.append(rule("create", gate + [CREATE, MAIN, OK],
                          create_summary or f"{ACTOR} added {word} {{{{ {link(NAME)} }}}}{REASON}"))
    if delete:
        rules.append(rule("delete", [DELETE, MAIN, OK],
                          delete_summary or f"{ACTOR} deleted {word} {{{{ {OBJNAME} }}}}"))
    rules.extend(specific)
    if update:
        m = gate + ([HUMAN] if human_updates_only else []) + [WRITE, MAIN, OK]
        rules.append(rule("update", m, update_summary or f"{ACTOR} changed {word} {{{{ {link(NAME)} }}}}{REASON}"))
    return rules


def policy(group, kind, comment, audit_rules):
    return {"group": group, "kind": kind, "comment": comment, "rules": audit_rules}


FLEET, METAL, PROVIDER = "fleet.datumapis.com", "metal.datumapis.com", "provider.metal.datumapis.com"
policies = []

# ---- inventory (importable) ----------------------------------------------
LIFECYCLE = f"{R}.spec.lifecycle"
device_lifecycle = rule(
    "lifecycle", [NOT_IMPORTER, PATCH, MAIN, OK, touches("spec", "lifecycle"), has_r("spec", "lifecycle")],
    f"{ACTOR} {{{{ {LIFECYCLE} == 'Retired' ? 'retired device ' + {link(NAME)}"
    f" : {LIFECYCLE} == 'Decommissioning' ? 'started decommissioning device ' + {link(NAME)}"
    f" : {LIFECYCLE} == 'Active' ? 'returned device ' + {link(NAME)} + ' to service'"
    f" : 'set the lifecycle of device ' + {link(NAME)} + ' to ' + string({LIFECYCLE}) }}}}{REASON}")

inventory = [
    ("Device", "device", "A Device is any physical item with identity: server, switch, PDU or patch panel.", [device_lifecycle]),
    ("DeviceClaim", "planned slot", "A DeviceClaim is a planned slot: a rack position before hardware arrives.", []),
    ("Site", "site", "A Site is a group of facilities.", []),
    ("Facility", "facility", "A Facility is a building or data-centre hall.", []),
    ("Rack", "rack", "A Rack holds devices in a facility.", []),
    ("PowerPanel", "power panel", "A PowerPanel is the electrical panel power feeds come from.", []),
    ("PowerFeed", "power feed", "A PowerFeed is one circuit that powers devices in a rack.", []),
    ("Manufacturer", "manufacturer", "Manufacturers and device types are the hardware models.", []),
    ("DeviceType", "device type", "Manufacturers and device types are the hardware models.", []),
]

# Cable: name both ends of a single-lane cable, count a trunk's lanes.
def end(e):
    dev = f"{e}.deviceRef.name"
    return (f"(has({e}.deviceRef) && has({e}.deviceRef.name) ? {device_link(dev)} + ' ' + {e}.componentID"
            f" : has({e}.powerFeedRef) && has({e}.powerFeedRef.name) ? 'power feed ' + {e}.powerFeedRef.name + ' ' + {e}.componentID"
            f" : {e}.componentID)")

LANES = f"{R}.spec.lanes"
CABLE_ENDS = ("{{ (" + f"{has_r('spec', 'lanes')} && type({LANES}) == list && size({LANES}) == 1"
              f" && has({LANES}[0].a) && has({LANES}[0].a.componentID) && has({LANES}[0].b) && has({LANES}[0].b.componentID)"
              + ") ? ' between ' + " + end(f"{LANES}[0].a") + " + ' and ' + " + end(f"{LANES}[0].b")
              + f" : ({has_r('spec', 'lanes')} && type({LANES}) == list && size({LANES}) > 1)"
              + f" ? ' with ' + string(size({LANES})) + ' lanes' : '' }}}}")
cable_specific = [rule("reroute", [NOT_IMPORTER, PATCH, MAIN, OK, touches("spec", "lanes")],
                       f"{ACTOR} reconnected cable {{{{ {link(NAME)} }}}}{CABLE_ENDS}{REASON}")]
inventory.append(("Cable", "cable", "A Cable joins device components; a change to its lanes is a reconnection.", cable_specific))

for kind, word, comment, specific in inventory:
    rules = generic(word, importer=True, specific=specific)
    if kind == "Cable":
        rules = generic(word, importer=True, specific=specific,
                        create_summary=f"{ACTOR} added cable {{{{ {link(NAME)} }}}}{CABLE_ENDS}{REASON}")
    policies.append(policy(FLEET, kind, comment, rules))

# ---- sale record ---------------------------------------------------------
CAP_DEV_NAME = f"({has_r('spec', 'deviceRef', 'name')} ? {R}.spec.deviceRef.name : {OBJNAME})"
CAP_DEV = device_link(CAP_DEV_NAME, uid_annotation="fleet.datumapis.com/registration-device-uid")
POOL = ("{{ (" + f"{has_r('metadata', 'labels')} && 'fleet.datumapis.com/capacity-pool' in {L}"
        + ") ? ' in pool ' + " + f"{L}['fleet.datumapis.com/capacity-pool'] : '' }}}}")
ALLOC = f"{R}.spec.allocationPolicy"
cap_specific = [
    rule("put-up-for-sale", [PATCH, MAIN, OK, touches("spec", "allocationPolicy"), has_r("spec", "allocationPolicy"), f"{ALLOC} == 'Enabled'"],
         f"{ACTOR} put server {{{{ {CAP_DEV} }}}} up for sale{POOL}{REASON}"),
    rule("take-off-sale", [PATCH, MAIN, OK, touches("spec", "allocationPolicy"), has_r("spec", "allocationPolicy"), f"{ALLOC} == 'Disabled'"],
         f"{ACTOR} took server {{{{ {CAP_DEV} }}}} off sale{REASON}"),
    rule("location", [PATCH, MAIN, OK, touches("spec", "locationRef")],
         f"{ACTOR} set the location of server {{{{ {CAP_DEV} }}}} to {{{{ {has_r('spec', 'locationRef', 'name')} ? {R}.spec.locationRef.name : 'none' }}}}{REASON}"),
    rule("reservation", [PATCH, MAIN, OK, touches("spec", "reservedFor")],
         f"{ACTOR} {{{{ {has_r('spec', 'reservedFor', 'name')} ? 'reserved server ' + {CAP_DEV} + ' for project ' + {R}.spec.reservedFor.name"
         f" : 'ended the reservation of server ' + {CAP_DEV} }}}}{REASON}"),
]
policies.append(policy(METAL, "MachineCapacity",
    "A MachineCapacity is a server's sale settings. Staff say \"put up for sale\" and\n# \"take off sale\", never \"enable allocation\".",
    generic("sale settings", specific=cap_specific,
            create_summary=f"{ACTOR} created the sale settings of server {{{{ {CAP_DEV} }}}}{{{{ {has_r('spec', 'allocationPolicy')} && {ALLOC} == 'Enabled' ? ', for sale' : ', off sale' }}}}{REASON}",
            delete_summary=f"{ACTOR} deleted the sale settings of server {{{{ {OBJNAME} }}}}",
            update_summary=f"{ACTOR} changed the sale settings of server {{{{ {CAP_DEV} }}}}{REASON}")))

# ---- allocation ----------------------------------------------------------
AL_DEV_NAME = f"({has_r('spec', 'deviceRef', 'name')} ? {R}.spec.deviceRef.name : 'a server')"
AL_DEV = device_link(AL_DEV_NAME, uid_label="fleet.datumapis.com/device-uid")
policies.append(policy(METAL, "MachineAllocation",
    "A MachineAllocation binds one Machine to one server. Fleet creates and deletes it;\n# status writes are not described here.",
    generic("allocation", update=True,
            create_summary=(f"{ACTOR} {{{{ {has_r('spec', 'machineRef', 'name')} && {has_r('spec', 'consumerRef', 'name')}"
                            f" ? 'allocated server ' + {AL_DEV} + ' to machine ' + {R}.spec.machineRef.name + ' in project ' + {R}.spec.consumerRef.name"
                            f" : 'created allocation ' + {link(NAME)} }}}}"),
            update_summary=f"{ACTOR} changed allocation {{{{ {link(NAME)} }}}}{REASON}")))

# ---- operations ----------------------------------------------------------
OP_DEV_NAME = f"({has_r('spec', 'deviceRef', 'name')} ? {R}.spec.deviceRef.name : 'a server')"
OP_DEV = device_link(OP_DEV_NAME, uid_label="fleet.datumapis.com/device-uid")
OP_REASON = ("{{ " + f"{has_r('spec', 'authority', 'serviceRequest', 'reason')}"
             f" ? ': ' + {R}.spec.authority.serviceRequest.reason"
             f" : {has_r('spec', 'authority', 'allocationRef', 'name')} ? ' for allocation ' + {R}.spec.authority.allocationRef.name : ''" + " }}")
PHASE = f"{R}.status.phase"
ENDED = f"{has_r('status', 'phase')} && {PHASE} in ['Succeeded', 'Failed', 'Cancelled']"
OUTCOME = ("{{ " + f"{PHASE} == 'Succeeded' ? 'succeeded' : {PHASE} == 'Cancelled' ? 'was cancelled' : 'failed'" + " }}"
           "{{ " + f"{PHASE} != 'Succeeded' && {has_r('status', 'message')} && {R}.status.message != '' ? ': ' + {R}.status.message"
           f" : {PHASE} != 'Succeeded' && {has_r('status', 'reason')} && {R}.status.reason != '' ? ': ' + {R}.status.reason : ''" + " }}")

ACTION = f"{R}.spec.action"
POWER_VERB = (f"({ACTION} == 'On' ? 'power on' : {ACTION} == 'ForceOff' ? 'force off' : {ACTION} == 'ForceRestart' ? 'force-restart'"
              f" : {ACTION} == 'PowerCycle' ? 'power-cycle' : 'send ' + {ACTION} + ' to')")
POWER_NOUN = (f"({ACTION} == 'On' ? 'Power on' : {ACTION} == 'ForceOff' ? 'Force off' : {ACTION} == 'ForceRestart' ? 'Force restart'"
              f" : {ACTION} == 'PowerCycle' ? 'Power cycle' : {ACTION})")

ops = [
    ("DevicePowerOperation", "power operation",
     "A DevicePowerOperation sends one power command to a server's BMC. Staff create it\n# with a reason; Fleet creates it from a Machine's power intent.",
     [rule("request", [CREATE, MAIN, OK, has_r("spec", "action")],
           f"{ACTOR} asked to {{{{ {link(POWER_VERB)} }}}} server {{{{ {OP_DEV} }}}}{OP_REASON}"),
      rule("result", [STATUS, WRITE, OK, ENDED, has_r("spec", "action")],
           f"{{{{ {link(POWER_NOUN)} }}}} of server {{{{ {OP_DEV} }}}} {OUTCOME}")]),
    ("DeviceWipe", "wipe",
     "A DeviceWipe erases a released server's disks under its cleaning policy.",
     [rule("request", [CREATE, MAIN, OK, has_r("spec", "deviceRef")],
           f"{ACTOR} started {{{{ {link(chr(39) + 'wiping' + chr(39))} }}}} server {{{{ {OP_DEV} }}}}"
           f"{{{{ {has_r('spec', 'policy', 'name')} ? ' under cleaning policy ' + {R}.spec.policy.name : '' }}}}{OP_REASON}"),
      rule("result", [STATUS, WRITE, OK, ENDED, has_r("spec", "deviceRef")],
           f"{{{{ {link(chr(39) + 'Wipe' + chr(39))} }}}} of server {{{{ {OP_DEV} }}}} {OUTCOME}")]),
    ("DeviceInstallation", "install run",
     "A DeviceInstallation is the install run behind a customer's OS install.",
     [rule("request", [CREATE, MAIN, OK, has_r("spec", "deviceRef")],
           f"{ACTOR} started {{{{ {link(chr(39) + 'an install run' + chr(39))} }}}} on server {{{{ {OP_DEV} }}}}"
           f"{{{{ {has_r('spec', 'image', 'name')} ? ' with image ' + {R}.spec.image.name : '' }}}}{OP_REASON}"),
      rule("result", [STATUS, WRITE, OK, ENDED, has_r("spec", "deviceRef")],
           f"{{{{ {link(chr(39) + 'Install run' + chr(39))} }}}} on server {{{{ {OP_DEV} }}}} {OUTCOME}")]),
    ("DeviceCommissioning", "qualification run",
     "A DeviceCommissioning qualifies a server under an approved plan. Staff say\n# \"qualify\"; the API says \"commission\".",
     [rule("request", [CREATE, MAIN, OK, has_r("spec", "deviceRef")],
           f"{ACTOR} started {{{{ {link(chr(39) + 'qualifying' + chr(39))} }}}} server {{{{ {OP_DEV} }}}}"
           f"{{{{ {has_r('spec', 'plan', 'name')} ? ' under plan ' + {R}.spec.plan.name : '' }}}}{OP_REASON}"),
      rule("result", [STATUS, WRITE, OK, ENDED, has_r("spec", "deviceRef")],
           f"{{{{ {link(chr(39) + 'Qualification' + chr(39))} }}}} of server {{{{ {OP_DEV} }}}} {OUTCOME}")]),
]
for kind, word, comment, specific in ops:
    # Operations are immutable after create: only requests and results.
    rules = [specific[0], rule("request-fallback", [CREATE, MAIN, OK],
                                     f"{ACTOR} requested {'an' if word[0] in 'aeiou' else 'a'} {word}"
                                     f"{{{{ {HAS_NAME} ? ' ' + {link(NAME)} : '' }}}}"),
             rule("delete", [DELETE, MAIN, OK], f"{ACTOR} deleted {word} {{{{ {OBJNAME} }}}}"), specific[1]]
    policies.append(policy(FLEET, kind, comment + "\n# Status is written once per phase by the custody coordinator; only the\n# final phase is described.", rules))

policies.append(policy(FLEET, "DeviceCommissioningPlan", "A qualification plan says what qualifying a server runs.",
    generic("qualification plan", create_summary=f"{ACTOR} proposed qualification plan {{{{ {link(NAME)} }}}}{REASON}")))
policies.append(policy(FLEET, "DeviceCommissioningPlanApproval", "An approval lets a qualification plan run. It is immutable.",
    generic("qualification plan approval", update=False,
            create_summary=f"{ACTOR} approved qualification plan {{{{ {has_r('spec', 'planRef', 'name')} ? {R}.spec.planRef.name : {link(NAME)} }}}}",
            delete_summary=f"{ACTOR} withdrew qualification plan approval {{{{ {OBJNAME} }}}}")))
policies.append(policy(FLEET, "DeviceCustody",
    "DeviceCustody records who holds a server. The coordinator rewrites it for every\n# operation, which the operation kinds already describe, so only people's\n# changes and the record's creation and deletion appear here.",
    generic("custody record", create_summary=f"{ACTOR} created the custody record of server {{{{ {link(NAME)} }}}}",
            delete_summary=f"{ACTOR} deleted the custody record of server {{{{ {OBJNAME} }}}}",
            update_summary=f"{ACTOR} changed the custody record of server {{{{ {link(NAME)} }}}}{REASON}")))
policies.append(policy(FLEET, "CleaningPolicy", "A CleaningPolicy says how a released server is wiped.", generic("cleaning policy")))

# ---- offerings and grants ----------------------------------------------
AUD = (f"({has_r('spec', 'audience', 'projectRef', 'name')} ? 'project ' + {R}.spec.audience.projectRef.name"
       f" : 'every entitled project')")
OFFER = f"({has_r('spec', 'machineOfferingRef', 'name')} ? {R}.spec.machineOfferingRef.name : 'an offering')"
STATE = f"{R}.spec.state"
policies.append(policy(PROVIDER, "MachineOffering", "An offering is a product staff sell from a pool of servers.", generic("offering")))
policies.append(policy(PROVIDER, "MachineOfferingAssignment",
    "A MachineOfferingAssignment is an access grant: the right to buy an offering.",
    generic("access grant",
            create_summary=f"{ACTOR} gave {{{{ {AUD} }}}} access to offering {{{{ {OFFER} }}}}{REASON}",
            delete_summary=f"{ACTOR} revoked access grant {{{{ {OBJNAME} }}}}",
            specific=[rule("state", [PATCH, MAIN, OK, touches("spec", "state"), has_r("spec", "state")],
                           f"{ACTOR} {{{{ {STATE} == 'Suspended' ? 'suspended' : 'resumed' }}}} the access of {{{{ {AUD} }}}}"
                           f" to offering {{{{ {OFFER} }}}} ({{{{ {link(chr(39) + 'access grant ' + chr(39) + ' + ' + NAME)} }}}}){REASON}")])))
policies.append(policy(METAL, "MachineProfile", "A hardware profile is hardware a customer can ask for.", generic("hardware profile")))
policies.append(policy(METAL, "MachineClass",
    "A machine class is the customer's view of an offering, published into each project.",
    generic("machine class")))

# ---- consumer kinds ------------------------------------------------------
POWER = f"{R}.spec.powerState"
policies.append(policy(METAL, "Machine",
    "A Machine is the customer's handle on one server, in the customer's project, so\n# these sentences use customer words only.",
    generic("machine",
            create_summary=(f"{ACTOR} created machine {{{{ {link(NAME)} }}}}"
                            f"{{{{ {has_r('spec', 'locationRef', 'name')} ? ' in ' + {R}.spec.locationRef.name : '' }}}}{REASON}"),
            specific=[rule("power", [PATCH, MAIN, OK, touches("spec", "powerState"), has_r("spec", "powerState")],
                           f"{ACTOR} turned machine {{{{ {link(NAME)} }}}} {{{{ {POWER} == 'Off' ? 'off' : 'on' }}}}{REASON}")])))
policies.append(policy(METAL, "Installation", "An Installation is a customer's OS install on a Machine.",
    generic("OS install",
            create_summary=(f"{ACTOR} asked to install {{{{ {has_r('spec', 'imageRef', 'name')} ? 'image ' + {R}.spec.imageRef.name : 'an image' }}}}"
                            f" on machine {{{{ {has_r('spec', 'machineRef', 'name')} ? {R}.spec.machineRef.name : 'unknown' }}}}"
                            f" ({{{{ {link(chr(39) + 'OS install ' + chr(39) + ' + ' + NAME)} }}}})"))))


# ---- write ---------------------------------------------------------------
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


def main(out):
    os.makedirs(out, exist_ok=True)
    files = []
    for p in policies:
        name = f"{p['kind'].lower()}-policy.yaml"
        files.append(name)
        with open(os.path.join(out, name), "w") as f:
            f.write("# SPDX-License-Identifier: AGPL-3.0-only\n#\n")
            f.write("# Written by hack/activity-policies/policies.py; do not edit by hand.\n#\n")
            f.write("# " + p["comment"].strip() + "\n")
            f.write("apiVersion: activity.miloapis.com/v1alpha1\nkind: ActivityPolicy\nmetadata:\n")
            f.write(f"  name: {p['group']}-{p['kind'].lower()}\n")
            f.write(f"spec:\n  resource:\n    apiGroup: {p['group']}\n    kind: {p['kind']}\n  auditRules:\n")
            for r in p["rules"]:
                f.write(f"    - name: {r['name']}\n      match: {json.dumps(r['match'])}\n")
                f.write(f"      summary: {json.dumps(r['summary'])}\n")
    with open(os.path.join(out, "kustomization.yaml"), "w") as f:
        f.write(KUSTOMIZATION + "".join(f"  - {name}\n" for name in files))


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit(__doc__)
    main(sys.argv[1])
