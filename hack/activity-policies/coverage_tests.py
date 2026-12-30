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
FLEET_DOMAIN_PERSON = "eve@fleet.datumapis.com"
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
    "DeviceDiskWipe": "devicediskwipes", "DeviceBMCReset": "devicebmcresets", "DeviceManagementSession": "devicemanagementsessions",
    "DeviceReleaseRecovery": "devicereleaserecoveries", "DeviceWipeRequest": "devicewiperequests",
    "CleaningPolicy": "cleaningpolicies", "MachineOffering": "machineofferings",
    "MachineOfferingAssignment": "machineofferingassignments", "MachineProfile": "machineprofiles",
    "MachineClass": "machineclasses", "Machine": "machines", "Installation": "installations",
    "MachineManagementSession": "machinemanagementsessions", "AssetNote": "assetnotes",
}
FLEET, METAL, PROVIDER = "fleet.datumapis.com", "metal.datumapis.com", "provider.metal.datumapis.com"
for k in ["Device", "DeviceClaim", "Site", "Facility", "Rack", "PowerPanel", "PowerFeed", "Manufacturer", "DeviceType", "Cable",
          "DevicePowerOperation", "DeviceWipe", "DeviceInstallation", "DeviceCommissioning", "DeviceCommissioningPlan",
          "DeviceCommissioningPlanApproval", "DeviceCustody", "CleaningPolicy", "DeviceDiskWipe", "DeviceBMCReset", "DeviceManagementSession",
          "AssetNote", "DeviceReleaseRecovery", "DeviceWipeRequest"]:
    GROUP_OF[k] = FLEET
for k in ["MachineCapacity", "MachineAllocation", "MachineProfile", "MachineClass", "Machine", "Installation", "MachineManagementSession"]:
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
    if not no_match:
        # The same request as a dry run, and refused, describes nothing:
        # every rule that matches the request carries both guards.
        uri = a["requestURI"]
        dry = dict(a, requestURI=uri + ("&" if "?" in uri else "?") + "dryRun=All")
        tests.append({"name": f"{name}, as a dry run", "policy": policy_name(kind), "audit": dry, "exp_no_match": True})
        refused = dict(a, responseStatus={"code": 422},
                       responseObject={"kind": "Status", "apiVersion": "v1", "metadata": {}, "status": "Failure", "code": 422})
        tests.append({"name": f"{name}, refused", "policy": policy_name(kind), "audit": refused, "exp_no_match": True})
        # A person whose address is in Fleet's domain is still a person, not
        # Datum: only Fleet's system identities read as Datum.
        user = a["user"]["username"]
        shown_as = "Datum" if user.startswith("system:") and user.endswith("@fleet.datumapis.com") else user
        if not (user.startswith("system:") and shown_as != "Datum") and summary.startswith(shown_as + " "):
            tests.append({"name": f"{name}, by a person in Fleet's domain", "policy": policy_name(kind),
                          "audit": dict(a, user={"username": FLEET_DOMAIN_PERSON}), "exp_policy": policy_name(kind), "exp_rule": rule,
                          "exp_summary": FLEET_DOMAIN_PERSON + summary[len(shown_as):]})
        # The same update sent to the status subresource describes nothing.
        if a["verb"] in ("update", "patch") and "subresource" not in a["objectRef"]:
            status = dict(a, objectRef=dict(a["objectRef"], subresource="status"), requestURI=a["requestURI"].replace("?", "/status?", 1)
                          if "?" in a["requestURI"] else a["requestURI"] + "/status")
            tests.append({"name": f"{name}, sent to status", "policy": policy_name(kind), "audit": status, "exp_no_match": True})


def negatives(kind, name):
    for verb in ("create", "patch", "update", "delete"):
        for code in (422,):
            t(f"{kind} {verb} refused with {code} is not a change", kind, audit(kind, verb, name, code=code,
              resp={"kind": "Status", "apiVersion": "v1", "metadata": {}, "status": "Failure", "code": code}), no_match=True)
        t(f"{kind} dry-run {verb} is not a change", kind, audit(kind, verb, name, uri_query="?dryRun=All"), no_match=True)
    t(f"{kind} status write by a person is not described", kind, audit(kind, "patch", name, sub="status"), no_match=True)
    t(f"{kind} status write by a person with a body is not described", kind, audit(kind, "patch", name, sub="status",
      req={"spec": {"allocationPolicy": "Enabled", "lifecycle": "Retired", "lanes": [], "state": "Suspended", "powerState": "Off",
                    "locationRef": None, "reservedFor": None}},
      resp=obj(kind, name, {"deviceRef": {"name": "node7-rack9-ex1"}, "allocationPolicy": "Enabled", "lifecycle": "Retired", "lanes": [],
                            "state": "Suspended", "powerState": "Off", "machineOfferingRef": {"name": "o"},
                            "audience": {"projectRef": {"name": "p"}}})), no_match=True)


def shapes(kind, name, update_summary, delete_summary):
    """Bodies the API server records that rules must not error on."""
    t(f"{kind} JSON Patch body", kind, audit(kind, "patch", name, req=[{"op": "replace", "path": "/spec/x", "value": 1}],
      resp=obj(kind, name, {})), "update", update_summary)
    t(f"{kind} delete returning Status", kind, audit(kind, "delete", name, req={"kind": "DeleteOptions", "apiVersion": "v1"},
      resp={"kind": "Status", "apiVersion": "v1", "status": "Success", "details": {"name": name}}), "delete", delete_summary)


