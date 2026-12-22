// Short, human names for dense views (rack panels, port tiles, grouped
// cable lists, capacity rows). Generated record names stay out of these views;
// callers show the full record name only in a tooltip, a details disclosure or
// the record's own page. Labels are for reading only: writes, links, query keys
// and React keys keep using resource names.

import { isInventoryID } from './inventory-id';

/**
 * A record that may carry a human name. Inventory kinds record it in
 * `spec.displayName`; platform records (Projects, Organizations) in the
 * `kubernetes.io/display-name` annotation, or `kubernetes.io/description`.
 */
export interface Named { metadata: { name: string; annotations?: Record<string, string> }; spec?: { displayName?: string } }

/** The human name the record itself carries, or undefined. */
export function recordedName(record: Named): string | undefined {
  const annotations = record.metadata.annotations;
  return record.spec?.displayName?.trim() || annotations?.['kubernetes.io/display-name']?.trim() || annotations?.['kubernetes.io/description']?.trim() || undefined;
}

/** The display name, or the record name when no display name is recorded. */
export function displayLabel(record: Named): string {
  return recordedName(record) || record.metadata.name;
}

type Modelled = Named & { spec?: { identity?: { model?: string } } };

/**
 * The label for a view that shows no model beside it. A Device known only by
 * its inventory ID is named with its model ("EX-1U-C · k7m2x9q4ab"), since the
 * ID alone says nothing. Everything else reads as displayLabel().
 */
export function labelWithModel(record: Modelled): string {
  const label = displayLabel(record);
  const model = record.spec?.identity?.model?.trim();
  return model && label === record.metadata.name && isInventoryID(label) ? `${model} · ${label}` : label;
}

// Resource names that importers generate (`netbox-00000000000000000000295e`),
// and UIDs. They identify a record but mean nothing to a reader. The test
// applies to resource names only: a recorded display name is someone's choice
// (a twelve-digit asset number) and is used as given. One that merely repeats
// the resource name, as importers write it, is the resource name.
const GENERATED_NAME = /[0-9a-f]{12,}|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}/i;
export const isGeneratedName = (name: string) => GENERATED_NAME.test(name);

/**
 * The display name, or the resource name when it reads as a human name
 * (`pdu-a.rack-01.ex1`). Never a generated resource name: undefined when
 * there is none.
 */
export function humanName(record: Named): string | undefined {
  const recorded = chosenName(record);
  if (recorded) return recorded;
  return isGeneratedName(record.metadata.name) ? undefined : record.metadata.name;
}

// The recorded name, unless it only repeats the resource name.
function chosenName(record: Named): string | undefined {
  const recorded = recordedName(record);
  return recorded === record.metadata.name ? undefined : recorded;
}

/**
 * A MachineCapacity as people read it. Capacity records no name of its own,
 * and registered capacity is named from its slot, often an importer's
 * generated DeviceClaim name, so the server it
 * stands for names it: the Device's display name when the capacity records the
 * Device incarnation it was registered for and this Device is it, or that
 * Device's inventory ID when it has no display name. Otherwise
 * the capacity's own name when it reads as human, then the Device's, then the
 * capacity's name.
 */
export function capacityLabel(capacity: { name: string; device?: string; deviceUID?: string }, device?: Named & { metadata: { uid?: string } }): string {
  const sameDevice = !!device && !!capacity.deviceUID && device.metadata.name === capacity.device && device.metadata.uid === capacity.deviceUID;
  const recorded = sameDevice ? chosenName(device) : undefined;
  if (recorded) return recorded;
  // Not the capacity's own ID, which is its slot's.
  if (sameDevice && isInventoryID(device.metadata.name)) return device.metadata.name;
  for (const candidate of [capacity.name, capacity.device]) if (candidate && !isGeneratedName(candidate)) return candidate;
  return capacity.name;
}

/**
 * A server row's name: its Device, by capacityLabel. A planned slot's own
 * name only when no Device is recorded, since an import's slot name (an old
 * hostname) is not the Device's. A server known only by its ID is named with
 * its model (labelWithModel). `typed` is what staff type to confirm an
 * action on it: the ID alone.
 */
export function serverRowLabel(capacity: { name: string; device?: string; deviceUID?: string }, device?: Modelled & { metadata: { uid?: string } }, slot?: Named): { label: string; typed: string } {
  const typed = device || !slot ? capacityLabel(capacity, device) : displayLabel(slot);
  return { label: device && typed === device.metadata.name ? labelWithModel(device) : typed, typed };
}

/**
 * The labels more than one entry carries. Entries that share a label show
 * their resource name beside it (distinctLabel) so a reader can tell them
 * apart; the others show the label alone.
 */
export function collidingLabels(labels: Iterable<string>): Set<string> {
  const seen = new Set<string>();
  const colliding = new Set<string>();
  for (const label of labels) (seen.has(label) ? colliding : seen).add(label);
  return colliding;
}

/** The label, followed by the resource name when the label collides with another entry's. */
export function distinctLabel(label: string, name: string, colliding: Set<string>): string {
  return colliding.has(label) && label !== name ? `${label} · ${name}` : label;
}

const ABBREVIATIONS: [RegExp, string][] = [
  [/^Ethernet\s*/i, 'eth'],
  [/^Management\b\s*/i, 'mgmt'],
  [/^Serial console$/i, 'console'],
  [/^Outlet\s+/i, 'O'],
  [/^Front\s+/i, 'F'],
  [/^Rear\s+/i, 'R'],
];

/**
 * A condensed component name for a tile, e.g. "Ethernet 0" → "eth0",
 * "Outlet 3" → "O3", "Front 1" → "F1". Names with no known pattern are
 * returned unchanged. The full name always remains in the tile's accessible
 * name and pop-up card.
 */
export function condensedName(name: string): string {
  for (const [pattern, short] of ABBREVIATIONS) if (pattern.test(name)) return `${short}${name.replace(pattern, '')}`.trim();
  return name;
}

// Context helpers for detail pages: a row should not repeat what the page's
// header or breadcrumb already states. They only drop repeated words; they
// never invent or reorder identity. See "Page design rules" in
// docs/development/staff-inventory-ui.md.

const SEPARATOR = /^[\s·:/›>-]+/;

/**
 * Remove a leading `context` from `name`, with any separator after it.
 * Returns `name` unchanged when it does not start with the context or when
 * nothing would be left.
 */
export function withoutLeadingContext(name: string, context: string | undefined): string {
  if (!context) return name;
  if (!name.toLowerCase().startsWith(context.toLowerCase())) return name;
  const rest = name.slice(context.length);
  if (rest && !SEPARATOR.test(rest)) return name;
  const trimmed = rest.replace(SEPARATOR, '');
  return trimmed || name;
}

/** Drop parts that equal a name the page already states, and empty parts. */
export function withoutContext(parts: (string | undefined | false)[], context: (string | undefined)[]): string[] {
  const known = new Set(context.filter(Boolean).map(value => value!.toLowerCase()));
  return parts.filter((part): part is string => !!part && !known.has(part.toLowerCase()));
}

/**
 * The text every value in `values` shares, or undefined. Lets a group header
 * say a word once ("IEC C19") instead of on every row.
 */
export function sharedValue<T>(values: T[]): T | undefined {
  if (!values.length) return undefined;
  return values.every(value => value === values[0]) ? values[0] : undefined;
}
