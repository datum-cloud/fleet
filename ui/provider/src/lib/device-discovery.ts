// What BMC discovery wrote to Device.status, shaped for the Device page.
// Discovery is the only writer of status (internal/bmcdiscovery); this module
// only reads it. The comparisons mirror internal/bmcdiscovery/status.go so the
// page marks the same fields the IdentityMatched condition does.
import type { Condition } from '../../../shared/conditions';
import type { Device, ObservedNetworkInterface, ObservedSystem } from '../../../shared/fleet-api';

export type Tone = 'danger' | 'warning' | undefined;

/** The five Device status conditions, in the order discovery evaluates them. */
export const DISCOVERY_CONDITIONS = [
  { type: 'Reachable', word: 'Reachable' },
  { type: 'Authenticated', word: 'Auth' },
  { type: 'Discovered', word: 'Inventory' },
  { type: 'IdentityMatched', word: 'Identity' },
  { type: 'PublicKeyUnique', word: 'Key unique' },
] as const;

export interface ConditionChip {
  type: string;
  word: string;
  status: Condition['status'];
  tone: Tone;
  /** "Reachable: False · ConnectFailed · no TLS handshake completed …" */
  reason: string;
}

/** True when discovery has written anything for this Device. */
export const discovered = (device: Device) => !!device.status?.discovery || !!device.status?.conditions?.length;

const find = (device: Device, type: string) => device.status?.conditions?.find(condition => condition.type === type);

/** One chip per condition. False is red, Unknown (or absent) amber, True plain. */
export function conditionChips(device: Device): ConditionChip[] {
  return DISCOVERY_CONDITIONS.map(({ type, word }) => {
    const condition = find(device, type);
    const status = condition?.status ?? 'Unknown';
    const reason = [`${type}: ${status}`, condition ? condition.reason : 'not reported', condition?.message].filter(Boolean).join(' · ');
    return { type, word, status, tone: status === 'False' ? 'danger' : status === 'Unknown' ? 'warning' : undefined, reason };
  });
}

/** Why discovery of a Device fails, in plain words, with what staff do about it. */
export interface DiscoveryProblem {
  label: string;
  /** One plain sentence. */
  reason: string;
  next: string;
}

/**
 * The first failing discovery condition in discovery order, as one cause.
 * The Device page's header chip and a server's capacity state both name a
 * failed discovery with this, so every screen says the same thing.
 */
export function discoveryProblem(device: Device): DiscoveryProblem | undefined {
  const failed = DISCOVERY_CONDITIONS.find(({ type }) => find(device, type)?.status === 'False');
  if (!failed) return undefined;
  const reason = find(device, failed.type)?.reason;
  switch (failed.type) {
    case 'Reachable': return { label: 'BMC unreachable', reason: "Fleet cannot reach the server's management controller.", next: 'Check the BMC address and its network' };
    case 'Authenticated':
      if (reason === 'PinNotApproved') return { label: 'BMC key not approved', reason: "The management controller's TLS key has not been approved.", next: 'Approve the BMC key' };
      if (reason === 'PinMismatch') return { label: 'BMC key changed', reason: "The management controller's TLS key no longer matches the approved key.", next: 'Check the server, then approve its new key' };
      return { label: 'BMC auth failed', reason: 'Fleet could not sign in to the management controller.', next: 'Check the BMC credentials' };
    case 'Discovered': return { label: 'BMC not read', reason: 'Fleet signed in but could not read the hardware inventory.', next: 'Retry discovery' };
    case 'IdentityMatched': return { label: 'Identity mismatch', reason: 'The hardware reports a different serial, model or system UUID than its record.', next: 'Correct the record or check the hardware' };
    default: return { label: 'BMC key shared', reason: 'Another Device reports the same management controller key.', next: 'Resolve the duplicate BMC key' };
  }
}

/**
 * How old discovery may be for Fleet to count it current: custody's
 * DefaultDiscoveryMaxAge (internal/custody/coordinator.go), twice BMC
 * discovery's default interval. A deployment may configure another age.
 */
export const DISCOVERY_MAX_AGE_MS = 2 * 3_600_000;

