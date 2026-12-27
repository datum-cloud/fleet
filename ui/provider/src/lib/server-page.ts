// The staff Server page's content, worked out from records and Fleet's server
// summary (proposal §3 "The Server page", slice 6). Nothing here decides a
// server's stage or health: the summary does (server-status.ts). This file
// only lays the summary and the records out as the page's rows, so tests can
// check them without rendering.

import type { Device, ObservedNetworkInterface, PhysicalComponent, PhysicalRecord } from '../../../shared/fleet-api';
import { HOLDER_WORDS, RELEASED_FROM_WORDS, SERVER_PAGE, STAGES, type StageKey, type StageWords } from '../../../shared/wording';
import type { Inventory } from '../inventory';
import type { BindingPhase, MachineReclaim } from './capacity-state';
import { cableName, deviceConnections, interfaceAddresses, linkStateWords, peerName, type ConnectionLink } from './device-connections';
import { hostNics, linkState, speedWords, staleReason } from './device-discovery';
import { feedCapacity, ratingWords } from './power-capacity';
import { psuFeeds } from './power-paths';
import { serverDevice } from './device-capacity';
import { serverVerdict, type ServerVerdict, type VerdictInput } from './server-facets';
import type { RawServerStatus, ServerStage, ServerStateView } from './server-status';

const WORDS = SERVER_PAGE.hardware;

/**
 * Whether a Device gets the Server page: the Servers list's own test
 * (serverDevice), so a server reads the same on both pages. It is Go's
 * inventory IsServer, the Device's function else its hardware model's class,
 * plus a fallback for unclassified models (a BMC endpoint or a sale record)
 * that goes once every model is classified.
 */
export function isServerDevice(device: Device, types: PhysicalRecord[] | undefined, namedByCapacity = false): boolean {
  return !!serverDevice(device, types, namedByCapacity);
}

const STAGE_KEYS: Record<ServerStage, StageKey> = {
  Planned: 'planned', Received: 'received', Racked: 'racked', Reachable: 'reachable', Qualified: 'qualified',
  Offered: 'offered', InUse: 'in-use', Releasing: 'releasing', Retired: 'retired',
};

export interface LadderStep extends StageWords {
  /** Passed, the server's stage now, or not reached. Every step is 'unknown' without a summary. */
  state: 'passed' | 'current' | 'ahead' | 'unknown';
}

/** The nine stages with the summary's stage marked. Without a summary no stage is marked. */
export function ladder(stage: ServerStage | undefined): LadderStep[] {
  const current = stage ? STAGES.findIndex(step => step.key === STAGE_KEYS[stage]) : -1;
  return STAGES.map((step, index) => ({
    ...step,
    state: current < 0 ? 'unknown' : index < current ? 'passed' : index === current ? 'current' : 'ahead',
  }));
}

/** "4 min", "3 h", "2 days": a short age. */
export function ageWords(ms: number): string {
  if (!Number.isFinite(ms) || ms < 0) return '0 min';
  const minutes = Math.round(ms / 60_000);
  if (ms < 60_000) return `${Math.max(1, Math.round(ms / 1000))} s`;
  if (minutes < 60) return `${minutes} min`;
  const hours = Math.round(minutes / 60);
  return hours < 48 ? `${hours} h` : `${Math.round(hours / 24)} days`;
}

// ---- Who's using it ----

export interface WhoFacts {
  holder: string;
  /** The organization, when the project's host label names one. */
  customer?: string;
  project?: { name: string; label: string };
  /** Set while a release holds the server: what stands before the project it comes from, which is then no holder. */
  releasedFrom?: string;
  machine?: { namespace: string; name: string; project?: string };
  allocation?: string;
  reservedFor?: { name: string; label: string };
  /** Set when the summary is missing or stale: nothing here may be read as idle. */
  unknown?: string;
}

/**
 * The holder, project and customer from the summary. The host labels a
 * project "Organization / Project"; the organization part is the customer.
 * A stale or missing summary says who holds the server is unknown, never
 * "No one".
 */
