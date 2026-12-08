#!/usr/bin/env python3
# SPDX-License-Identifier: AGPL-3.0-only
"""Prints test/activity-policies/coverage.test.yaml.

Usage: hack/activity-policies/coverage_tests.py > test/activity-policies/coverage.test.yaml

Every case states its expected sentence as a literal string; nothing here reads
the policies. hack/validate-activity-policies.sh fails when the committed file
differs from this script's output. The hand-written journeys.test.yaml beside
it holds the sentences the proposal promises.
"""
import json

ALICE = "alice@example.com"
REASON = "Synthetic change for the test"
NS = "default"

GROUP_OF = {}
PLURAL = {
    "Device": "devices", "DeviceClaim": "deviceclaims", "Site": "sites", "Facility": "facilities", "Rack": "racks",
    "PowerPanel": "powerpanels", "PowerFeed": "powerfeeds", "Manufacturer": "manufacturers", "DeviceType": "devicetypes",
    "Cable": "cables", "MachineCapacity": "machinecapacities", "MachineAllocation": "machineallocations",
    "DevicePowerOperation": "devicepoweroperations", "DeviceWipe": "devicewipes", "DeviceInstallation": "deviceinstallations",
    "DeviceCommissioning": "devicecommissionings", "DeviceCommissioningPlan": "devicecommissioningplans",
    "DeviceCommissioningPlanApproval": "devicecommissioningplanapprovals", "DeviceCustody": "devicecustodies",
    "CleaningPolicy": "cleaningpolicies", "MachineOffering": "machineofferings",
    "MachineOfferingAssignment": "machineofferingassignments", "MachineProfile": "machineprofiles",
    "MachineClass": "machineclasses", "Machine": "machines", "Installation": "installations",
}
FLEET, METAL, PROVIDER = "fleet.datumapis.com", "metal.datumapis.com", "provider.metal.datumapis.com"
for k in ["Device", "DeviceClaim", "Site", "Facility", "Rack", "PowerPanel", "PowerFeed", "Manufacturer", "DeviceType", "Cable",
          "DevicePowerOperation", "DeviceWipe", "DeviceInstallation", "DeviceCommissioning", "DeviceCommissioningPlan",
          "DeviceCommissioningPlanApproval", "DeviceCustody", "CleaningPolicy"]:
    GROUP_OF[k] = FLEET
for k in ["MachineCapacity", "MachineAllocation", "MachineProfile", "MachineClass", "Machine", "Installation"]:
    GROUP_OF[k] = METAL
for k in ["MachineOffering", "MachineOfferingAssignment"]:
    GROUP_OF[k] = PROVIDER
CLUSTER = {"MachineOffering", "MachineOfferingAssignment", "MachineProfile", "MachineClass"}


def policy_name(kind):
    return f"{GROUP_OF[kind]}-{kind.lower()}"


def audit(kind, verb, name=None, *, user=ALICE, code=None, uri_query="", sub=None, req=None, resp=None):
    ref = {"apiGroup": GROUP_OF[kind], "apiVersion": "v1alpha1", "resource": PLURAL[kind]}
    if kind not in CLUSTER:
        ref["namespace"] = NS
    if name:
        ref["name"] = name
    if sub:
        ref["subresource"] = sub
    path = f"/apis/{GROUP_OF[kind]}/v1alpha1/" + ("" if kind in CLUSTER else f"namespaces/{NS}/") + PLURAL[kind]
    if name:
        path += "/" + name
    if sub:
        path += "/" + sub
    a = {"verb": verb, "requestURI": path + uri_query, "user": {"username": user}, "objectRef": ref,
         "responseStatus": {"code": code if code is not None else (201 if verb == "create" else 200)}}
    if req is not None:
        a["requestObject"] = req
    if resp is not None:
        a["responseObject"] = resp
    return a