# ---- inventory -----------------------------------------------------------
# Sentences name a record by its spec.displayName, and by its object name only
# when the response carries no display name.
inventory = [
    ("Device", "device", "node7-rack9-ex1", "node7.rack9.ex1", "dcim.devices"),
    ("DeviceClaim", "planned slot", "nb-slot-12", "rack9 U12", "dcim.devices"),
    ("Site", "site", "exa", "Example City", "dcim.regions"),
    ("Facility", "facility", "ex1", "EX1", "dcim.sites"),
    ("Rack", "rack", "rack9-ex1", "rack9", "dcim.racks"),
    ("PowerPanel", "power panel", "pp-a-ex1", "Panel A", "dcim.power-panels"),
    ("PowerFeed", "power feed", "pf-a1-ex1", "Feed A1", "dcim.power-feeds"),
    ("Manufacturer", "manufacturer", "dell", "Dell", "dcim.manufacturers"),
    ("DeviceType", "device type", "dell-r650", "PowerEdge R650", "dcim.device-types"),
    ("Cable", "cable", "c-node7-ipmi", "node7 IPMI", "dcim.cables"),
]
NB_USER = "system:netbox-provider@netbox.miloapis.com"
FM = "?fieldManager=netbox-provider&force=false"
for kind, word, name, display, nbtype in inventory:
    shown = {"displayName": display}
    labels = {"netbox.miloapis.com/source": "example-source", "netbox.miloapis.com/type": nbtype, "netbox.miloapis.com/id": "42"}
    ann = {"netbox.miloapis.com/mapping-revision": "r1"}
    sourced = obj(kind, name, shown, labels=labels, annotations=ann, generation=2)
    for verb in ("list", "watch", "deletecollection"):
        t(f"{kind} importer {verb} without a name", kind, audit(kind, verb, user=NB_USER), no_match=True)
    t(f"{kind} importer list with a body", kind, audit(kind, "list", user=NB_USER,
      resp={"kind": kind + "List", "metadata": {}, "items": [sourced]}), no_match=True)
    for shape, response in [("metadata only", None), ("sourced", sourced), ("unsourced", obj(kind, name, shown))]:
        t(f"{kind} importer get, {shape}", kind, audit(kind, "get", name, user=NB_USER, resp=response), no_match=True)
        t(f"{kind} importer delete, {shape}", kind, audit(kind, "delete", name, user=NB_USER, resp=response),
          "delete", f"{NB_USER} deleted {word} {name}")
    t(f"{kind} importer create", kind, audit(kind, "create", name, user=NB_USER),
      "import-create-without-body", f"netbox-provider imported {word} {name} from NetBox")
    t(f"{kind} importer update", kind, audit(kind, "update", name, user=NB_USER, resp=sourced),
      "import-update", f"netbox-provider updated {word} {display} from NetBox ({nbtype} #42, mapping r1)")
    t(f"{kind} importer generateName without a body", kind, audit(kind, "create", user=NB_USER), no_match=True)
    t(f"{kind} importer generateName without a returned name", kind, audit(kind, "create", user=NB_USER,
      resp={"metadata": {"generateName": "item-"}}), no_match=True)
    t(f"{kind} importer patch without generation", kind, audit(kind, "patch", name, user=NB_USER,
      resp=obj(kind, name, shown, labels=labels, annotations=ann)), no_match=True)
    t(f"{kind} importer generateName with a body", kind, audit(kind, "create", user=NB_USER, resp=sourced),
      "create-generated", f"{NB_USER} added {word} {display}")
    for verb in ("patch", "update"):
        t(f"{kind} unnamed importer {verb}", kind, audit(kind, verb, user=NB_USER), no_match=True)
    t(f"{kind} imported", kind, audit(kind, "patch", name, user=NB_USER, code=201, uri_query=FM,
      resp=obj(kind, name, shown, labels=labels, annotations=ann, generation=1)),
      "import-create", f"netbox-provider imported {word} {display} from NetBox ({nbtype} #42, mapping r1)")
    t(f"{kind} imported, metadata level", kind, audit(kind, "patch", name, user=NB_USER, code=201, uri_query=FM),
      "import-create-without-body", f"netbox-provider imported {word} {name} from NetBox")
    t(f"{kind} updated by the importer", kind, audit(kind, "patch", name, user=NB_USER, uri_query=FM,
      resp=obj(kind, name, shown, labels=labels, annotations=ann, generation=2)),
      "import-update", f"netbox-provider updated {word} {display} from NetBox ({nbtype} #42, mapping r1)")
    t(f"{kind} updated by the importer, metadata level", kind, audit(kind, "patch", name, user=NB_USER, uri_query=FM),
      "import-update-without-body", f"netbox-provider updated {word} {name} from NetBox")
    t(f"{kind} imported without its mapping annotation", kind, audit(kind, "patch", name, user=NB_USER, code=201, uri_query=FM,
      resp=obj(kind, name, shown, labels=labels, generation=1)),
      "import-create-without-body", f"netbox-provider imported {word} {display} from NetBox")
    t(f"{kind} imported without its type label", kind, audit(kind, "patch", name, user=NB_USER, code=201, uri_query=FM,
      resp=obj(kind, name, shown, labels={k: v for k, v in labels.items() if k != "netbox.miloapis.com/type"}, annotations=ann, generation=1)),
      "import-create-without-body", f"netbox-provider imported {word} {display} from NetBox")
    t(f"{kind} imported with other annotations only", kind, audit(kind, "patch", name, user=NB_USER, code=201, uri_query=FM,
      resp=obj(kind, name, shown, labels=labels, annotations={"netbox.miloapis.com/observed-at": "2026-12-08T00:00:00Z"}, generation=1)),
      "import-create-without-body", f"netbox-provider imported {word} {display} from NetBox")
    t(f"{kind} updated by the importer with other annotations only", kind, audit(kind, "patch", name, user=NB_USER, uri_query=FM,
      resp=obj(kind, name, shown, labels=labels, annotations={"netbox.miloapis.com/observed-at": "2026-12-08T00:00:00Z"}, generation=2)),
      no_match=True)
    t(f"{kind} released by the importer", kind, audit(kind, "patch", name, user=NB_USER, uri_query=FM,
      req={"apiVersion": f"{GROUP_OF[kind]}/v1alpha1", "kind": kind, "metadata": {"name": name, "namespace": NS}},
      resp=obj(kind, name, shown, labels={"owner": "manual"}, generation=4)),
      "release", f"netbox-provider released its fields on {word} {display}")
    t(f"{kind} released by the importer, no labels left", kind, audit(kind, "patch", name, user=NB_USER, uri_query=FM,
      resp=obj(kind, name, {}, generation=1)), "release", f"netbox-provider released its fields on {word} {name}")
    # Only netbox-provider's authenticated identity reads as netbox-provider.
    # Anyone can send its field manager; their write keeps their own name.
    t(f"{kind} changed by a person sending netbox-provider's field manager", kind, audit(kind, "patch", name, uri_query=FM,
      resp=obj(kind, name, shown, labels=labels, annotations=ann, generation=2)), "update", f"alice@example.com changed {word} {display}")
    t(f"{kind} created by a person applying as netbox-provider", kind, audit(kind, "patch", name, code=201, uri_query=FM,
      resp=obj(kind, name, shown, labels=labels, annotations=ann, generation=1)), "update", f"alice@example.com changed {word} {display}")
    t(f"{kind} release-shaped write by a person", kind, audit(kind, "patch", name, uri_query=FM, resp=obj(kind, name, shown, generation=4)),
      "update", f"alice@example.com changed {word} {display}")
    t(f"{kind} changed by a person sending netbox-provider's field manager, metadata level", kind,
      audit(kind, "patch", name, uri_query=FM), "update", f"alice@example.com changed {word} {name}")
    t(f"{kind} created by a person applying as netbox-provider, metadata level", kind,
      audit(kind, "patch", name, code=201, uri_query=FM), "update", f"alice@example.com changed {word} {name}")
    t(f"{kind} written by Fleet with netbox-provider's field manager is not described", kind,
      audit(kind, "patch", name, user="system:control@fleet.datumapis.com", uri_query=FM,
            resp=obj(kind, name, shown, labels=labels, annotations=ann, generation=2)), no_match=True)
    t(f"{kind} imported by netbox-provider without a field manager", kind, audit(kind, "patch", name, user=NB_USER, code=201,
      resp=obj(kind, name, shown, labels=labels, annotations=ann, generation=1)),
      "import-create", f"netbox-provider imported {word} {display} from NetBox ({nbtype} #42, mapping r1)")
    t(f"{kind} refused importer write, metadata level", kind, audit(kind, "patch", name, user=NB_USER, code=409, uri_query=FM), no_match=True)
    t(f"{kind} updated by the importer without its type label", kind, audit(kind, "patch", name, user=NB_USER, uri_query=FM,
      resp=obj(kind, name, shown, labels={k: v for k, v in labels.items() if k != "netbox.miloapis.com/type"}, annotations=ann, generation=2)),
      no_match=True)
    t(f"{kind} status write by the importer is not described", kind, audit(kind, "patch", name, user=NB_USER, uri_query=FM, sub="status",
      resp=obj(kind, name, shown, labels=labels, annotations=ann, generation=2)), no_match=True)
    t(f"{kind} status write by the importer, metadata level", kind, audit(kind, "patch", name, user=NB_USER, uri_query=FM, sub="status"),
      no_match=True)
    t(f"{kind} status write answered 201 by the importer is not described", kind, audit(kind, "patch", name, user=NB_USER, code=201,
      uri_query=FM, sub="status", resp=obj(kind, name, shown, labels=labels, annotations=ann, generation=1)), no_match=True)
    t(f"{kind} create confirmation by the importer", kind, audit(kind, "patch", name, user=NB_USER, uri_query=FM,
      resp=obj(kind, name, shown, labels=labels, annotations=ann, generation=1)), no_match=True)
    if kind != "Cable":
        t(f"{kind} added by staff", kind, audit(kind, "create", name, req=with_reason(obj(kind, name, {})), resp=obj(kind, name, shown)),
          "create", f"alice@example.com added {word} {display}: {REASON}")
    t(f"{kind} deleted by staff", kind, audit(kind, "delete", name), "delete", f"alice@example.com deleted {word} {name}")
    t(f"{kind} create with generateName and no body is not described", kind, audit(kind, "create", None), no_match=True)
    t(f"{kind} created with generateName", kind, audit(kind, "create", None, req=with_reason(obj(kind, "", shown)),
      resp=obj(kind, f"{name}-x7k2p", shown)), "create-generated", f"alice@example.com added {word} {display}: {REASON}")
    t(f"{kind} changed by staff", kind, audit(kind, "patch", name, req=with_reason({"metadata": {"labels": {"a": "b"}}}),
      resp=obj(kind, name, shown)), "update", f"alice@example.com changed {word} {display}: {REASON}")
    t(f"{kind} metadata-level change", kind, audit(kind, "update", name), "update", f"alice@example.com changed {word} {name}")
    t(f"{kind} written by a Fleet controller", kind, audit(kind, "patch", name, user="system:control@fleet.datumapis.com"), no_match=True)
    t(f"{kind} JSON Patch body", kind, audit(kind, "patch", name, req=[{"op": "replace", "path": "/spec/x", "value": 1}],
      resp=obj(kind, name, shown)), "update", f"alice@example.com changed {word} {display}")
    t(f"{kind} delete returning Status", kind, audit(kind, "delete", name, req={"kind": "DeleteOptions", "apiVersion": "v1"},
      resp={"kind": "Status", "apiVersion": "v1", "status": "Success", "details": {"name": name}}), "delete",
      f"alice@example.com deleted {word} {name}")
    # Optional on Device and DeviceClaim; an older stored object of another
    # kind can lack it too.
    t(f"{kind} without a display name is named by its object name", kind, audit(kind, "patch", name, resp=obj(kind, name, {})),
      "update", f"alice@example.com changed {word} {name}")
    t(f"{kind} imported without a display name", kind, audit(kind, "patch", name, user=NB_USER, code=201, uri_query=FM,
      resp=obj(kind, name, {}, labels=labels, annotations=ann, generation=1)),
      "import-create", f"netbox-provider imported {word} {name} from NetBox ({nbtype} #42, mapping r1)")
    t(f"{kind} updated by the importer without a display name", kind, audit(kind, "patch", name, user=NB_USER, uri_query=FM,
      resp=obj(kind, name, {}, labels=labels, annotations=ann, generation=2)),
      "import-update", f"netbox-provider updated {word} {name} from NetBox ({nbtype} #42, mapping r1)")
    t(f"{kind} imported without its type label or a display name", kind, audit(kind, "patch", name, user=NB_USER, code=201, uri_query=FM,
      resp=obj(kind, name, {}, labels={"netbox.miloapis.com/id": "42"}, generation=1)),
      "import-create-without-body", f"netbox-provider imported {word} {name} from NetBox")
    if kind != "Cable":
        t(f"{kind} added without a display name", kind, audit(kind, "create", name, resp=obj(kind, name, {})),
          "create", f"alice@example.com added {word} {name}")
    t(f"{kind} created with generateName and no display name", kind, audit(kind, "create", None, resp=obj(kind, f"{name}-x7k2p", {})),
      "create-generated", f"alice@example.com added {word} {name}-x7k2p")
    negatives(kind, name)

dev = "node7-rack9-ex1"
t("Device retired", "Device", audit("Device", "patch", dev, req=with_reason({"spec": {"lifecycle": "Retired"}}),
  resp=obj("Device", dev, {"displayName": "node7.rack9.ex1", "lifecycle": "Retired"})), "retire",
  f"alice@example.com retired device node7.rack9.ex1: {REASON}")
t("Device retired, no display name", "Device", audit("Device", "patch", dev, req={"spec": {"lifecycle": "Retired"}},
  resp=obj("Device", dev, {"lifecycle": "Retired"})), "retire", f"alice@example.com retired device {dev}")
t("Device decommissioning", "Device", audit("Device", "patch", dev, req={"spec": {"lifecycle": "Decommissioning"}},
  resp=obj("Device", dev, {"lifecycle": "Decommissioning"})), "decommission", f"alice@example.com started decommissioning device {dev}")
t("Device back in service by JSON Patch", "Device", audit("Device", "patch", dev,
  req=[{"op": "replace", "path": "/spec/lifecycle", "value": "Active"}], resp=obj("Device", dev, {"lifecycle": "Active"})),
  "return-to-service", f"alice@example.com returned device {dev} to service")