const ageWords = (ms: number) => ms < 3_600_000 ? `${Math.max(1, Math.round(ms / 60_000))} min` : ms < 2 * 86_400_000 ? `${Math.floor(ms / 3_600_000)} h` : `${Math.floor(ms / 86_400_000)} d`;

/**
 * Why discovery that did not fail is still not current: identity matched at
 * the current generation, a hardware read within DISCOVERY_MAX_AGE_MS, and
 * the BMC key recorded at the current endpoint. Undefined when it is current.
 * Fleet's capacity projector applies the same rule (DiscoveryCurrent in
 * internal/custody/coordinator.go) except that it also accepts a match from
 * before an edit to spec.addresses alone, by a digest of the spec it does
 * not port here. Discovery reconciles on that edit and moves the match to the
 * new generation within seconds, so this rule lags it only that long.
 */
export function discoveryStale(device: Device, now = Date.now()): DiscoveryProblem | undefined {
  if (!device.spec.bmc?.endpoint || !device.spec.identity.systemUUID) {
    return { label: 'BMC not recorded', reason: 'The Device records no BMC endpoint or system UUID.', next: 'Record its BMC endpoint and system UUID' };
  }
  const matched = find(device, 'IdentityMatched');
  const generation = device.metadata.generation;
  if (matched?.status !== 'True' || (generation !== undefined && matched.observedGeneration !== undefined && matched.observedGeneration !== generation)) {
    return { label: 'Identity not checked', reason: 'Discovery has not matched the hardware to this version of the record.', next: 'Retry discovery' };
  }
  const read = device.status?.discovery?.inventory;
  const at = Date.parse(read?.observedAt ?? '');
  if (!read || !Number.isFinite(at)) return { label: 'BMC not read', reason: 'Fleet has no hardware read from the management controller.', next: 'Retry discovery' };
  if (now - at > DISCOVERY_MAX_AGE_MS) {
    return { label: `BMC read ${ageWords(now - at)} ago`, reason: `The last hardware read was ${ageWords(now - at)} ago; Fleet needs one from the last ${ageWords(DISCOVERY_MAX_AGE_MS)}.`, next: 'Retry discovery' };
  }
  const tls = device.status?.discovery?.tls;
  if (!tls?.publicKeySHA256 || tls.endpoint !== device.spec.bmc.endpoint) {
    return { label: 'BMC key not recorded', reason: 'Discovery has not recorded the BMC key at the current endpoint.', next: 'Retry discovery' };
  }
  return undefined;
}

/**
 * The one header chip: the first failing condition in discovery order, else
 * the first unknown one, else stale evidence by Fleet's rule, else "BMC ✓".
 * Undefined before discovery has run.
 */
export function bmcChip(device: Device, now = Date.now()): { label: string; tone: Tone; reason: string } | undefined {
  if (!discovered(device)) return undefined;
  const chips = conditionChips(device);
  const failed = chips.find(chip => chip.tone === 'danger');
  const problem = discoveryProblem(device);
  if (failed && problem) return { label: problem.label, tone: 'danger', reason: `${problem.reason} Next: ${problem.next}.\n${failed.reason}` };
  const unknown = chips.find(chip => chip.tone === 'warning');
  if (unknown) return { label: 'BMC ?', tone: 'warning', reason: unknown.reason };
  const stale = discoveryStale(device, now);
  if (stale) return { label: stale.label, tone: 'warning', reason: `${stale.reason} Next: ${stale.next}.` };
  return { label: 'BMC ✓', tone: undefined, reason: chips.map(chip => chip.reason).join('\n') };
}

/**
 * Whether the observed TLS key is approved as the credential pin. Only the
 * Authenticated condition says so: True means the pinned connection worked.
 */
export function keyApproval(device: Device): { label: string; tone: Tone; reason: string } | undefined {
  const condition = find(device, 'Authenticated');
  if (!condition) return undefined;
  const reason = [condition.reason, condition.message].filter(Boolean).join(' · ');
  if (condition.status === 'True') return { label: 'Approved', tone: undefined, reason };
  if (condition.reason === 'PinNotApproved') return { label: 'Not approved', tone: 'warning', reason };
  if (condition.reason === 'PinMismatch') return { label: 'Does not match the approved key', tone: 'danger', reason };
  return undefined;
}

const DAY = 86_400_000;