def obj(kind, name, spec=None, *, labels=None, annotations=None, status=None, generation=None):
    meta = {"name": name}
    if kind not in CLUSTER:
        meta["namespace"] = NS
    if labels:
        meta["labels"] = labels
    if annotations:
        meta["annotations"] = annotations
    if generation:
        meta["generation"] = generation
    o = {"apiVersion": f"{GROUP_OF[kind]}/v1alpha1", "kind": kind, "metadata": meta}
    if spec is not None:
        o["spec"] = spec
    if status is not None:
        o["status"] = status
    return o


def with_reason(body):
    body = json.loads(json.dumps(body))
    body.setdefault("metadata", {}).setdefault("annotations", {})["fleet.datumapis.com/change-reason"] = REASON
    return body


tests = []


def t(name, kind, a, rule=None, summary=None, no_match=False):
    case = {"name": name, "policy": policy_name(kind), "audit": a}
    if no_match:
        case["exp_no_match"] = True
    else:
        case["exp_policy"] = policy_name(kind)
        case["exp_rule"] = rule
        case["exp_summary"] = summary
    tests.append(case)


def negatives(kind, name):
    for verb in ("create", "patch", "update", "delete"):
        for code in (422,):
            t(f"{kind} {verb} refused with {code} is not a change", kind, audit(kind, verb, name, code=code,
              resp={"kind": "Status", "apiVersion": "v1", "status": "Failure", "code": code}), no_match=True)
        t(f"{kind} dry-run {verb} is not a change", kind, audit(kind, verb, name, uri_query="?dryRun=All"), no_match=True)
    t(f"{kind} status write by a person is not described", kind, audit(kind, "patch", name, sub="status"), no_match=True)


def shapes(kind, name, update_summary, delete_summary):
    """Bodies the API server records that rules must not error on."""
    t(f"{kind} JSON Patch body", kind, audit(kind, "patch", name, req=[{"op": "replace", "path": "/spec/x", "value": 1}],
      resp=obj(kind, name, {})), "update", update_summary)
    t(f"{kind} delete returning Status", kind, audit(kind, "delete", name, req={"kind": "DeleteOptions", "apiVersion": "v1"},
      resp={"kind": "Status", "apiVersion": "v1", "status": "Success", "details": {"name": name}}), "delete", delete_summary)


# ---- inventory -----------------------------------------------------------
inventory = [
    ("Device", "device", "srv2-rk01-dfw3", "srv2.rk01.dfw3", "dcim.devices"),
    ("DeviceClaim", "planned slot", "nb-slot-12", "rk01 U12", "dcim.devices"),
    ("Site", "site", "dfw", "Dallas", "dcim.regions"),
    ("Facility", "facility", "dfw3", "DFW3", "dcim.sites"),
    ("Rack", "rack", "rk01-dfw3", "rk01", "dcim.racks"),
    ("PowerPanel", "power panel", "pp-a-dfw3", "Panel A", "dcim.power-panels"),
    ("PowerFeed", "power feed", "pf-a1-dfw3", "Feed A1", "dcim.power-feeds"),
    ("Manufacturer", "manufacturer", "dell", "Dell", "dcim.manufacturers"),
    ("DeviceType", "device type", "dell-r650", "PowerEdge R650", "dcim.device-types"),
    ("Cable", "cable", "c-srv2-ipmi", "srv2 IPMI", "dcim.cables"),
]
for kind, word, name, display, nbtype in inventory:
    labels = {"netbox.miloapis.com/source": "datum-infra", "netbox.miloapis.com/type": nbtype, "netbox.miloapis.com/id": "42"}
    ann = {"netbox.miloapis.com/mapping-revision": "r1"}
    fm = "?fieldManager=netbox-provider&force=false"
    nb_user = "system:netbox-provider@netbox.miloapis.com"
    t(f"{kind} imported", kind, audit(kind, "patch", name, user=nb_user, code=201, uri_query=fm,
      resp=obj(kind, name, {}, labels=labels, annotations=ann, generation=1)),
      "import-create", f"netbox-provider imported {word} {name} from NetBox ({nbtype} #42, mapping r1)")
    t(f"{kind} updated by the importer", kind, audit(kind, "patch", name, user=nb_user, uri_query=fm,
      resp=obj(kind, name, {}, labels=labels, annotations=ann, generation=2)),
      "import-update", f"netbox-provider updated {word} {name} from NetBox ({nbtype} #42, mapping r1)")
    t(f"{kind} create confirmation by the importer", kind, audit(kind, "patch", name, user=nb_user, uri_query=fm,
      resp=obj(kind, name, {}, labels=labels, annotations=ann, generation=1)), no_match=True)
    spec = {"displayName": display}
    expected_create = f"alice@example.com added {word} {display}: {REASON}"
    if kind == "Cable":
        spec["lanes"] = [{"id": "1", "a": {"deviceRef": {"name": "srv2-rk01-dfw3"}, "componentID": "ipmi"},
                          "b": {"powerFeedRef": {"name": "pf-a1-dfw3"}, "componentID": "outlet-3"}}]
        expected_create = f"alice@example.com added cable {display} between srv2-rk01-dfw3 ipmi and power feed pf-a1-dfw3 outlet-3: {REASON}"
    t(f"{kind} added by staff", kind, audit(kind, "create", None, req=with_reason(obj(kind, name, spec)), resp=obj(kind, name, spec)),
      "create", expected_create)
    t(f"{kind} deleted by staff", kind, audit(kind, "delete", name), "delete", f"alice@example.com deleted {word} {name}")
    t(f"{kind} changed by staff", kind, audit(kind, "patch", name, req=with_reason({"metadata": {"labels": {"a": "b"}}}),
      resp=obj(kind, name, spec)), "update", f"alice@example.com changed {word} {display}: {REASON}")
    t(f"{kind} metadata-level change", kind, audit(kind, "update", name), "update", f"alice@example.com changed {word} {name}")
    t(f"{kind} written by a Fleet controller", kind, audit(kind, "patch", name, user="system:control@fleet.datumapis.com"), no_match=True)
    negatives(kind, name)