t("Device lifecycle by Fleet is not described", "Device", audit("Device", "patch", dev, user="system:control@fleet.datumapis.com",
  req={"spec": {"lifecycle": "Retired"}}, resp=obj("Device", dev, {"lifecycle": "Retired"})), no_match=True)

cable = "c-node7-ipmi"
one_lane = {"displayName": "node7 IPMI", "lanes": [{"id": "1", "a": {"deviceRef": {"name": dev}, "componentID": "ipmi"},
                       "b": {"powerFeedRef": {"name": "pf-a1-ex1"}, "componentID": "outlet-3"}}]}
two_lanes = {"displayName": "Trunk A01 to B01", "lanes": [{"id": str(i), "a": {"deviceRef": {"name": "pp-a01"}, "componentID": "rear", "position": i},
                        "b": {"deviceRef": {"name": "pp-b01"}, "componentID": "rear", "position": i}} for i in (1, 2)]}
t("Cable added with one lane", "Cable", audit("Cable", "create", cable, req=with_reason(obj("Cable", cable, one_lane)),
  resp=obj("Cable", cable, one_lane)), "create-one-lane",
  f"alice@example.com added cable node7 IPMI between {dev} ipmi and power feed pf-a1-ex1 outlet-3: {REASON}")
t("Cable added with two lanes", "Cable", audit("Cable", "create", "trunk-a01-b01", resp=obj("Cable", "trunk-a01-b01", two_lanes)),
  "create-lanes", "alice@example.com added cable Trunk A01 to B01 with 2 lanes")
t("Cable added, metadata level", "Cable", audit("Cable", "create", cable), "create", f"alice@example.com added cable {cable}")
t("Cable added by Fleet", "Cable", audit("Cable", "create", cable, user="system:control@fleet.datumapis.com"), "create",
  f"Datum added cable {cable}")
t("Cable added by another system identity", "Cable", audit("Cable", "create", cable, user="system:serviceaccount:milo-system:importer"),
  "create", f"system:serviceaccount:milo-system:importer added cable {cable}")
t("Cable reconnected", "Cable", audit("Cable", "patch", cable, req=with_reason({"spec": one_lane}), resp=obj("Cable", cable, one_lane)),
  "reconnect-one-lane", f"alice@example.com reconnected cable node7 IPMI between {dev} ipmi and power feed pf-a1-ex1 outlet-3: {REASON}")
bare_one = {k: v for k, v in one_lane.items() if k != "displayName"}
bare_two = {k: v for k, v in two_lanes.items() if k != "displayName"}
t("Cable reconnected, no display name", "Cable", audit("Cable", "patch", cable, req={"spec": bare_one}, resp=obj("Cable", cable, bare_one)),
  "reconnect-one-lane", f"alice@example.com reconnected cable {cable} between {dev} ipmi and power feed pf-a1-ex1 outlet-3")
t("Cable trunk reconnected, no display name", "Cable", audit("Cable", "patch", "trunk-a01-b01", req={"spec": bare_two},
  resp=obj("Cable", "trunk-a01-b01", bare_two)), "reconnect", "alice@example.com reconnected cable trunk-a01-b01 with 2 lanes")
t("Cable added with one lane, no display name", "Cable", audit("Cable", "create", cable, resp=obj("Cable", cable, bare_one)),
  "create-one-lane", f"alice@example.com added cable {cable} between {dev} ipmi and power feed pf-a1-ex1 outlet-3")
t("Cable added with two lanes, no display name", "Cable", audit("Cable", "create", "trunk-a01-b01", resp=obj("Cable", "trunk-a01-b01", bare_two)),
  "create-lanes", "alice@example.com added cable trunk-a01-b01 with 2 lanes")
t("Cable trunk reconnected", "Cable", audit("Cable", "patch", "trunk-a01-b01", req={"spec": two_lanes},
  resp=obj("Cable", "trunk-a01-b01", two_lanes)), "reconnect", "alice@example.com reconnected cable Trunk A01 to B01 with 2 lanes")

# ---- sale settings -------------------------------------------------------
cap = "slot-rack9-u02"
capspec = {"deviceClaimRef": {"name": cap}, "deviceRef": {"name": dev}, "allocationPolicy": "Disabled", "cleaningPolicyRef": {"name": ""}, "reclaimPolicy": "Retain"}
on_sale = dict(capspec, allocationPolicy="Enabled")
t("MachineCapacity created off sale", "MachineCapacity", audit("MachineCapacity", "create", cap, resp=obj("MachineCapacity", cap, capspec)),
  "create-with-body", f"alice@example.com created the sale settings of server {dev}, off sale")
t("MachineCapacity created for sale by Fleet", "MachineCapacity", audit("MachineCapacity", "create", cap,
  user="system:control@fleet.datumapis.com", resp=obj("MachineCapacity", cap, on_sale)),
  "create-with-body", f"Datum created the sale settings of server {dev}, for sale")
t("MachineCapacity created, metadata level", "MachineCapacity", audit("MachineCapacity", "create", cap), "create",
  f"alice@example.com created sale settings {cap}")
t("MachineCapacity deleted", "MachineCapacity", audit("MachineCapacity", "delete", cap), "delete",
  f"alice@example.com deleted sale settings {cap}")
t("MachineCapacity put up for sale outside a pool", "MachineCapacity", audit("MachineCapacity", "patch", cap,
  req={"spec": {"allocationPolicy": "Enabled"}}, resp=obj("MachineCapacity", cap, on_sale)),
  "put-up-for-sale", f"alice@example.com put server {dev} up for sale")
t("MachineCapacity put up for sale by JSON Patch", "MachineCapacity", audit("MachineCapacity", "patch", cap,
  req=[{"op": "replace", "path": "/spec/allocationPolicy", "value": "Enabled"}],
  resp=obj("MachineCapacity", cap, on_sale, labels={"fleet.datumapis.com/capacity-pool": "ex1-general"})),
  "put-up-for-sale-in-pool", f"alice@example.com put server {dev} up for sale in pool ex1-general")
t("MachineCapacity taken off sale", "MachineCapacity", audit("MachineCapacity", "patch", cap,
  req=with_reason({"spec": {"allocationPolicy": "Disabled"}}), resp=obj("MachineCapacity", cap, capspec)),
  "take-off-sale", f"alice@example.com took server {dev} off sale: {REASON}")
t("MachineCapacity reserved", "MachineCapacity", audit("MachineCapacity", "patch", cap,
  req={"spec": {"reservedFor": {"apiGroup": "resourcemanager.miloapis.com", "kind": "Project", "name": "acme-prod"}}},
  resp=obj("MachineCapacity", cap, dict(capspec, reservedFor={"name": "acme-prod"}))),
  "reserve", f"alice@example.com reserved server {dev} for project acme-prod")
planned = {"deviceClaimRef": {"name": cap}, "expectedMachineProfileRef": {"name": "gpu-large"}, "allocationPolicy": "Disabled",
           "cleaningPolicyRef": {"name": ""}, "reclaimPolicy": "Retain"}
t("Planned MachineCapacity reserved", "MachineCapacity", audit("MachineCapacity", "patch", cap,
  req={"spec": {"reservedFor": {"apiGroup": "resourcemanager.miloapis.com", "kind": "Project", "name": "acme-prod"}}},
  resp=obj("MachineCapacity", cap, dict(planned, reservedFor={"name": "acme-prod"}))),
  "reserve", f"alice@example.com reserved server in slot {cap} for project acme-prod")
t("MachineCapacity reservation ended", "MachineCapacity", audit("MachineCapacity", "patch", cap,
  req={"spec": {"reservedFor": None}}, resp=obj("MachineCapacity", cap, capspec)),
  "end-reservation", f"alice@example.com ended the reservation of server {dev}")
t("MachineCapacity location cleared", "MachineCapacity", audit("MachineCapacity", "patch", cap,
  req={"spec": {"locationRef": None}}, resp=obj("MachineCapacity", cap, capspec)),
  "location", f"alice@example.com set the location of server {dev} to none")
t("MachineCapacity changed with a full update", "MachineCapacity", audit("MachineCapacity", "update", cap,
  req=obj("MachineCapacity", cap, on_sale), resp=obj("MachineCapacity", cap, on_sale)),
  "update-with-body", f"alice@example.com changed the sale settings of server {dev}")
t("MachineCapacity sale change by Fleet is not described", "MachineCapacity", audit("MachineCapacity", "patch", cap,
  user="system:control@fleet.datumapis.com", req={"spec": {"allocationPolicy": "Disabled"}}, resp=obj("MachineCapacity", cap, capspec)),
  no_match=True)
negatives("MachineCapacity", cap)

# ---- allocation ----------------------------------------------------------
alloc = "alloc-8f2c1"
dev_uid = {"fleet.datumapis.com/device-uid": "9a3f7d10-0000-4000-8000-000000000002"}
allocspec = {"consumerRef": {"apiGroup": "resourcemanager.miloapis.com", "kind": "Project", "name": "acme-prod"},
             "machineRef": {"namespace": "default", "name": "web-1"}, "deviceRef": {"name": dev},
             "machineCapacityRef": {"namespace": NS, "name": cap}}
t("MachineAllocation created by Fleet", "MachineAllocation", audit("MachineAllocation", "create", alloc, user="system:control@fleet.datumapis.com",
  resp=obj("MachineAllocation", alloc, allocspec, labels=dev_uid)),
  "allocate", f"Datum allocated server {dev} to machine web-1 in project acme-prod")
t("MachineAllocation metadata-level create", "MachineAllocation", audit("MachineAllocation", "create", alloc, user="system:control@fleet.datumapis.com"),
  "create", f"Datum created allocation {alloc}")
t("MachineAllocation deleted by Fleet", "MachineAllocation", audit("MachineAllocation", "delete", alloc, user="system:fleet-release-controller@fleet.datumapis.com"),
  "delete", f"Datum deleted allocation {alloc}")
t("MachineAllocation changed by a person", "MachineAllocation", audit("MachineAllocation", "patch", alloc), "update",
  f"alice@example.com changed allocation {alloc}")
t("MachineAllocation status is not described", "MachineAllocation", audit("MachineAllocation", "update", alloc, sub="status",
  user="system:control@fleet.datumapis.com"), no_match=True)