export function whoFacts(status: RawServerStatus | undefined, state: ServerStateView, projectLabel: (name: string) => string): WhoFacts {
  const summary = status?.status;
  if (!summary || !state.current) return { holder: SERVER_PAGE.who.unknown, unknown: SERVER_PAGE.who.unknownReason };
  const held = summary.heldBy;
  const project = held.project ?? (held.consumerRef?.kind === 'Project' ? held.consumerRef.name : undefined);
  const split = (name: string) => {
    const label = projectLabel(name);
    const at = label.indexOf(' / ');
    return at > 0 ? { customer: label.slice(0, at), label: label.slice(at + 3) } : { label };
  };
  const projectWords = project ? split(project) : undefined;
  const reserved = summary.reservedFor?.kind === 'Project' ? summary.reservedFor.name : undefined;
  return {
    holder: HOLDER_WORDS[held.type]?.staff ?? held.type,
    ...(project && projectWords && (held.type === 'Release'
      ? { project: { name: project, label: projectLabel(project) }, releasedFrom: state.reclaiming ? RELEASED_FROM_WORDS.reclaimed : RELEASED_FROM_WORDS.released }
      : { ...(projectWords.customer && { customer: projectWords.customer }), project: { name: project, label: projectWords.label } })),
    ...(held.machine && { machine: { ...held.machine, ...(project && { project }) } }),
    ...(held.allocationPhase && { allocation: held.allocationPhase }),
    ...(reserved && { reservedFor: { name: reserved, label: projectLabel(reserved) } }),
  };
}

// ---- Hardware & cabling: uplinks ----

export interface UplinkRow {
  componentID: string;
  port: string;
  /** "leaf-a01 › swp3", or why no peer is known. */
  peer: string;
  /** The switch end, for its traffic, when a readable Device is cabled. */
  peerRef?: { namespace?: string; name: string; port: string };
  /** The Device link, when the peer is a readable Device. */
  peerDevice?: { namespace?: string; name: string };
  attention?: 'conflict' | 'none' | 'unavailable';
  speed: string;
  link: string;
  linkTone?: 'warning';
}

const mac = (value?: string) => (value ?? '').toLowerCase().replace(/[^0-9a-f]/g, '');

/** Every NIC the BMC reported, host and management, unless the reading came from another endpoint. */
function observedNics(device: Device): ObservedNetworkInterface[] {
  const inventory = device.status?.discovery?.inventory;
  if (!inventory || staleReason(inventory, device)) return [];
  return [...hostNics(device), ...(inventory.managers ?? []).flatMap(manager => manager.networkInterfaces ?? [])];
}

function peerWords(links: ConnectionLink[]): Pick<UplinkRow, 'peer' | 'peerRef' | 'peerDevice' | 'attention'> {
  if (!links.length || links.every(link => link.state === 'none')) return { peer: WORDS.notRecorded, attention: 'none' };
  if (links.some(link => link.state === 'conflict')) return { peer: linkStateWords.conflict, attention: 'conflict' };
  const link = links.find(item => item.state === 'cabled');
  const peer = link?.peer;
  if (!peer || peer.access !== 'readable') return { peer: linkStateWords.unavailable, attention: 'unavailable' };
  const port = peer.componentName ?? peer.componentID ?? '?';
  return {
    peer: `${peerName(peer)} › ${port}`,
    ...(peer.kind === 'Device' && peer.name && { peerRef: { name: peer.name, port }, peerDevice: { name: peer.name } }),
  };
}

/**
 * One row per recorded network port: its Cable peer, and the link and speed
 * the BMC last reported for the NIC with the port's recorded MAC address.
 * Undefined when Cables cannot be read, so the page says peers are unknown
 * rather than listing every port as uncabled.
 */
export function uplinkRows(device: Device, inventory: Inventory): UplinkRow[] | undefined {
  const connections = deviceConnections(device, inventory);
  if (connections.cableAccess === 'denied') return undefined;
  const macs = interfaceAddresses(device).byComponent;
  const nics = observedNics(device);
  return (device.spec.components ?? []).filter(component => component.type === 'NetworkPort').map(component => {
    const links = connections.links.filter(link => link.componentID === component.id);
    const address = mac(macs.get(component.id));
    const nic = address ? nics.find(item => mac(item.macAddress) === address) : undefined;
    const peer = peerWords(links);
    const namespace = device.metadata.namespace;
    const state = nic && linkState(nic);
    return {
      componentID: component.id,
      port: component.name,
      ...peer,
      ...(peer.peerRef && { peerRef: { ...peer.peerRef, namespace } }),
      ...(peer.peerDevice && { peerDevice: { ...peer.peerDevice, namespace } }),
      speed: speedWords(nic?.speedMbps) ?? WORDS.notReported,
      link: state?.label ?? WORDS.notReported,
      ...(state?.tone && { linkTone: 'warning' as const }),
    };
  });
}

// ---- A Device's ports, for the non-server Device page ----