t("Device retired", "Device", audit("Device", "patch", "srv2-rk01-dfw3", req=with_reason({"spec": {"lifecycle": "Retired"}}),
  resp=obj("Device", "srv2-rk01-dfw3", {"displayName": "srv2.rk01.dfw3", "lifecycle": "Retired"})),
  "lifecycle", f"alice@example.com retired device srv2.rk01.dfw3: {REASON}")
t("Device decommissioning", "Device", audit("Device", "patch", "srv2-rk01-dfw3", req={"spec": {"lifecycle": "Decommissioning"}},
  resp=obj("Device", "srv2-rk01-dfw3", {"lifecycle": "Decommissioning"})),
  "lifecycle", "alice@example.com started decommissioning device srv2-rk01-dfw3")
t("Device back in service", "Device", audit("Device", "patch", "srv2-rk01-dfw3",
  req=[{"op": "replace", "path": "/spec/lifecycle", "value": "Active"}],
  resp=obj("Device", "srv2-rk01-dfw3", {"lifecycle": "Active"})),
  "lifecycle", "alice@example.com returned device srv2-rk01-dfw3 to service")
for kind, word, name, *_ in inventory:
    shapes(kind, name, f"alice@example.com changed {word} {name}", f"alice@example.com deleted {word} {name}")

# ---- sale settings -------------------------------------------------------
cap = "srv2-rk01-dfw3"
capspec = {"deviceRef": {"name": cap}, "allocationPolicy": "Disabled", "cleaningPolicyRef": {"name": ""}, "reclaimPolicy": "Retain"}
t("MachineCapacity created off sale", "MachineCapacity", audit("MachineCapacity", "create", None, resp=obj("MachineCapacity", cap, capspec)),
  "create", f"alice@example.com created the sale settings of server {cap}, off sale")
t("MachineCapacity deleted", "MachineCapacity", audit("MachineCapacity", "delete", cap), "delete",
  f"alice@example.com deleted the sale settings of server {cap}")
t("MachineCapacity reserved", "MachineCapacity", audit("MachineCapacity", "patch", cap,
  req={"spec": {"reservedFor": {"apiGroup": "resourcemanager.miloapis.com", "kind": "Project", "name": "acme-prod"}}},
  resp=obj("MachineCapacity", cap, dict(capspec, reservedFor={"name": "acme-prod"}))),
  "reservation", f"alice@example.com reserved server {cap} for project acme-prod")