negatives("MachineAllocation", alloc)

# ---- operations ----------------------------------------------------------
service = {"serviceRequest": {"reason": REASON}}
for_alloc = {"allocationRef": {"name": alloc}}
ops = [
    ("DeviceWipe", "wipe", {"deviceRef": {"name": dev}, "policy": {"name": "nist-clear"}, "step": 1},
     f"asked to wipe server {dev} under cleaning policy nist-clear", "wiped {s}", "a wipe of {s}", "Wipe", True),
    ("DeviceInstallation", "install run", {"deviceRef": {"name": dev}, "image": {"name": "debian-13"}},
     f"asked for an install run on server {dev} with image debian-13", "installed debian-13 on {s}", "a debian-13 install on {s}",
     "Install", True),
    ("DeviceCommissioning", "qualification run", {"deviceRef": {"name": dev}, "plan": {"name": "burnin-v3"}},
     f"asked to qualify server {dev} under plan burnin-v3", "qualified {s} · Passed", "a qualification of {s}", "Qualification", True),
    ("DevicePowerOperation", "power operation", {"deviceRef": {"name": dev}, "action": "ForceOff"},
     f"asked to force off server {dev}", "forced off {s}", "a force-off of {s}", "Force-off", False),
    ("DeviceDiskWipe", "disk wipe", {"deviceRef": {"name": dev}, "disks": ["SERIAL-EXAMPLE-2"]},
     f"asked to wipe disks on server {dev}", "wiped disks on {s}", "a disk wipe of {s}", "Disk wipe", True),
    ("DeviceBMCReset", "BMC reset", {"deviceRef": {"name": dev}, "expectedSystemUUID": "00000000-0000-4000-8000-0000000000a1"},
     f"asked to reset the BMC of server {dev}", "reset the BMC of {s}", "a BMC reset of {s}", "BMC reset", True),
    ("DeviceReleaseRecovery", "release recovery", {"deviceRef": {"name": dev}, "expectedSystemUUID": "00000000-0000-4000-8000-0000000000a1",
                                                   "allocationRef": {"name": alloc}, "expectedHolder": "Release", "expectedFence": 7},
     f"asked to recover server {dev}", "recovered {s}", "a recovery of {s}", "Recovery", False),
    ("DeviceWipeRequest", "wipe request", {"deviceRef": {"name": dev}, "expectedSystemUUID": "00000000-0000-4000-8000-0000000000a1"},
     f"asked to wipe free server {dev}", "completed a wipe request for {s}", "a wipe request for {s}", "Wipe request", False),
]
FLEET_USER = "system:fleet-release-controller@fleet.datumapis.com"
COORDINATOR = "system:fleet-custody-coordinator@fleet.datumapis.com"
LET_IN_AT = "2026-01-02T03:04:05Z"
ADMITTED = {"admission": {"fence": 3}, "admittedAt": LET_IN_AT}
RESULT_WORDS = [("Failed", "failed"), ("Refused", "refused"), ("Interrupted", "interrupted"), ("Unknown", "result unknown"),
                ("Stopped", "stopped"), ("Cancelled", "cancelled")]


def outcome_of(result):
    """A synthetic outcome as the coordinator records it."""
    o = {"result": result, "next": "None" if result == "Succeeded" else "Retry"}
    if result != "Succeeded":
        o.update(cause={"reason": "Interrupted", "side": "Site", "message": "synthetic cause"}, retry={"safety": "Safe"},
                 nextMessage="synthetic next step")
    return o


def results(kind, name, spec, cancel_spec, done, run, noun, outcome, admitted, admits, labels=None, annotations=None, s=dev):
    """Every way an operation ends, as Fleet's sentence."""
    labels = dev_uid if labels is None else labels
    ok, started = f"Datum {done.format(s=s)}", f"Datum started {run.format(s=s)} · {noun}"

    def end(test, status, rule_name, summary, body=spec, with_uid=True):
        t(f"{kind} {test}", kind, audit(kind, "update", name, sub="status", user=COORDINATOR,
          resp=obj(kind, name, body, labels=labels if with_uid else None, annotations=annotations, status=status)), rule_name, summary)

    end("ended Succeeded", {"phase": "Succeeded", **admitted}, "succeeded", ok)
    end("ended Failed", {"phase": "Failed", "reason": "Synthetic", "message": "synthetic failure", **admitted}, "ended",
        f"{started} failed: synthetic failure")
    end("ended Cancelled", {"phase": "Cancelled", "reason": "Synthetic", "message": "synthetic failure", **admitted}, "ended",
        f"{started} cancelled: synthetic failure")
    end("refused before it was let in", {"phase": "Failed", "reason": "Synthetic", "message": "synthetic refusal"}, "ended",
        f"{started} refused: synthetic refusal")
    if admits:
        end("failed with an admission and no time is not called refused", {"phase": "Failed", "message": "synthetic failure", "admission": {"fence": 3}},
            "ended", f"{started} failed: synthetic failure")
    end("failure without a message gives its reason", {"phase": "Failed", "reason": "DeadlineExceeded", **admitted}, "ended",
        f"{started} failed: DeadlineExceeded")
    end("cancellation without a message or reason", {"phase": "Cancelled"}, "ended", f"{started} cancelled", body=cancel_spec)
    plain_ok, plain_started = ok, started
    end("succeeded without the device-uid label", {"phase": "Succeeded", **admitted}, "succeeded-without-device-uid", plain_ok, with_uid=False)
    end("failed after it was let in, without the device-uid label", {"phase": "Failed", "message": "synthetic failure", **admitted},
        "ended-without-device-uid", f"{plain_started} failed: synthetic failure", with_uid=False)
    end("failed for a wrong device-uid label", {"phase": "Failed", "reason": "DeviceIdentityMismatch",
                                                "message": "the device-uid label does not match the Device"},
        "ended-without-device-uid", f"{plain_started} refused: the device-uid label does not match the Device", with_uid=False)
    if outcome:
        end("outcome Succeeded", {"phase": "Succeeded", "outcome": outcome_of("Succeeded"), **admitted}, "succeeded", ok)
        for result, words in RESULT_WORDS:
            phase = "Cancelled" if result == "Cancelled" else "Failed"
            # A cancellation's cause is not shown; every other result says why.
            because = "" if result == "Cancelled" else ": synthetic cause"
            end(f"outcome {result} reads from the outcome, not the phase",
                {"phase": phase, "reason": "Synthetic", "message": "synthetic failure", "outcome": outcome_of(result), **admitted},
                "ended", f"{started} {words}{because}")
            without_cause = {k: v for k, v in outcome_of(result).items() if k != "cause"}
            end(f"outcome {result} without a cause",
                {"phase": phase, "reason": "Synthetic", "message": "synthetic failure", "outcome": without_cause, **admitted},
                "ended", f"{started} {words}")
            empty_cause = dict(outcome_of(result), cause={"reason": "Interrupted", "side": "Site", "message": ""})
            end(f"outcome {result} with an empty cause message",
                {"phase": phase, "reason": "Synthetic", "message": "synthetic failure", "outcome": empty_cause, **admitted},
                "ended", f"{started} {words}")
        end("outcome Unknown is never success, whatever the phase", {"phase": "Succeeded", "outcome": outcome_of("Unknown"), **admitted},
            "ended", f"{started} result unknown: synthetic cause")
        end("outcome without a result is never success, whatever the phase",
            {"phase": "Succeeded", "outcome": {"next": "None"}, **admitted}, "ended", f"{started} result unknown")
        end("outcome without a result, without the device-uid label",
            {"phase": "Succeeded", "outcome": {"next": "None"}, **admitted}, "ended-without-device-uid", f"{plain_started} result unknown",
            with_uid=False)
        end("outcome Refused after an admission reads refused", {"phase": "Failed", "outcome": outcome_of("Refused"), "admission": {"fence": 3}},
            "ended", f"{started} refused: synthetic cause")
        end("outcome Succeeded without the device-uid label", {"phase": "Succeeded", "outcome": outcome_of("Succeeded"), **admitted},
            "succeeded-without-device-uid", plain_ok, with_uid=False)
        end("outcome Interrupted without the device-uid label", {"phase": "Failed", "outcome": outcome_of("Interrupted"), **admitted},
            "ended-without-device-uid", f"{plain_started} interrupted: synthetic cause", with_uid=False)


for kind, word, spec, request, done, run, noun, outcome in ops:
    name = f"{dev}-{kind.lower()}-abcde"
    staff_spec = dict(spec, authority=service)
    fleet_spec = dict(spec, authority=for_alloc)
    t(f"{kind} requested by staff", kind, audit(kind, "create", None, resp=obj(kind, name, staff_spec, labels=dev_uid)),
      "request-by-staff", f"alice@example.com {request}: {REASON}")
    # Only staff request a recovery.
    if kind not in ("DeviceReleaseRecovery", "DeviceWipeRequest"):
        t(f"{kind} requested for an allocation", kind, audit(kind, "create", None, user=FLEET_USER, resp=obj(kind, name, fleet_spec, labels=dev_uid)),
          "request-for-allocation", f"Datum {request} for allocation {alloc}")
    # The release controller records an acceptance, not an admission.
    admits = kind not in ("DeviceReleaseRecovery", "DeviceWipeRequest")
    admitted = ADMITTED if admits else {"acceptance": {"at": LET_IN_AT, "fence": 3}}
    article = "an" if word[0] in "aeiou" else "a"
    t(f"{kind} metadata-level request with a name", kind, audit(kind, "create", name), "request",
      f"alice@example.com requested {article} {word} {name}")
    t(f"{kind} metadata-level request with generateName", kind, audit(kind, "create", None), "request",
      f"alice@example.com requested {article} {word}")
    t(f"{kind} request without the device-uid label", kind, audit(kind, "create", name, resp=obj(kind, name, staff_spec)), "request",
      f"alice@example.com requested {article} {word} {name}")
    t(f"{kind} deleted", kind, audit(kind, "delete", name), "delete", f"alice@example.com deleted {word} {name}")
    results(kind, name, staff_spec, fleet_spec, done, run, noun, outcome, admitted, admits)
    for phase in ("Admitted", "Dispatched", "Verifying"):
        t(f"{kind} {phase} is not described", kind, audit(kind, "update", name, sub="status", user=COORDINATOR,
          resp=obj(kind, name, staff_spec, labels=dev_uid, status={"phase": phase})), no_match=True)
    t(f"{kind} admission write without a phase is not described", kind, audit(kind, "update", name, sub="status", user=COORDINATOR,
      resp=obj(kind, name, staff_spec, labels=dev_uid, status={"admission": {"fence": 3}})), no_match=True)
    t(f"{kind} metadata-level status write is not described", kind, audit(kind, "update", name, sub="status", user=COORDINATOR), no_match=True)
    t(f"{kind} spec is immutable, so an update is not described", kind, audit(kind, "patch", name), no_match=True)
    t(f"{kind} status write whose response has no status is not described", kind, audit(kind, "patch", name, sub="status", user=COORDINATOR,
      resp=obj(kind, name, staff_spec, labels=dev_uid)), no_match=True)
    t(f"{kind} finalizer write with a body is not described", kind, audit(kind, "update", name, user=COORDINATOR,
      req=obj(kind, name, staff_spec, labels=dev_uid), resp=obj(kind, name, staff_spec, labels=dev_uid, status={"phase": "Succeeded"})),
      no_match=True)
    negatives(kind, name)