export interface PortRow {
  componentID: string;
  port: string;
  type: PhysicalComponent['type'];
  /** "leaf-a01 › swp3", or why no peer is known. */
  peer: string;
  /** The peer record to link to, a Device or a PowerFeed, when it is readable. */
  peerRecord?: { kind: 'Device' | 'PowerFeed'; namespace?: string; name: string };
  attention?: 'conflict' | 'none' | 'unavailable';
  /** The Cable's own name, when one is recorded. */
  cable?: string;
  mac?: string;
}

/**
 * One row per recorded component of the given types, with what its Cable
 * reaches. Undefined when Cables cannot be read, so the page says peers are
 * unknown rather than listing every port as uncabled.
 */
export function portRows(device: Device, inventory: Inventory, types: PhysicalComponent['type'][]): PortRow[] | undefined {
  const connections = deviceConnections(device, inventory);
  if (connections.cableAccess === 'denied') return undefined;
  const macs = interfaceAddresses(device).byComponent;
  const namespace = device.metadata.namespace;
  return (device.spec.components ?? []).filter(component => types.includes(component.type)).map(component => {
    const links = connections.links.filter(link => link.componentID === component.id);
    const peer = peerWords(links);
    const cabled = peer.attention ? undefined : links.find(link => link.state === 'cabled');
    const far = cabled?.peer;
    return {
      componentID: component.id,
      port: component.name,
      type: component.type,
      peer: peer.peer,
      ...(peer.attention && { attention: peer.attention }),
      ...(far?.name && (far.kind === 'Device' || far.kind === 'PowerFeed') && { peerRecord: { kind: far.kind, namespace, name: far.name } }),
      ...(cabled?.cable && { cable: cableName(cabled.cable) }),
      ...(macs.get(component.id) && { mac: macs.get(component.id) }),
    };
  });
}

// ---- Hardware & cabling: power ----

export interface PowerRow {
  componentID: string;
  psu: string;
  feed: string;
  feedRef?: { namespace?: string; name: string };
  outlet: string;
  rated: string;
}

/** One row per PSU: the feed its recorded path reaches, the PDU outlet on the way, and the feed's rating. */
export function powerRows(device: Device, inventory: Inventory): PowerRow[] | undefined {
  const psus = psuFeeds(device, inventory);
  if (!psus) return undefined;
  const namespace = device.metadata.namespace;
  return psus.map(psu => {
    const feed = psu.feed && inventory.physical.find(record => record.kind === 'PowerFeed' && record.metadata.namespace === namespace && record.metadata.name === psu.feed!.name) as PhysicalRecord | undefined;
    return {
      componentID: psu.componentID,
      psu: psu.name,
      feed: psu.feed?.label ?? psu.unknown ?? WORDS.notRecorded,
      ...(psu.feed && { feedRef: { namespace, name: psu.feed.name } }),
      outlet: psu.via ? `${psu.via.label} › ${psu.via.outlet}` : WORDS.notRecorded,
      rated: feed ? ratingWords(feedCapacity(feed.spec.supply)) : WORDS.notRecorded,
    };
  });
}

// ---- Hardware & cabling: firmware ----

export interface FirmwareRow { part: string; version: string; source?: string }

/**
 * The versions Fleet records today: each BMC manager's firmware and each
 * drive's, from discovery. BIOS, NIC and controller versions are not read
 * yet (slice RF3), so they are named and read Not recorded.
 */
export function firmwareRows(device: Device, now: number): FirmwareRow[] {
  const inventory = device.status?.discovery?.inventory;
  const fresh = inventory && !staleReason(inventory, device);
  const source = inventory && fresh ? WORDS.readAgo(ageWords(now - Date.parse(inventory.observedAt))) : undefined;
  const managers = fresh ? inventory!.managers ?? [] : [];
  const drives = fresh ? (inventory!.systems ?? []).flatMap(system => system.storage?.drives ?? []) : [];
  const rows: FirmwareRow[] = managers.length
    ? managers.map(manager => ({ part: managers.length > 1 ? `${WORDS.bmcFirmware} ${manager.id}` : WORDS.bmcFirmware, version: manager.firmwareVersion ?? WORDS.notReported, source }))
    : [{ part: WORDS.bmcFirmware, version: WORDS.notRecorded }];
  for (const drive of drives) rows.push({ part: WORDS.drive(drive.id), version: drive.firmware ?? WORDS.notReported, source });
  rows.push({ part: WORDS.bios, version: WORDS.notRecorded }, { part: WORDS.nic, version: WORDS.notRecorded });
  return rows;
}

// ---- What the records say, while the summary is missing ----