t("MachineCapacity reservation ended", "MachineCapacity", audit("MachineCapacity", "patch", cap,
  req={"spec": {"reservedFor": None}}, resp=obj("MachineCapacity", cap, capspec)),
  "reservation", f"alice@example.com ended the reservation of server {cap}")
t("MachineCapacity location cleared", "MachineCapacity", audit("MachineCapacity", "patch", cap,
  req={"spec": {"locationRef": None}}, resp=obj("MachineCapacity", cap, capspec)),
  "location", f"alice@example.com set the location of server {cap} to none")
t("MachineCapacity changed with a full update", "MachineCapacity", audit("MachineCapacity", "update", cap,
  req=obj("MachineCapacity", cap, dict(capspec, allocationPolicy="Enabled")), resp=obj("MachineCapacity", cap, dict(capspec, allocationPolicy="Enabled"))),
  "update", f"alice@example.com changed the sale settings of server {cap}")
negatives("MachineCapacity", cap)

# ---- allocation ----------------------------------------------------------
alloc = "alloc-8f2c1"
allocspec = {"consumerRef": {"apiGroup": "resourcemanager.miloapis.com", "kind": "Project", "name": "acme-prod"},
             "machineRef": {"namespace": "default", "name": "web-1"}, "deviceRef": {"name": cap},
             "machineCapacityRef": {"namespace": NS, "name": cap}}
t("MachineAllocation created by Fleet", "MachineAllocation", audit("MachineAllocation", "create", alloc, user="system:control@fleet.datumapis.com",
  resp=obj("MachineAllocation", alloc, allocspec, labels={"fleet.datumapis.com/device-uid": "9a3f7d10-0000-4000-8000-000000000002"})),
  "create", f"Fleet allocated server {cap} to machine web-1 in project acme-prod")
t("MachineAllocation metadata-level create", "MachineAllocation", audit("MachineAllocation", "create", alloc, user="system:control@fleet.datumapis.com"),
  "create", f"Fleet created allocation {alloc}")
t("MachineAllocation deleted by Fleet", "MachineAllocation", audit("MachineAllocation", "delete", alloc, user="system:fleet-release-controller@fleet.datumapis.com"),
  "delete", f"Fleet deleted allocation {alloc}")
t("MachineAllocation changed by a person", "MachineAllocation", audit("MachineAllocation", "patch", alloc), "update",
  f"alice@example.com changed allocation {alloc}")
t("MachineAllocation status is not described", "MachineAllocation", audit("MachineAllocation", "update", alloc, sub="status",
  user="system:control@fleet.datumapis.com"), no_match=True)
negatives("MachineAllocation", alloc)