# An allocation install names the label of the image Fleet admitted, recorded
# on the operation; a staff install names its image.
kind = "DeviceInstallation"
name = f"{dev}-install-labelled"
install_spec = {"deviceRef": {"name": dev}, "image": {"name": "debian-12-20261201"}, "authority": for_alloc}
LABEL_KEY = "fleet.datumapis.com/image-display-name"
for test, annotations, label in (("with the image's label", {LABEL_KEY: "Debian 12"}, "Debian 12"),
                                 ("with a label that starts with a vowel", {LABEL_KEY: "Ubuntu 24.04"}, "Ubuntu 24.04"),
                                 ("with an empty label", {LABEL_KEY: ""}, "debian-12-20261201"),
                                 ("with other annotations", {"fleet.datumapis.com/login-user": "debian"}, "debian-12-20261201")):
    a = "an" if label[0] in "AEIOUaeiou" else "a"
    for result, rule_name, summary in (
            ("Succeeded", "succeeded", f"Datum installed {label} on {dev}"),
            ("Interrupted", "ended", f"Datum started {a} {label} install on {dev} · Install interrupted: synthetic cause")):
        t(f"{kind} {test}, outcome {result}", kind, audit(kind, "update", name, sub="status", user=COORDINATOR,
          resp=obj(kind, name, install_spec, labels=dev_uid, annotations=annotations,
                   status={"phase": "Succeeded" if result == "Succeeded" else "Failed", "outcome": outcome_of(result), **ADMITTED})),
          rule_name, summary)

# A failed wipe ends with its cause's staff sentence, as the docs show it.
wipe_name = f"{dev}-devicewipe-erase"
erase = "An erase began and failed, or its read-back did not match."
t("DeviceWipe failed with the cause's message", "DeviceWipe", audit("DeviceWipe", "update", wipe_name, sub="status", user=COORDINATOR,
  resp=obj("DeviceWipe", wipe_name, {"deviceRef": {"name": dev}, "policy": {"name": "nist-clear"}, "step": 1, "authority": for_alloc},
           labels=dev_uid, status={"phase": "Failed", "outcome": dict(outcome_of("Failed"), cause={"reason": "EraseFailed", "side": "Server",
                                                                                                 "message": erase}), **ADMITTED})),
  "ended", f"Datum started a wipe of {dev} · Wipe failed: {erase}")

# A graceful restart is worded like the other power actions.
graceful = {"deviceRef": {"name": dev}, "action": "GracefulRestart"}
graceful_name = f"{dev}-devicepoweroperation-graceful"
t("DevicePowerOperation graceful restart requested for an allocation", "DevicePowerOperation",
  audit("DevicePowerOperation", "create", None, user=FLEET_USER, resp=obj("DevicePowerOperation", graceful_name, dict(graceful, authority=for_alloc), labels=dev_uid)),
  "request-for-allocation", f"Datum asked to gracefully restart server {dev} for allocation {alloc}")
t("DevicePowerOperation graceful restart ended Succeeded", "DevicePowerOperation",
  audit("DevicePowerOperation", "update", graceful_name, sub="status", user=COORDINATOR,
        resp=obj("DevicePowerOperation", graceful_name, dict(graceful, authority=for_alloc), labels=dev_uid, status={"phase": "Succeeded"})),
  "succeeded", f"Datum gracefully restarted {dev}")
t("DevicePowerOperation graceful restart failed", "DevicePowerOperation",
  audit("DevicePowerOperation", "update", graceful_name, sub="status", user=COORDINATOR,
        resp=obj("DevicePowerOperation", graceful_name, dict(graceful, authority=for_alloc), labels=dev_uid,
                 status={"phase": "Failed", "reason": "Synthetic", **ADMITTED})),
  "ended", f"Datum started a graceful restart of {dev} · Graceful restart failed: Synthetic")

# ---- management sessions -------------------------------------------------
kind = "DeviceManagementSession"
name = f"{alloc}-session-1"
METAL_PROVIDER = "metal-provider@example.com"
spec = {"deviceRef": {"name": dev}, "authority": for_alloc, "sequence": 1, "profile": "Power", "ttl": "30m"}
stopped = dict(spec, stopRequested=True)
t(f"{kind} opened for an allocation", kind, audit(kind, "create", name, user=METAL_PROVIDER, resp=obj(kind, name, spec, labels=dev_uid)),
  "open", f"{METAL_PROVIDER} opened a power-control BMC session on server {dev} for allocation {alloc}")
for profile, words in (("Observe", "an observe-only"), ("Boot", "a boot-control")):
    t(f"{kind} opened with the {profile} profile", kind, audit(kind, "create", name, user=METAL_PROVIDER,
      resp=obj(kind, name, dict(spec, profile=profile), labels=dev_uid)),
      "open", f"{METAL_PROVIDER} opened {words} BMC session on server {dev} for allocation {alloc}")
t(f"{kind} metadata-level request", kind, audit(kind, "create", name, user=METAL_PROVIDER), "request",
  f"{METAL_PROVIDER} requested a management session {name}")
t(f"{kind} request without the device-uid label", kind, audit(kind, "create", name, user=METAL_PROVIDER, resp=obj(kind, name, spec)),
  "request", f"{METAL_PROVIDER} requested a management session {name}")
t(f"{kind} stop requested with a merge patch", kind, audit(kind, "patch", name, user=METAL_PROVIDER, req={"spec": {"stopRequested": True}},
  resp=obj(kind, name, stopped, labels=dev_uid)), "stop", f"{METAL_PROVIDER} asked to end management session {name}")
t(f"{kind} stop requested with an update", kind, audit(kind, "update", name, user=METAL_PROVIDER, req=obj(kind, name, stopped, labels=dev_uid),
  resp=obj(kind, name, stopped, labels=dev_uid)), "stop", f"{METAL_PROVIDER} asked to end management session {name}")
t(f"{kind} stop requested with a JSON Patch", kind, audit(kind, "patch", name, user=METAL_PROVIDER,
  req=[{"op": "add", "path": "/spec/stopRequested", "value": True}], resp=obj(kind, name, stopped, labels=dev_uid)),
  "stop", f"{METAL_PROVIDER} asked to end management session {name}")
t(f"{kind} finalizer write by Fleet on a stopped session is not described", kind, audit(kind, "update", name, user=COORDINATOR,
  req=obj(kind, name, stopped, labels=dev_uid), resp=obj(kind, name, stopped, labels=dev_uid)), no_match=True)
t(f"{kind} metadata write that keeps the session running is not described", kind, audit(kind, "update", name, user=METAL_PROVIDER,
  req=obj(kind, name, spec, labels=dev_uid), resp=obj(kind, name, spec, labels=dev_uid)), no_match=True)
t(f"{kind} metadata-level write is not described", kind, audit(kind, "patch", name, user=METAL_PROVIDER), no_match=True)
t(f"{kind} deleted", kind, audit(kind, "delete", name, user=METAL_PROVIDER), "delete", f"{METAL_PROVIDER} deleted management session {name}")
results(kind, name, spec, spec, "ended a power-control BMC session on {s}", "a power-control BMC session on {s}", "BMC session", False,
        ADMITTED, True)
t(f"{kind} stopped without a message gives its reason", kind, audit(kind, "update", name, sub="status", user=COORDINATOR,
  resp=obj(kind, name, stopped, labels=dev_uid, status={"phase": "Failed", "reason": "DeadlineExceeded", **ADMITTED})),
  "ended", f"Datum started a power-control BMC session on {dev} · BMC session failed: DeadlineExceeded")
for phase in ("Admitted", "Dispatched"):
    t(f"{kind} {phase} is not described", kind, audit(kind, "update", name, sub="status", user=COORDINATOR,
      resp=obj(kind, name, spec, labels=dev_uid, status={"phase": phase})), no_match=True)
negatives(kind, name)

# ---- plans, custody, policies -------------------------------------------
t("DeviceCommissioningPlan proposed", "DeviceCommissioningPlan", audit("DeviceCommissioningPlan", "create", "burnin-v3",
  resp=obj("DeviceCommissioningPlan", "burnin-v3", {})), "create", "alice@example.com proposed qualification plan burnin-v3")
t("DeviceCommissioningPlanApproval created", "DeviceCommissioningPlanApproval", audit("DeviceCommissioningPlanApproval", "create", "burnin-v3-approval",
  user="bob@example.com", resp=obj("DeviceCommissioningPlanApproval", "burnin-v3-approval", {"planRef": {"name": "burnin-v3", "generation": 1}})),
  "approve", "bob@example.com approved qualification plan burnin-v3")