/**
 * What the page's own records answer when Fleet's server summary is missing,
 * old or unreadable: the stage the evidence reaches, the sale settings, who
 * holds the server and whether it passed qualification. It follows the
 * projector's stage rules (internal/serverstatus/verdict.go, stageOf and
 * evidenceStage) on the same records, so it agrees with the summary once
 * one is written. Health and the next step stay with the summary.
 */
export interface RecordView {
  stage: ServerStage;
  /** Absent with no sale record. */
  sale?: { name?: string; forSale: boolean; pool?: string; location?: string; reservedFor?: string };
  /** Absent when allocations could not be read. */
  holder?: 'None' | 'Customer' | 'Release' | 'Retired';
  /** The bound Machine, and what stands before its project while a release holds the server (releasedFrom). */
  machine?: { namespace?: string; name: string; project?: string; releasedFrom?: string };
  qualification?: 'passed' | 'failed' | 'not-qualified';
}

/**
 * What stands before the project of a server's Machine while Fleet releases the
 * server or takes it back, as the summary reads it (holderOf in
 * internal/serverstatus/verdict.go). Undefined while the Machine still holds it.
 */
export const releasedFrom = (capacity: { machinePhase?: BindingPhase; machineReclaim?: MachineReclaim }): string | undefined =>
  capacity.machineReclaim === 'releasing' ? RELEASED_FROM_WORDS.reclaimed : capacity.machinePhase === 'Releasing' ? RELEASED_FROM_WORDS.released : undefined;

/** The sale record fields the record view reads (MachineCapacity, bound to its allocation). */
export interface CapacityRecord {
  name?: string;
  allocationPolicy?: string;
  pool?: string;
  location?: string;
  reservedFor?: string;
  machine?: string;
  machineNamespace?: string;
  machineProject?: string;
  machinePhase?: 'Pending' | 'Active' | 'Releasing';
  machineReclaim?: MachineReclaim;
  bindingUnknown?: boolean;
  prepared?: { state: string; reason?: string };
}

const isTrue = (device: Device, type: string) => device.status?.conditions?.some(c => c.type === type && c.status === 'True');

export function recordView(device: Device, capacity?: CapacityRecord): RecordView {
  const lifecycle = device.spec.lifecycle;
  const prepared = capacity?.prepared;
  const qualification = !prepared ? undefined
    : prepared.state === 'True' ? 'passed' as const
      : prepared.state === 'False' && prepared.reason === 'CommissioningFailed' ? 'failed' as const
        : prepared.state === 'False' ? 'not-qualified' as const : undefined;
  // With no sale record no allocation can name the server, so no one holds it.
  const holder = !capacity ? (lifecycle === 'Retired' ? 'Retired' as const : 'None' as const)
    : capacity.bindingUnknown ? undefined
    : lifecycle === 'Retired' ? 'Retired' as const
      : releasedFrom(capacity) ? 'Release' as const
        : capacity.machine ? 'Customer' as const : 'None' as const;
  const forSale = capacity?.allocationPolicy === 'Enabled';
  const stage: ServerStage = lifecycle && lifecycle !== 'Active' ? 'Retired'
    : capacity && releasedFrom(capacity) ? 'Releasing'
      : capacity?.machine ? 'InUse'
        : qualification === 'passed' && forSale && capacity?.location ? 'Offered'
          : qualification === 'passed' ? 'Qualified'
            : isTrue(device, 'Discovered') && isTrue(device, 'Authenticated') ? 'Reachable'
              : device.spec.reportedPlacement?.rackRef ? 'Racked'
                : device.spec.identity.serial || device.spec.identity.systemUUID ? 'Received' : 'Planned';
  return {
    stage,
    ...(capacity && { sale: { ...(capacity.name && { name: capacity.name }), forSale, ...(capacity.pool && { pool: capacity.pool }), ...(capacity.location && { location: capacity.location }), ...(capacity.reservedFor && { reservedFor: capacity.reservedFor }) } }),
    ...(holder && { holder }),
    ...(capacity?.machine && { machine: { namespace: capacity.machineNamespace, name: capacity.machine, project: capacity.machineProject, ...(releasedFrom(capacity) && { releasedFrom: releasedFrom(capacity) }) } }),
    ...(qualification && { qualification }),
  };
}

/**
 * A server's verdict on every page that lists it (the Servers list, the rack
 * elevation): Fleet's summary as serverState reads it, with the records'
 * stage and holder while that summary is not current. One function, so a
 * server never reads one stage on the list and another on its rack.
 */
export function deviceVerdict(state: VerdictInput['state'], device: Device, capacity?: CapacityRecord): ServerVerdict {
  return serverVerdict({ state, records: recordView(device, capacity) });
}