# ---- operations ----------------------------------------------------------
dev_uid = {"fleet.datumapis.com/device-uid": "9a3f7d10-0000-4000-8000-000000000002"}
service = {"serviceRequest": {"reason": REASON}}
ops = [
    ("DeviceWipe", "wipe", {"deviceRef": {"name": cap}, "authority": {"allocationRef": {"name": alloc}}, "policy": {"name": "nist-clear"}, "step": 1},
     "system:fleet-release-controller@fleet.datumapis.com",
     f"Fleet started wiping server {cap} under cleaning policy nist-clear for allocation {alloc}", "Wipe of server {s} {o}"),
    ("DeviceInstallation", "install run", {"deviceRef": {"name": cap}, "authority": {"allocationRef": {"name": alloc}}, "image": {"name": "debian-13"}},
     "system:control@fleet.datumapis.com",
     f"Fleet started an install run on server {cap} with image debian-13 for allocation {alloc}", "Install run on server {s} {o}"),
    ("DeviceCommissioning", "qualification run", {"deviceRef": {"name": cap}, "authority": service, "plan": {"name": "burnin-v3"}},
     ALICE, f"alice@example.com started qualifying server {cap} under plan burnin-v3: {REASON}", "Qualification of server {s} {o}"),
    ("DevicePowerOperation", "power operation", {"deviceRef": {"name": cap}, "authority": service, "action": "ForceOff"},
     ALICE, f"alice@example.com asked to force off server {cap}: {REASON}", "Force off of server {s} {o}"),
]
for kind, word, spec, user, req_sentence, result in ops:
    name = f"{cap}-{kind.lower()}-abcde"
    t(f"{kind} requested", kind, audit(kind, "create", None, user=user, resp=obj(kind, name, spec, labels=dev_uid)), "request", req_sentence)
    article = "an" if word[0] in "aeiou" else "a"
    t(f"{kind} metadata-level request with a name", kind, audit(kind, "create", name, user=ALICE), "request-fallback",
      f"alice@example.com requested {article} {word} {name}")
    t(f"{kind} deleted", kind, audit(kind, "delete", name), "delete", f"alice@example.com deleted {word} {name}")
    for phase, outcome in (("Succeeded", "succeeded"), ("Failed", "failed: synthetic failure"), ("Cancelled", "was cancelled: synthetic failure")):
        t(f"{kind} ended {phase}", kind, audit(kind, "update", name, sub="status", user="system:fleet-custody-coordinator@fleet.datumapis.com",
          resp=obj(kind, name, spec, labels=dev_uid, status={"phase": phase, "reason": "Synthetic", "message": "synthetic failure"})),
          "result", result.format(s=cap, o=outcome))
    t(f"{kind} failure without a message gives its reason", kind, audit(kind, "update", name, sub="status",
      user="system:fleet-custody-coordinator@fleet.datumapis.com",
      resp=obj(kind, name, spec, status={"phase": "Failed", "reason": "DeadlineExceeded"})),
      "result", result.format(s=cap, o="failed: DeadlineExceeded"))
    for phase in ("Admitted", "Dispatched", "Verifying"):
        t(f"{kind} {phase} is not described", kind, audit(kind, "update", name, sub="status",
          user="system:fleet-custody-coordinator@fleet.datumapis.com", resp=obj(kind, name, spec, status={"phase": phase})), no_match=True)
    t(f"{kind} metadata-level status write is not described", kind, audit(kind, "update", name, sub="status",
      user="system:fleet-custody-coordinator@fleet.datumapis.com"), no_match=True)
    t(f"{kind} spec is immutable, so an update is not described", kind, audit(kind, "patch", name), no_match=True)
    negatives(kind, name)

# ---- plans, custody, policies -------------------------------------------
t("DeviceCommissioningPlan proposed", "DeviceCommissioningPlan", audit("DeviceCommissioningPlan", "create", None,
  resp=obj("DeviceCommissioningPlan", "burnin-v3", {})), "create", "alice@example.com proposed qualification plan burnin-v3")
t("DeviceCommissioningPlanApproval created", "DeviceCommissioningPlanApproval", audit("DeviceCommissioningPlanApproval", "create", None,
  user="bob@example.com", resp=obj("DeviceCommissioningPlanApproval", "burnin-v3-approval", {"planRef": {"name": "burnin-v3", "generation": 1}})),
  "create", "bob@example.com approved qualification plan burnin-v3")
t("DeviceCommissioningPlanApproval withdrawn", "DeviceCommissioningPlanApproval", audit("DeviceCommissioningPlanApproval", "delete", "burnin-v3-approval"),
  "delete", "alice@example.com withdrew qualification plan approval burnin-v3-approval")
t("DeviceCommissioningPlanApproval is immutable", "DeviceCommissioningPlanApproval", audit("DeviceCommissioningPlanApproval", "patch", "burnin-v3-approval"),
  no_match=True)
t("DeviceCustody created", "DeviceCustody", audit("DeviceCustody", "create", cap, user="system:fleet-custody-coordinator@fleet.datumapis.com",
  resp=obj("DeviceCustody", cap, {"deviceRef": {"name": cap}})), "create", f"Fleet created the custody record of server {cap}")