t("DeviceCommissioningPlanApproval created, metadata level", "DeviceCommissioningPlanApproval",
  audit("DeviceCommissioningPlanApproval", "create", "burnin-v3-approval", user="bob@example.com"),
  "create", "bob@example.com added qualification plan approval burnin-v3-approval")
t("DeviceCommissioningPlanApproval withdrawn", "DeviceCommissioningPlanApproval", audit("DeviceCommissioningPlanApproval", "delete", "burnin-v3-approval"),
  "delete", "alice@example.com withdrew qualification plan approval burnin-v3-approval")
t("DeviceCommissioningPlanApproval is immutable", "DeviceCommissioningPlanApproval", audit("DeviceCommissioningPlanApproval", "patch", "burnin-v3-approval"),
  no_match=True)
t("DeviceCustody created", "DeviceCustody", audit("DeviceCustody", "create", dev, user=COORDINATOR,
  resp=obj("DeviceCustody", dev, {"deviceRef": {"name": dev}})), "create", f"Datum created the custody record of server {dev}")
t("DeviceCustody rewritten by the coordinator is not described", "DeviceCustody", audit("DeviceCustody", "update", dev, user=COORDINATOR), no_match=True)
t("DeviceCustody deleted", "DeviceCustody", audit("DeviceCustody", "delete", dev), "delete", f"alice@example.com deleted the custody record of server {dev}")
t("DeviceCustody changed by a person", "DeviceCustody", audit("DeviceCustody", "patch", dev), "update",
  f"alice@example.com changed the custody record of server {dev}")

# ---- notes ----------------------------------------------------------------
DEVICE_TARGET = {"apiGroup": FLEET, "kind": "Device", "name": "srv2-rk01-dfw3", "uid": "00000000-0000-4000-8000-000000000001"}
nspec = {"author": {"username": ALICE}, "targetRef": DEVICE_TARGET, "type": "Note", "text": "Swapped disk 2",
         "links": [{"url": "https://tickets.example.com/OPS-1234"}]}
t("AssetNote added to a device", "AssetNote", audit("AssetNote", "create", None, resp=obj("AssetNote", "note-x7k2p", nspec)),
  "add", "alice@example.com added a note to device srv2-rk01-dfw3")
t("AssetNote wipe record on sale settings", "AssetNote", audit("AssetNote", "create", None, user="bm@example.com",
  resp=obj("AssetNote", "note-w1p3d", dict(nspec, type="WipeRecord", targetRef={"apiGroup": METAL, "kind": "MachineCapacity",
                                                                                "name": "device-00000000", "uid": "u-2"}))),
  "add", "bm@example.com added a wipe record to sale settings device-00000000")
t("AssetNote ticket on a rack", "AssetNote", audit("AssetNote", "create", "rk01-ticket",
  resp=obj("AssetNote", "rk01-ticket", dict(nspec, type="Ticket", targetRef={"apiGroup": FLEET, "kind": "Rack", "name": "rk01-dfw3", "uid": "u-3"}))),
  "add", "alice@example.com added a ticket to rack rk01-dfw3")
t("AssetNote on a kind added later", "AssetNote", audit("AssetNote", "create", None,
  resp=obj("AssetNote", "note-k9", dict(nspec, targetRef={"apiGroup": FLEET, "kind": "Widget", "name": "w1", "uid": "u-4"}))),
  "add", "alice@example.com added a note to Widget w1")
t("AssetNote created, metadata level", "AssetNote", audit("AssetNote", "create", "note-x7k2p"), "create",
  "alice@example.com added note note-x7k2p")
t("AssetNote deleted by an admin", "AssetNote", audit("AssetNote", "delete", "note-x7k2p", user="admin@example.com"), "delete",
  "admin@example.com deleted note note-x7k2p")
NOTE_AUDIT = "deletes.assetnotes.fleet.datumapis.com/"
deleted_note = {NOTE_AUDIT + "note-type": "WipeRecord", NOTE_AUDIT + "target-api-group": FLEET, NOTE_AUDIT + "target-kind": "Device",
                NOTE_AUDIT + "target-name": "srv2-rk01-dfw3", NOTE_AUDIT + "target-uid": "00000000-0000-4000-8000-000000000001"}
t("AssetNote deleted, naming its record from the webhook's audit annotations", "AssetNote",
  dict(audit("AssetNote", "delete", "note-w1p3d", user="admin@example.com"), annotations=deleted_note), "delete-from-target",
  "admin@example.com deleted wipe record note-w1p3d from device srv2-rk01-dfw3")
t("AssetNote deleted, with a Status response and the annotations", "AssetNote",
  dict(audit("AssetNote", "delete", "note-x7k2p", user="admin@example.com",
             resp={"kind": "Status", "apiVersion": "v1", "status": "Success", "details": {"name": "note-x7k2p"}}),
       annotations={k: v for k, v in deleted_note.items() if not k.endswith("note-type")} | {NOTE_AUDIT + "target-kind": "MachineCapacity",
                    NOTE_AUDIT + "target-api-group": METAL, NOTE_AUDIT + "target-name": "device-00000000"}),
  "delete-from-target", "admin@example.com deleted note note-x7k2p from sale settings device-00000000")
t("AssetNote deleted without the webhook's annotations", "AssetNote",
  dict(audit("AssetNote", "delete", "note-x7k2p", user="admin@example.com"), annotations={"authorization.k8s.io/decision": "allow"}),
  "delete", "admin@example.com deleted note note-x7k2p")
t("AssetNote is immutable, so an update is not described", "AssetNote", audit("AssetNote", "patch", "note-x7k2p"), no_match=True)
negatives("AssetNote", "note-x7k2p")

simple = [
    ("DeviceCommissioningPlan", "qualification plan", "burnin-v3"),
    ("CleaningPolicy", "cleaning policy", "nist-clear"),
    ("MachineOffering", "offering", "general-purpose"),
    ("MachineProfile", "hardware profile", "c3-large"),
    ("MachineClass", "machine class", "general-purpose"),
]
for kind, word, name in simple:
    if kind != "DeviceCommissioningPlan":
        t(f"{kind} added", kind, audit(kind, "create", name, req=with_reason(obj(kind, name, {})), resp=obj(kind, name, {})), "create",
          f"alice@example.com added {word} {name}: {REASON}")
    t(f"{kind} deleted", kind, audit(kind, "delete", name), "delete", f"alice@example.com deleted {word} {name}")
    t(f"{kind} changed", kind, audit(kind, "patch", name), "update", f"alice@example.com changed {word} {name}")
    t(f"{kind} written by Fleet is not described", kind, audit(kind, "update", name, user="system:control@fleet.datumapis.com"), no_match=True)
    negatives(kind, name)
t("MachineClass published by Fleet", "MachineClass", audit("MachineClass", "create", "general-purpose", user="system:control@fleet.datumapis.com"),
  "create", "Datum added machine class general-purpose")

# ---- access grants ------------------------------------------------------
grant = "general-purpose-acme-prod"
gspec = {"machineOfferingRef": {"name": "general-purpose"}, "audience": {"projectRef": {"name": "acme-prod"}}, "state": "Active"}
t("MachineOfferingAssignment to one project", "MachineOfferingAssignment", audit("MachineOfferingAssignment", "create", grant,
  req=with_reason(obj("MachineOfferingAssignment", grant, gspec)), resp=obj("MachineOfferingAssignment", grant, gspec)),
  "grant", f"alice@example.com gave project acme-prod access to offering general-purpose: {REASON}")
t("MachineOfferingAssignment to every entitled project", "MachineOfferingAssignment", audit("MachineOfferingAssignment", "create", "general-purpose-all",
  resp=obj("MachineOfferingAssignment", "general-purpose-all", dict(gspec, audience={"entitledProjects": {"enabled": True}}))),
  "grant", "alice@example.com gave every entitled project access to offering general-purpose")
t("MachineOfferingAssignment created, metadata level", "MachineOfferingAssignment", audit("MachineOfferingAssignment", "create", grant),
  "create", f"alice@example.com added access grant {grant}")
t("MachineOfferingAssignment suspended", "MachineOfferingAssignment", audit("MachineOfferingAssignment", "patch", grant,
  req={"spec": {"state": "Suspended"}}, resp=obj("MachineOfferingAssignment", grant, dict(gspec, state="Suspended"))),
  "suspend", f"alice@example.com suspended the access of project acme-prod to offering general-purpose (access grant {grant})")
t("MachineOfferingAssignment resumed", "MachineOfferingAssignment", audit("MachineOfferingAssignment", "patch", grant,
  req={"spec": {"state": "Active"}}, resp=obj("MachineOfferingAssignment", grant, gspec)),
  "resume", f"alice@example.com resumed the access of project acme-prod to offering general-purpose (access grant {grant})")
t("MachineOfferingAssignment revoked", "MachineOfferingAssignment", audit("MachineOfferingAssignment", "delete", grant), "delete",
  f"alice@example.com revoked access grant {grant}")
t("MachineOfferingAssignment changed", "MachineOfferingAssignment", audit("MachineOfferingAssignment", "patch", grant,
  req={"spec": {"profiles": {"mode": "AllSupported"}}}, resp=obj("MachineOfferingAssignment", grant, gspec)), "update",
  f"alice@example.com changed access grant {grant}")
negatives("MachineOfferingAssignment", grant)

# ---- consumer kinds -----------------------------------------------------
CUST = "carol@example.com"
mspec = {"machineClassRef": {"name": "general-purpose"}, "machineProfileRef": {"name": "c3-large"}, "locationRef": {"name": "us-central-1"}}
DATUM_CONTROL = "system:control@fleet.datumapis.com"
customer_cases = len(tests)
t("Machine requested by a customer", "Machine", audit("Machine", "create", "web-1", user=CUST, resp=obj("Machine", "web-1", mspec)),
  "create", f"{CUST} requested web-1")
t("Machine requested, metadata level", "Machine", audit("Machine", "create", "web-1", user=CUST), "create", f"{CUST} requested web-1")
t("Machine requested by Datum", "Machine", audit("Machine", "create", "web-1", user=DATUM_CONTROL), "create", "Datum requested web-1")
t("Machine requested with generateName", "Machine", audit("Machine", "create", None, user=CUST, resp=obj("Machine", "web-x7k2p", mspec)),
  "create-generated", f"{CUST} requested web-x7k2p")