/** TLS certificate expiry: red once expired, amber within 30 days. */
export function tlsExpiry(notAfter: string | undefined, now: number): { label: string; tone: Tone; title: string } | undefined {
  const at = notAfter ? Date.parse(notAfter) : NaN;
  if (!Number.isFinite(at)) return undefined;
  const days = Math.floor((at - now) / DAY);
  const date = notAfter!.slice(0, 10);
  if (at <= now) return { label: `Expired ${date}`, tone: 'danger', title: notAfter! };
  if (at - now <= 30 * DAY) return { label: `${date} · ${days < 1 ? 'under a day' : `${days} d`}`, tone: 'warning', title: `Expires ${notAfter}` };
  return { label: date, tone: undefined, title: `Expires ${notAfter}` };
}

/** "3f9a1c2e…77ab": the start and end of a fingerprint. */
export const shortFingerprint = (value: string) => value.length > 16 ? `${value.slice(0, 8)}…${value.slice(-4)}` : value;

const POWER_WORDS: Record<string, string> = { On: 'On', Off: 'Off', PoweringOn: 'Starting', PoweringOff: 'Stopping', Paused: 'Paused' };
export const powerWord = (state?: string) => state ? POWER_WORDS[state] ?? state : undefined;

/**
 * Why a power state read or proven at `observedAt` may no longer hold: it is
 * older than DISCOVERY_MAX_AGE_MS, past which the manager reports a Machine's
 * power as Unknown (internal/manager/power.go). Undefined at the limit or
 * within it, and before any read.
 */
export function powerReadOld(observedAt: string | undefined, now: number): string | undefined {
  const age = now - Date.parse(observedAt ?? '');
  return age > DISCOVERY_MAX_AGE_MS ? `Power was last read ${ageWords(age)} ago, over the ${ageWords(DISCOVERY_MAX_AGE_MS)} limit, so it may have changed` : undefined;
}

/** Redfish LinkStatus as a word, amber unless the link is up. */
export function linkState(nic: ObservedNetworkInterface): { label: string; tone: Tone } {
  const status = nic.linkStatus ?? '';
  if (/^(linkup|up)$/i.test(status)) return { label: 'Up', tone: undefined };
  if (/^(linkdown|down)$/i.test(status)) return { label: 'Down', tone: 'warning' };
  if (/^nolink$/i.test(status)) return { label: 'No link', tone: 'warning' };
  return { label: status || 'Not reported', tone: 'warning' };
}

export const speedWords = (mbps?: number) => !mbps ? undefined : mbps >= 1000 ? `${mbps / 1000} Gb/s` : `${mbps} Mb/s`;

// ---- Identity: expected (spec) next to observed (discovery) ----

const normalize = (value?: string) => (value ?? '').toLowerCase().split(/\s+/).filter(Boolean).join(' ');
/** A vendor family prefix is allowed on either side, as in modelMatches. */
const modelMatches = (expected?: string, observed?: string) => {
  const e = normalize(expected), o = normalize(observed);
  return e === o || (!!e && o.endsWith(` ${e}`)) || (!!o && e.endsWith(` ${o}`));
};
/** Some vendors report the chassis service tag as the SKU, as in serialMatches. */
const serialMatches = (expected: string | undefined, system: ObservedSystem) => {
  const e = normalize(expected);
  return !!e && (e === normalize(system.serialNumber) || e === normalize(system.sku));
};

/**
 * The System discovery compares with spec: the one reporting the spec system
 * UUID, else the spec serial, else the only System. Undefined when none or
 * more than one could be this Device.
 */
export function comparedSystem(device: Device): ObservedSystem | undefined {
  const systems = device.status?.discovery?.inventory?.systems ?? [];
  const want = device.spec.identity;
  const candidates = want.systemUUID ? systems.filter(system => system.uuid === want.systemUUID)
    : want.serial ? systems.filter(system => serialMatches(want.serial, system))
      : systems;
  if (candidates.length === 1) return candidates[0];
  return systems.length === 1 ? systems[0] : undefined;
}

/**
 * Why an observation can't be compared with spec: it was read from an endpoint
 * other than spec.bmc.endpoint, or spec records no endpoint. Discovery reports
 * IdentityMatched Unknown with reason StaleObservation then, so the page marks
 * nothing as a disagreement.
 */
