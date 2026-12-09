// Physical ports and the logical interfaces a running network device reports
// on them. Inventory records ports: one per cage on the faceplate, plus the
// management port. The device reports interfaces: breakout lanes, port
// channels, VLAN interfaces. Interfaces are never recorded; each one finds
// its port by name when the page reads. See "Observed network port traffic"
// in docs/development/staff-inventory-ui.md.

/** Where an interface sits: the name of the physical port that carries it, and its breakout lane when the name gives one. */
export interface InterfacePlace { port: string; lane?: number }

/**
 * One network operating system's naming: the place an interface name gives,
 * `null` for a name it knows names no port, or `undefined` for a name it
 * does not know.
 */
export type NameRule = (name: string) => InterfacePlace | null | undefined;

/**
 * Arista EOS on a fixed switch. `Ethernet<N>/<L>` is lane L of the port
 * named `Ethernet<N>/1`; `Ethernet<N>` and `Management<N>` are each their
 * own port. Port channels, VLAN interfaces and loopbacks name no port.
 */
const eos: NameRule = name => {
  const lane = /^(Ethernet[1-9]\d*)\/([1-9]\d*)$/.exec(name);
  if (lane) return { port: `${lane[1]}/1`, lane: Number(lane[2]) };
  if (/^(?:Ethernet|Management)[1-9]\d*$/.test(name)) return { port: name };
  if (/^(?:Port-Channel|Vlan|Loopback)\d+$/.test(name)) return null;
  return undefined;
};

/**
 * The rule for each manufacturer, by canonical name compared without case.
 * Each further vendor adds its rule here, tested against names its devices
 * report.
 */
const RULES = new Map<string, NameRule>([['arista', eos], ['arista networks', eos]]);

/** The naming rule for a Device's manufacturer; none when the manufacturer is unknown or has no rule. */
export function nameRule(canonicalName: string | undefined): NameRule | undefined {
  return canonicalName === undefined ? undefined : RULES.get(canonicalName.trim().toLowerCase());
}

/** A network port: `typed` when the Device's device type lists it, which makes it a cage whatever its name. */
type Port = { id: string; name: string; typed?: boolean };
/** Names in the order a person counts them: Port-Channel2 before Port-Channel11. */
const byName = (a: string, b: string) => a.localeCompare(b, 'en', { numeric: true });

/** A port name two ports share belongs to neither. */
function byUniqueName<T extends Port>(ports: T[]) {
  const named = new Map<string, T | null>();
  for (const port of ports) named.set(port.name, named.has(port.name) ? null : port);
  return named;
}

/**
 * Splits a Device's network ports into physical ports and recorded lanes. A
 * port the device type lists is always physical. A recorded port the device
 * type does not list is a lane when the rule places it as a lane of another
 * physical port the Device has; that is a lane recorded as if it were
 * hardware. Every other port is physical. With no rule, every port is.
 */
export function physicalPorts<T extends Port>(ports: T[], rule: NameRule | undefined) {
  const named = byUniqueName(ports);
  const place = (port: T) => rule?.(port.name);
  const own = (port: T) => { const at = place(port); return port.typed || !at || at.port === port.name; };
  const physical: T[] = [];
  const lanes = new Map<string, { port: T; lane: number }>();
  for (const port of ports) {
    const at = own(port) ? undefined : place(port);
    const parent = at ? named.get(at.port) : undefined;
    if (at?.lane !== undefined && parent && own(parent)) lanes.set(port.id, { port: parent, lane: at.lane });
    else physical.push(port);
  }
  return { physical, lanes };
}

/** A reported interface on a physical port. */
export interface PortInterface { name: string; lane?: number }

/**
 * Groups reported interface names under the physical ports that carry them,
 * by id, in lane order. A name that is exactly one physical port's name is
 * that port, before any lane rule. Otherwise it belongs to the port the rule
 * places it on. A name the rule says names no port (a port channel, a VLAN
 * interface) never belongs to a port, whatever a component is called. Names
 * that reach no single port are `other`, sorted by name: they are shown with
 * the Device, never dropped.
 */
export function interfaceGroups(ports: Port[], interfaces: string[], rule: NameRule | undefined) {
  const named = byUniqueName(ports);
  const byPort = new Map<string, PortInterface[]>();
  const other: string[] = [];
  for (const name of new Set(interfaces)) {
    const place = rule?.(name);
    const exact = place === null ? undefined : named.get(name);
    const placed = place ? named.get(place.port) : undefined;
    const port = exact ?? (exact === null ? undefined : placed);
    if (!port) { other.push(name); continue; }
    const list = byPort.get(port.id) ?? [];
    list.push({ name, lane: place && port.name === place.port ? place.lane : undefined });
    byPort.set(port.id, list);
  }
  for (const list of byPort.values()) list.sort((a, b) => (a.lane ?? 0) - (b.lane ?? 0) || byName(a.name, b.name));
  return { byPort, other: other.sort(byName) };
}