t("Machine requested with generateName, metadata level", "Machine", audit("Machine", "create", None, user=CUST), no_match=True)
for label, patch in [
    ("clears annotations", {"metadata": {"annotations": None}}),
    ("sets a change reason", {"metadata": {"annotations": {"fleet.datumapis.com/change-reason": REASON}}}),
    ("tests power", [{"op": "test", "path": "/spec/powerState", "value": "Off"}]),
    ("changes a sibling", [{"op": "add", "path": "/spec/powerStateOther", "value": "Off"}]),
]:
    t(f"Machine patch {label}", "Machine", audit("Machine", "patch", "web-1", user=CUST, req=patch,
      resp=obj("Machine", "web-1", dict(mspec, powerState="Off"))), "update", f"{CUST} changed web-1")
t("Machine clears optional power state", "Machine", audit("Machine", "patch", "web-1", user=CUST,
  req=[{"op": "remove", "path": "/spec/powerState"}], resp=obj("Machine", "web-1", mspec)),
  "update", f"{CUST} changed web-1")
t("Machine tested then turned off", "Machine", audit("Machine", "patch", "web-1", user=CUST,
  req=[{"op": "test", "path": "/spec/powerState", "value": "On"}, {"op": "replace", "path": "/spec/powerState", "value": "Off"}],
  resp=obj("Machine", "web-1", dict(mspec, powerState="Off"))), "power", f"{CUST} set the power of web-1 to Off")
t("Machine restart asked", "Machine", audit("Machine", "patch", "web-1", user=CUST, req=with_reason({"spec": {"restartRequest": "restart-1"}}),
  resp=obj("Machine", "web-1", dict(mspec, restartRequest="restart-1"))), "restart", f"{CUST} started a restart of web-1")
t("Machine turned off", "Machine", audit("Machine", "patch", "web-1", user=CUST, req={"spec": {"powerState": "Off"}},
  resp=obj("Machine", "web-1", dict(mspec, powerState="Off"))), "power", f"{CUST} set the power of web-1 to Off")
t("Machine turned on", "Machine", audit("Machine", "patch", "web-1", user=CUST, req={"spec": {"powerState": "On"}},
  resp=obj("Machine", "web-1", dict(mspec, powerState="On"))), "power", f"{CUST} set the power of web-1 to On")
t("Machine power set by Datum is not described", "Machine", audit("Machine", "patch", "web-1", user=DATUM_CONTROL,
  req={"spec": {"powerState": "On"}}, resp=obj("Machine", "web-1", dict(mspec, powerState="On"))), no_match=True)
t("Machine released", "Machine", audit("Machine", "delete", "web-1", user=CUST), "release", f"{CUST} started a release of web-1")
t("Machine released by Datum", "Machine", audit("Machine", "delete", "web-1", user=DATUM_CONTROL), "release", "Datum started a release of web-1")
t("Machine changed", "Machine", audit("Machine", "patch", "web-1", user=CUST), "update", f"{CUST} changed web-1")
t("Machine status from Datum is not described", "Machine", audit("Machine", "update", "web-1", sub="status",
  user=DATUM_CONTROL), no_match=True)
t("Machine finalizer write by Datum is not described", "Machine", audit("Machine", "patch", "web-1", user=DATUM_CONTROL,
  resp=obj("Machine", "web-1", mspec)), no_match=True)
negatives("Machine", "web-1")
IMAGE_LABEL = "metal.datumapis.com/image-display-name"
ispec = {"machineRef": {"name": "web-1"}, "imageRef": {"name": "debian-12-20261215"}, "expectedPredecessor": {"type": "None"}}
reinstall = dict(ispec, expectedPredecessor={"type": "Installation", "name": "web-1-install-0"})
debian, ubuntu = {IMAGE_LABEL: "Debian 12"}, {IMAGE_LABEL: "Ubuntu 24.04"}
t("Installation requested by a customer", "Installation", audit("Installation", "create", "web-1-install-1", user=CUST,
  resp=obj("Installation", "web-1-install-1", ispec, annotations=debian)), "install", f"{CUST} started a Debian 12 install on web-1")
t("Installation requested before labels were stamped", "Installation", audit("Installation", "create", "web-1-install-1", user=CUST,
  resp=obj("Installation", "web-1-install-1", ispec)), "install", f"{CUST} started a debian-12-20261215 install on web-1")
t("Installation of an image whose label starts with a vowel", "Installation", audit("Installation", "create", "web-1-install-1", user=CUST,
  resp=obj("Installation", "web-1-install-1", ispec, annotations=ubuntu)), "install", f"{CUST} started an Ubuntu 24.04 install on web-1")
t("Installation reinstall", "Installation", audit("Installation", "create", "web-1-install-1", user=CUST,
  resp=obj("Installation", "web-1-install-1", reinstall, annotations=ubuntu)), "reinstall", f"{CUST} started an Ubuntu 24.04 reinstall on web-1")
t("Installation replacing an existing workload", "Installation", audit("Installation", "create", "web-1-install-1", user=CUST,
  resp=obj("Installation", "web-1-install-1", dict(ispec, expectedPredecessor={"type": "ExistingWorkload"}), annotations=debian)),
  "reinstall", f"{CUST} started a Debian 12 reinstall on web-1")
t("Installation requested with generateName", "Installation", audit("Installation", "create", None, user=CUST,
  resp=obj("Installation", "web-1-x7k2p", ispec, annotations=debian)), "install", f"{CUST} started a Debian 12 install on web-1")
t("Installation requested with generateName, metadata level", "Installation", audit("Installation", "create", None, user=CUST), no_match=True)
t("Installation requested by Datum", "Installation", audit("Installation", "create", "web-1-install-1", user=DATUM_CONTROL,
  resp=obj("Installation", "web-1-install-1", ispec, annotations=debian)), "install", "Datum started a Debian 12 install on web-1")
t("Installation requested, metadata level", "Installation", audit("Installation", "create", "web-1-install-1", user=CUST),
  "create", f"{CUST} started an install")
t("Installation response without references", "Installation", audit("Installation", "create", "web-1-install-1", user=CUST,
  resp=obj("Installation", "web-1-install-1", {})), "create", f"{CUST} started an install")
t("Installation record deleted", "Installation", audit("Installation", "delete", "web-1-install-1", user=CUST,
  resp=obj("Installation", "web-1-install-1", ispec, annotations=debian)), "delete-with-body",
  f"{CUST} deleted the record of a Debian 12 install on web-1")
t("Installation record deleted, metadata level", "Installation", audit("Installation", "delete", "web-1-install-1", user=CUST), "delete",
  f"{CUST} deleted the record of an install")
t("Installation changed", "Installation", audit("Installation", "patch", "web-1-install-1", user=CUST,
  req={"metadata": {"labels": {"team": "web"}}}, resp=obj("Installation", "web-1-install-1", ispec, annotations=debian)),
  "update-with-body", f"{CUST} changed a Debian 12 install on web-1")
t("Installation changed, metadata level", "Installation", audit("Installation", "patch", "web-1-install-1", user=CUST), "update",
  f"{CUST} changed an install")
t("Installation status from Datum is not described", "Installation", audit("Installation", "update", "web-1-install-1", sub="status",
  user=DATUM_CONTROL, resp=obj("Installation", "web-1-install-1", ispec, annotations=debian)), no_match=True)
negatives("Installation", "web-1-install-1")

# ---- result events ----------------------------------------------------------
# Datum's result Events regard the Machine and, for an install, relate its
# Installation. They are core/v1 Events, as the manager writes them; one case
# sends the events.k8s.io/v1 shape.
PLATFORM = "metal.datumapis.com/platform"
MACHINE_UID, INSTALL_UID = "0b6d9c4e-1f2a-4c3d-8e5f-7a9b0c1d2e3f", "9e8d7c6b-5a4f-4e3d-2c1b-0a9f8e7d6c5b"
MACHINE_REF = {"apiVersion": f"{METAL}/v1alpha1", "kind": "Machine", "namespace": NS, "name": "web-1", "uid": MACHINE_UID}
INSTALL_REF = {"apiVersion": f"{METAL}/v1alpha1", "kind": "Installation", "namespace": NS, "name": "web-1-x7k2p", "uid": INSTALL_UID}
ALICE_UID = "user-3f9a"
PERSON = {"metal.datumapis.com/requester": ALICE, "metal.datumapis.com/requester-uid": ALICE_UID, IMAGE_LABEL: "Debian 12",
          "metal.datumapis.com/reinstall": "false"}


def event(reason, *, annotations=None, related=True, reporter=PLATFORM, kind="Normal"):
    e = {"apiVersion": "v1", "kind": "Event", "metadata": {"name": "web-1.5d0c2e7a91b4f386", "namespace": NS},
         "involvedObject": MACHINE_REF, "reason": reason, "type": kind, "message": "A synthetic result.",
         "source": {"component": reporter}, "reportingComponent": reporter, "reportingInstance": reporter,
         "firstTimestamp": "2026-12-24T14:43:12Z", "lastTimestamp": "2026-12-24T14:43:12Z", "count": 1}
    if annotations is not None:
        e["metadata"]["annotations"] = annotations
    if related:
        e["related"] = INSTALL_REF
    return e


def links(*pairs):
    out = []
    for marker, ref in pairs:
        link = {"marker": marker, "kind": ref["kind"], "name": ref["name"]}
        for key in ("apiGroup", "namespace", "uid"):
            if key in ref:
                link[key] = ref[key]
        out.append(link)
    return out


ALICE_LINK = (ALICE, {"apiGroup": "iam.miloapis.com", "kind": "User", "name": ALICE_UID})
MACHINE_LINK = ("web-1", {"kind": "Machine", "namespace": NS, "name": "web-1", "uid": MACHINE_UID})