t("DeviceCustody rewritten by the coordinator is not described", "DeviceCustody", audit("DeviceCustody", "update", cap,
  user="system:fleet-custody-coordinator@fleet.datumapis.com"), no_match=True)
t("DeviceCustody deleted", "DeviceCustody", audit("DeviceCustody", "delete", cap), "delete", f"alice@example.com deleted the custody record of server {cap}")
t("DeviceCustody changed by a person", "DeviceCustody", audit("DeviceCustody", "patch", cap), "update",
  f"alice@example.com changed the custody record of server {cap}")

simple = [
    ("DeviceCommissioningPlan", "qualification plan", "burnin-v3"),
    ("CleaningPolicy", "cleaning policy", "nist-clear"),
    ("MachineOffering", "offering", "general-purpose"),
    ("MachineProfile", "hardware profile", "c3-large"),
    ("MachineClass", "machine class", "general-purpose"),
]
for kind, word, name in simple:
    if kind != "DeviceCommissioningPlan":
        t(f"{kind} added", kind, audit(kind, "create", None, req=with_reason(obj(kind, name, {})), resp=obj(kind, name, {})), "create",
          f"alice@example.com added {word} {name}: {REASON}")
    t(f"{kind} deleted", kind, audit(kind, "delete", name), "delete", f"alice@example.com deleted {word} {name}")
    t(f"{kind} changed", kind, audit(kind, "patch", name), "update", f"alice@example.com changed {word} {name}")
    t(f"{kind} written by Fleet is not described", kind, audit(kind, "update", name, user="system:control@fleet.datumapis.com"), no_match=True)
    negatives(kind, name)
t("MachineClass published by Fleet", "MachineClass", audit("MachineClass", "create", "general-purpose", user="system:control@fleet.datumapis.com"),
  "create", "Fleet added machine class general-purpose")

# ---- access grants ------------------------------------------------------
grant = "general-purpose-acme-prod"
gspec = {"machineOfferingRef": {"name": "general-purpose"}, "audience": {"projectRef": {"name": "acme-prod"}}, "state": "Active"}
t("MachineOfferingAssignment to one project", "MachineOfferingAssignment", audit("MachineOfferingAssignment", "create", None,
  req=with_reason(obj("MachineOfferingAssignment", grant, gspec)), resp=obj("MachineOfferingAssignment", grant, gspec)),
  "create", f"alice@example.com gave project acme-prod access to offering general-purpose: {REASON}")
t("MachineOfferingAssignment to every entitled project", "MachineOfferingAssignment", audit("MachineOfferingAssignment", "create", None,
  resp=obj("MachineOfferingAssignment", "general-purpose-all", dict(gspec, audience={"entitledProjects": {"enabled": True}}))),
  "create", "alice@example.com gave every entitled project access to offering general-purpose")
t("MachineOfferingAssignment suspended", "MachineOfferingAssignment", audit("MachineOfferingAssignment", "patch", grant,
  req={"spec": {"state": "Suspended"}}, resp=obj("MachineOfferingAssignment", grant, dict(gspec, state="Suspended"))),
  "state", f"alice@example.com suspended the access of project acme-prod to offering general-purpose (access grant {grant})")
t("MachineOfferingAssignment resumed", "MachineOfferingAssignment", audit("MachineOfferingAssignment", "patch", grant,
  req={"spec": {"state": "Active"}}, resp=obj("MachineOfferingAssignment", grant, gspec)),
  "state", f"alice@example.com resumed the access of project acme-prod to offering general-purpose (access grant {grant})")
t("MachineOfferingAssignment revoked", "MachineOfferingAssignment", audit("MachineOfferingAssignment", "delete", grant), "delete",
  f"alice@example.com revoked access grant {grant}")
t("MachineOfferingAssignment changed", "MachineOfferingAssignment", audit("MachineOfferingAssignment", "patch", grant,
  req={"spec": {"profiles": {"mode": "AllSupported"}}}, resp=obj("MachineOfferingAssignment", grant, gspec)), "update",
  f"alice@example.com changed access grant {grant}")
negatives("MachineOfferingAssignment", grant)

