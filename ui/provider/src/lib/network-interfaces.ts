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
type NameRule = (name: string) => InterfacePlace | null | undefined;

/**
 * Arista EOS. `Ethernet<N>/<L>` is lane L of the port named `Ethernet<N>/1`;
 * `Ethernet<N>` and `Management<N>` are each their own port. Port channels,
 * VLAN interfaces and loopbacks name no port.
 */
const eos: NameRule = name => {
  const lane = /^(Ethernet[1-9]\d*)\/([1-9]\d*)$/.exec(name);
  if (lane) return { port: `${lane[1]}/1`, lane: Number(lane[2]) };
  if (/^(?:Ethernet|Management)[1-9]\d*$/.test(name)) return { port: name };
  if (/^(?:Port-Channel|Vlan|Loopback)\d+$/.test(name)) return null;
  return undefined;
};

/** The rules in the order they are tried. Each further vendor adds its rule here, tested against names its devices report. */
const rules: NameRule[] = [eos];

/** The place a reported interface name gives; `null` when a rule says it names no port, `undefined` when no rule knows it. */
export function interfacePlace(name: string): InterfacePlace | null | undefined {
  for (const rule of rules) {
    const place = rule(name);
    if (place !== undefined) return place;
  }
  return undefined;
}

type Port = { id: string; name: string };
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
 * recorded port whose name the rule places as a lane of another port the
 * Device has is that port's lane, not a port of its own. Every other port is
 * physical, including one whose name no rule recognises.
 */
export function physicalPorts<T extends Port>(ports: T[]) {
  const named = byUniqueName(ports);
  const physical: T[] = [];
  const lanes = new Map<string, { port: T; lane: number }>();
  for (const port of ports) {
    const place = interfacePlace(port.name);
    const parent = place && place.port !== port.name ? named.get(place.port) : undefined;
    if (parent && place?.lane !== undefined) lanes.set(port.id, { port: parent, lane: place.lane });
    else physical.push(port);
  }
  return { physical, lanes };
}

/** A reported interface on a physical port. */
export interface PortInterface { name: string; lane?: number }

/**
 * Groups reported interface names under the physical ports that carry them,
 * by id, in lane order. A name belongs to the port the rule places it on, or
 * else to the port of the same name; a name a rule says names no port (a
 * port channel, a VLAN interface) never belongs to a port, whatever a
 * recorded component is called. Names that reach no single port are
 * `other`, sorted by name: they are shown with the Device, never dropped.
 */
export function interfaceGroups(ports: Port[], interfaces: string[]) {
  const named = byUniqueName(ports);
  const byPort = new Map<string, PortInterface[]>();
  const other: string[] = [];
  for (const name of new Set(interfaces)) {
    const place = interfacePlace(name);
    const port = place === null ? undefined : (place && named.get(place.port)) || named.get(name);
    if (!port) { other.push(name); continue; }
    const list = byPort.get(port.id) ?? [];
    list.push({ name, lane: place && named.get(place.port) ? place.lane : undefined });
    byPort.set(port.id, list);
  }
  for (const list of byPort.values()) list.sort((a, b) => (a.lane ?? 0) - (b.lane ?? 0) || byName(a.name, b.name));
  return { byPort, other: other.sort(byName) };
}