def te(name, e, rule=None, summary=None, no_match=False, expect_links=None):
    case = {"name": name, "policy": policy_name("Machine"), "event": e}
    if no_match:
        case["exp_no_match"] = True
    else:
        case["exp_policy"] = policy_name("Machine")
        case["exp_rule"] = rule
        case["exp_summary"] = summary
        case["exp_actor"] = {"type": "controller", "name": PLATFORM}
        if expect_links is not None:
            case["exp_links"] = links(*expect_links)
    tests.append(case)


te("Install succeeded", event("InstallSucceeded", annotations=PERSON), "install-succeeded",
   f"{ALICE} installed Debian 12 on web-1",
   expect_links=[ALICE_LINK, ("Debian 12", {"kind": "Installation", "namespace": NS, "name": "web-1-x7k2p", "uid": INSTALL_UID}), MACHINE_LINK])
te("Reinstall succeeded", event("InstallSucceeded", annotations=dict(PERSON, **{"metal.datumapis.com/reinstall": "true"})),
   "install-succeeded", f"{ALICE} reinstalled Debian 12 on web-1")
te("Install succeeded for a service account", event("InstallSucceeded", annotations=dict(PERSON, **{
    "metal.datumapis.com/requester": "deployer@project-a.identity.miloapis.com"})), "install-succeeded",
   "deployer@project-a.identity.miloapis.com installed Debian 12 on web-1")
te("Install succeeded for a requester without a UID", event("InstallSucceeded", annotations={
    "metal.datumapis.com/requester": ALICE, IMAGE_LABEL: "Debian 12"}), "install-succeeded", f"{ALICE} installed Debian 12 on web-1")
te("Install succeeded without annotations", event("InstallSucceeded"), "install-succeeded", "Datum installed OS on web-1")
te("Install succeeded with empty annotations", event("InstallSucceeded", annotations={}), "install-succeeded", "Datum installed OS on web-1")
te("Install succeeded without its Installation", event("InstallSucceeded", annotations=PERSON, related=False), "install-succeeded",
   f"{ALICE} installed Debian 12 on web-1", expect_links=[ALICE_LINK, MACHINE_LINK])
te("Install replaced", event("InstallReplaced", annotations=PERSON), "install-replaced", f"{ALICE} installed Debian 12 on web-1 · Replaced")
te("Reinstall replaced", event("InstallReplaced", annotations=dict(PERSON, **{"metal.datumapis.com/reinstall": "true"})),
   "install-replaced", f"{ALICE} reinstalled Debian 12 on web-1 · Replaced")
for reason, suffix, words in (("Failed", "failed", "Install failed"), ("NotAccepted", "not-accepted", "Install not accepted"),
                              ("NotConfirmed", "not-confirmed", "Install not confirmed"), ("Interrupted", "interrupted", "Install interrupted"),
                              ("Cancelled", "cancelled", "Install cancelled")):
    te(f"Install {words.lower()[8:]}", event(f"Install{reason}", annotations=PERSON, kind="Warning"), f"install-{suffix}",
       f"{ALICE} started a Debian 12 install on web-1 · {words}")
te("Install of an image whose label starts with a vowel failed", event("InstallFailed", annotations=dict(PERSON, **{IMAGE_LABEL: "Ubuntu 24.04"}),
   kind="Warning"), "install-failed", f"{ALICE} started an Ubuntu 24.04 install on web-1 · Install failed")
te("Reinstall failed", event("InstallFailed", annotations=dict(PERSON, **{"metal.datumapis.com/reinstall": "true"}), kind="Warning"),
   "install-failed", f"{ALICE} started a Debian 12 reinstall on web-1 · Install failed")
te("Install failed without annotations", event("InstallFailed", kind="Warning"), "install-failed",
   "Datum started an OS install on web-1 · Install failed")
te("Power set back", event("PowerReapplied", annotations={"metal.datumapis.com/power": "Off"}, related=False), "power-reapplied",
   "Datum set the power of web-1 back to Off")
te("Power set back without its setting", event("PowerReapplied", related=False), "power-reapplied",
   "Datum set the power of web-1 back to its setting")
te("Disks erased", event("DisksErased", annotations={"metal.datumapis.com/steps": "[]"}, related=False), "disks-erased",
   "Datum erased the disks of web-1", expect_links=[MACHINE_LINK])
te("Released", event("Released", related=False), "released", "Datum released web-1")
modern = {"apiVersion": "events.k8s.io/v1", "kind": "Event", "metadata": {"name": "web-1.5d0c2e7a91b4f386", "namespace": NS, "annotations": PERSON},
          "regarding": MACHINE_REF, "related": INSTALL_REF, "reason": "InstallSucceeded", "type": "Normal", "note": "A synthetic result.",
          "reportingController": PLATFORM, "reportingInstance": PLATFORM, "eventTime": "2026-12-24T14:43:12.000000Z", "action": "Install"}
te("Install succeeded, events.k8s.io shape", modern, "install-succeeded", f"{ALICE} installed Debian 12 on web-1")
te("Result from another reporter makes no entry", event("InstallSucceeded", annotations=PERSON, reporter="fleet.datumapis.com/coordinator"),
   no_match=True)
te("Result without a reporter makes no entry", dict(event("InstallSucceeded", annotations=PERSON), source={}, reportingComponent=""), no_match=True)
for reason in ("PowerApplied", "PowerPending", "LoginsRemoved", "Erasing", "Succeeded"):
    te(f"{reason} makes no entry", event(reason, related=False), no_match=True)

# No customer sentence names Fleet, an Installation, a location or a change
# reason.
for case in tests[customer_cases:]:
    said = case.get("exp_summary") or ""
    for word in ("Fleet", "web-1-install", "web-1-x7k2p", "us-central-1", REASON, "machine "):
        assert word not in said or said.startswith(FLEET_DOMAIN_PERSON), (case["name"], said)
SESSION, FLEET_CONTROL = "MachineManagementSession", "system:control@fleet.datumapis.com"
sspec = {"machineRef": {"name": "web-1"}, "profile": "Boot", "clientPublicKey": "ed25519:" + "A" * 43 + "=", "ttl": "15m"}
t("MachineManagementSession opened with generateName", SESSION, audit(SESSION, "create", None, user=CUST, resp=obj(SESSION, "web-1-x7k2p", sspec)),
  "open", f"{CUST} opened a boot-control BMC session web-1-x7k2p on machine web-1")
t("MachineManagementSession opened by name", SESSION, audit(SESSION, "create", "web-1-bmc", user=CUST, resp=obj(SESSION, "web-1-bmc", sspec)),
  "open", f"{CUST} opened a boot-control BMC session web-1-bmc on machine web-1")
t("MachineManagementSession opened, metadata level", SESSION, audit(SESSION, "create", "web-1-bmc", user=CUST),
  "create", f"{CUST} added BMC session web-1-bmc")
t("MachineManagementSession ready", SESSION, audit(SESSION, "update", "web-1-bmc", sub="status", user=FLEET_CONTROL,
  resp=obj(SESSION, "web-1-bmc", sspec, status={"phase": "Ready", "expiresAt": "2026-12-09T19:15:00Z"})),
  "ready", "BMC session web-1-bmc on machine web-1 is ready until 2026-12-09T19:15:00Z")
for outcome, words in (("Succeeded", "ended: ClosedByClient"), ("Failed", "failed: ClosedByClient"), ("Cancelled", "was cancelled: ClosedByClient")):
    t(f"MachineManagementSession ended {outcome}", SESSION, audit(SESSION, "update", "web-1-bmc", sub="status", user=FLEET_CONTROL,
      resp=obj(SESSION, "web-1-bmc", sspec, status={"phase": "Ended", "result": {"outcome": outcome, "reason": "ClosedByClient"}})),
      "ended", f"BMC session web-1-bmc on machine web-1 {words}")
t("MachineManagementSession ended without a reason", SESSION, audit(SESSION, "update", "web-1-bmc", sub="status", user=FLEET_CONTROL,
  resp=obj(SESSION, "web-1-bmc", sspec, status={"phase": "Ended", "result": {"outcome": "Succeeded"}})),
  "ended", "BMC session web-1-bmc on machine web-1 ended")
for phase in ("Pending", "Ending"):
    t(f"MachineManagementSession {phase} is not described", SESSION, audit(SESSION, "update", "web-1-bmc", sub="status", user=FLEET_CONTROL,
      resp=obj(SESSION, "web-1-bmc", sspec, status={"phase": phase})), no_match=True)
t("MachineManagementSession finalizer write by Fleet is not described", SESSION, audit(SESSION, "patch", "web-1-bmc", user=FLEET_CONTROL,
  resp=obj(SESSION, "web-1-bmc", sspec)), no_match=True)
t("MachineManagementSession closed", SESSION, audit(SESSION, "delete", "web-1-bmc", user=CUST), "delete", f"{CUST} deleted BMC session web-1-bmc")
t("MachineManagementSession changed", SESSION, audit(SESSION, "patch", "web-1-bmc", user=CUST), "update", f"{CUST} changed BMC session web-1-bmc")
negatives(SESSION, "web-1-bmc")


# ---- creates with generateName -------------------------------------------
for kind, word in [("MachineCapacity", "sale settings"), ("MachineAllocation", "allocation"),
                   ("DeviceCommissioningPlan", "qualification plan"), ("DeviceCommissioningPlanApproval", "qualification plan approval"),
                   ("DeviceCustody", "custody record"), ("CleaningPolicy", "cleaning policy"), ("MachineOffering", "offering"),
                   ("MachineOfferingAssignment", "access grant"), ("MachineProfile", "hardware profile"),
                   ("MachineClass", "machine class"),
                   ("MachineManagementSession", "BMC session"), ("AssetNote", "note")]:
    t(f"{kind} created with generateName", kind, audit(kind, "create", None, resp=obj(kind, "generated-x7k2p", {})),
      "create-generated", f"alice@example.com added {word} generated-x7k2p")
    t(f"{kind} created with generateName, metadata level", kind, audit(kind, "create", None), no_match=True)


for kind in PLURAL:
    for verb in ("patch", "update", "delete"):
        t(f"{kind} unnamed {verb}", kind, audit(kind, verb), no_match=True)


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