# ---- consumer kinds -----------------------------------------------------
CUST = "carol@example.com"
mspec = {"machineClassRef": {"name": "general-purpose"}, "machineProfileRef": {"name": "c3-large"}, "locationRef": {"name": "us-central-1"}}
t("Machine created by a customer", "Machine", audit("Machine", "create", None, user=CUST, resp=obj("Machine", "web-1", mspec)), "create",
  f"{CUST} created machine web-1 in us-central-1")
t("Machine turned off", "Machine", audit("Machine", "patch", "web-1", user=CUST, req={"spec": {"powerState": "Off"}},
  resp=obj("Machine", "web-1", dict(mspec, powerState="Off"))), "power", f"{CUST} turned machine web-1 off")
t("Machine turned on", "Machine", audit("Machine", "patch", "web-1", user=CUST, req={"spec": {"powerState": "On"}},
  resp=obj("Machine", "web-1", dict(mspec, powerState="On"))), "power", f"{CUST} turned machine web-1 on")
t("Machine deleted", "Machine", audit("Machine", "delete", "web-1", user=CUST), "delete", f"{CUST} deleted machine web-1")
t("Machine changed", "Machine", audit("Machine", "patch", "web-1", user=CUST), "update", f"{CUST} changed machine web-1")
t("Machine status from Fleet is not described", "Machine", audit("Machine", "update", "web-1", sub="status",
  user="system:control@fleet.datumapis.com"), no_match=True)
negatives("Machine", "web-1")
ispec = {"machineRef": {"name": "web-1"}, "imageRef": {"name": "debian-13"}}
t("Installation requested by a customer", "Installation", audit("Installation", "create", None, user=CUST, resp=obj("Installation", "web-1-install-1", ispec)),
  "create", f"{CUST} asked to install image debian-13 on machine web-1 (OS install web-1-install-1)")
t("Installation deleted", "Installation", audit("Installation", "delete", "web-1-install-1", user=CUST), "delete", f"{CUST} deleted OS install web-1-install-1")
t("Installation changed", "Installation", audit("Installation", "patch", "web-1-install-1", user=CUST), "update", f"{CUST} changed OS install web-1-install-1")
negatives("Installation", "web-1-install-1")


# ---- emit YAML ----------------------------------------------------------
def scalar(v):
    if v is None:
        return "null"
    if isinstance(v, bool):
        return "true" if v else "false"
    if isinstance(v, (int, float)):
        return str(v)
    return json.dumps(v)


def emit(v, indent):
    pad = " " * indent
    out = []
    if isinstance(v, dict):
        for k, x in v.items():
            if isinstance(x, (dict, list)) and x and len(json.dumps(x)) > 110:
                out.append(f"{pad}{k}:")
                out.extend(emit(x, indent + 2))
            else:
                out.append(f"{pad}{k}: {scalar(x) if not isinstance(x, (dict, list)) else json.dumps(x)}")
    else:
        for x in v:
            if isinstance(x, (dict, list)) and x and len(json.dumps(x)) > 110:
                sub = emit(x, indent + 2)
                sub[0] = pad + "- " + sub[0].lstrip()
                out.extend(sub)
            else:
                out.append(f"{pad}- {scalar(x) if not isinstance(x, (dict, list)) else json.dumps(x)}")
    return out


kinds = {}
for kind, plural in PLURAL.items():
    kinds.setdefault(GROUP_OF[kind], {})[plural] = kind
doc = {"policy_files": ["../../config/milo/activity/policies"], "resource_kinds": kinds, "tests": tests}
print("# SPDX-License-Identifier: AGPL-3.0-only\n#\n# Written by hack/activity-policies/coverage_tests.py; do not edit by hand.\n#\n# Every rule of every Fleet ActivityPolicy, with literal expected sentences,\n"
      "# plus the requests no rule may describe: refused and dry-run writes,\n# controller rewrites and unfinished operation phases. Each case also proves its\n"
      "# rules evaluate without error, which production would send to the dead-letter\n# queue. All names and people are synthetic.")
print("\n".join(emit(doc, 0)))