export function staleReason(observation: { endpoint: string } | undefined, device: Device): string | undefined {
  const expected = device.spec.bmc?.endpoint;
  if (!observation || observation.endpoint === expected) return undefined;
  return `Read from ${observation.endpoint}; spec.bmc.endpoint is ${expected ?? 'not set'}`;
}

export interface IdentityRow {
  field: string;
  expected?: string;
  observed?: string;
  /** Set when the two disagree; the reason is the tooltip. */
  mismatch?: string;
  /** Set when the observation came from another endpoint: nothing is compared, and the reason is the tooltip. */
  stale?: string;
}

const FIELD_REASON: Record<string, string> = { SerialMismatch: 'Serial', ModelMismatch: 'Model', SystemUUIDMismatch: 'System UUID' };

/**
 * Serial, model, manufacturer, system UUID and SKU. Power is the header's. A field is red when
 * IdentityMatched names it in a False reason, or when the two values differ by
 * the rule discovery uses. Manufacturer is shown but not compared, as in
 * discovery. Rows with neither value are left out.
 */
export function identityRows(device: Device): IdentityRow[] {
  const system = comparedSystem(device);
  if (!system) return [];
  const want = device.spec.identity;
  const matched = find(device, 'IdentityMatched');
  const flagged = matched?.status === 'False' && matched.reason ? FIELD_REASON[matched.reason] : undefined;
  const stale = staleReason(device.status?.discovery?.inventory, device);
  const differs = (field: string, expected: string | undefined, observed: string | undefined, same: boolean) => {
    if (flagged === field) return matched?.message ?? matched?.reason;
    if (stale) return undefined;
    if (!expected || same) return undefined;
    return observed ? `Discovery reports ${observed}; spec records ${expected}` : `Discovery reports no ${field.toLowerCase()}; spec records ${expected}`;
  };
  const rows: IdentityRow[] = [
    { field: 'Serial', expected: want.serial, observed: system.serialNumber, mismatch: differs('Serial', want.serial, system.serialNumber, serialMatches(want.serial, system)) },
    { field: 'Model', expected: want.model, observed: system.model, mismatch: differs('Model', want.model, system.model, modelMatches(want.model, system.model)) },
    { field: 'Manufacturer', expected: want.manufacturer, observed: system.manufacturer },
    { field: 'System UUID', expected: want.systemUUID, observed: system.uuid, mismatch: differs('System UUID', want.systemUUID, system.uuid, want.systemUUID === system.uuid) },
    { field: 'SKU', observed: system.sku },
  ];
  return rows.filter(row => row.expected || row.observed).map(row => stale && row.observed ? { ...row, stale } : row);
}

// ---- MAC addresses ----

const mac = (value?: string) => (value ?? '').toLowerCase().replace(/[^0-9a-f]/g, '');

/** Host NICs: the compared System's, or every System's when none is singled out. */
export function hostNics(device: Device): (ObservedNetworkInterface & { system?: string })[] {
  const systems = device.status?.discovery?.inventory?.systems ?? [];
  const system = comparedSystem(device);
  if (system) return system.networkInterfaces ?? [];
  return systems.flatMap(item => (item.networkInterfaces ?? []).map(nic => ({ ...nic, system: item.id })));
}

/**
 * Spec interfaces whose MAC no host NIC reports, keyed by interface name, with
 * the reason. Empty before an inventory read, so nothing is marked unobserved
 * until discovery has looked.
 */
export function unobservedMacs(device: Device): Map<string, string> {
  const out = new Map<string, string>();
  const inventory = device.status?.discovery?.inventory;
  if (!inventory || staleReason(inventory, device)) return out;
  const seen = new Set(hostNics(device).map(nic => mac(nic.macAddress)).filter(Boolean));
  for (const iface of device.spec.interfaces ?? []) if (iface.macAddress && !seen.has(mac(iface.macAddress))) out.set(iface.name, 'No host NIC reports this MAC address');
  return out;
}

/** The spec interface names recording an observed MAC address. Matching is by address only, never by name. */
export function specNamesFor(device: Device, macAddress?: string): string[] {
  const key = mac(macAddress);
  return key ? (device.spec.interfaces ?? []).filter(iface => mac(iface.macAddress) === key).map(iface => iface.name) : [];
}
