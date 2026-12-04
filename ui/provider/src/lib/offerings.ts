// What the Offerings tab reads and writes. Labels are for reading only:
// every write, key and link uses resource names.

import type { BadgeType } from '../components/status-badge';
import {
  CAPACITY_POOL_LABEL,
  DISPLAY_NAME_ANNOTATION,
  type Audience,
  type AssignmentState,
  type MachineOffering,
  type OfferingAssignment,
  type ProfileRestriction,
  type RawMachineOffering,
  type RawMachineOfferingAssignment,
} from '../types';

export const ALL_CONSUMERS_LABEL = 'All consumer projects';
/** The audience picker's value for every engaged consumer. Project names never contain it. */
export const ALL_CONSUMERS = '*';

export function audienceLabel(audience: Audience, projectLabel: (name: string) => string): string {
  return audience.kind === 'all' ? ALL_CONSUMERS_LABEL : projectLabel(audience.project);
}

/** The picker value an audience is written as. */
export function audienceValue(audience: Audience): string {
  return audience.kind === 'all' ? ALL_CONSUMERS : audience.project;
}

export function profileRestrictionLabel(profiles: ProfileRestriction): string {
  return profiles.mode === 'AllSupported' ? 'All' : profiles.profiles.join(', ');
}

export function offeringProfilesLabel(offering: Pick<MachineOffering, 'allowedProfiles' | 'customProfiles'>): string {
  const names = offering.allowedProfiles.join(', ') || 'None';
  return offering.customProfiles ? `${names} + custom` : names;
}

export function accessLabel(offering: Pick<MachineOffering, 'powerControl' | 'consoleModes'>): string {
  const parts = [offering.powerControl && 'Power', ...offering.consoleModes.map((mode) => `Console: ${mode}`)].filter(Boolean);
  return parts.join(' · ') || '—';
}

export interface AssignmentStatus {
  type: BadgeType;
  label: string;
  /** The tooltip: the condition's message, else its reason. */
  reason?: string;
}

/**
 * One badge for an assignment's evaluation and delivery, from the conditions
 * its status reconciler writes. Unreported or stale status is never read as
 * delivered.
 */
export function assignmentStatus(assignment: OfferingAssignment): AssignmentStatus {
  const { accepted, revoked, published, delivery, generation, observedGeneration } = assignment;
  const why = (c: { message?: string; reason?: string }) => c.message || c.reason;
  if (observedGeneration === undefined && accepted.state === 'Unknown' && published.state === 'Unknown') {
    return { type: 'muted', label: 'Not evaluated', reason: "Fleet hasn't evaluated this assignment yet." };
  }
  if (generation !== undefined && observedGeneration !== undefined && observedGeneration < generation) {
    return { type: 'muted', label: 'Updating', reason: "Fleet hasn't evaluated the latest change yet." };
  }
  if (accepted.state === 'False') return { type: 'danger', label: 'Rejected', reason: why(accepted) };
  if (revoked.state === 'True') return { type: assignment.state === 'Suspended' ? 'muted' : 'warning', label: 'Revoked', reason: why(revoked) };
  const counts = delivery ? ` · ${delivery.published}/${delivery.eligible}` : '';
  if (published.state === 'True') return { type: 'success', label: `Published${counts}`, reason: why(published) };
  if (published.state === 'False') {
    switch (published.reason) {
      case 'NoEligibleProjects':
        return { type: 'muted', label: 'No projects', reason: why(published) };
      case 'PublicationConflict':
        return { type: 'danger', label: `Conflict${counts}`, reason: why(published) };
      case 'Revoked':
        return { type: 'muted', label: 'Revoked', reason: why(published) };
      default:
        return { type: 'warning', label: `Pending${counts}`, reason: why(published) };
    }
  }
  return { type: 'muted', label: 'Unknown', reason: why(published) ?? 'Delivery is unknown.' };
}

/** Assignment names are derived from the offering and the audience, so the same grant can't be made twice by mistake. */
export function assignmentName(offering: string, audience: Audience): string {
  return audience.kind === 'all' ? `${offering}.all-consumers` : `${offering}.project.${audience.project}`;
}

export function audienceFromValue(value: string): Audience {
  return value === ALL_CONSUMERS ? { kind: 'all' } : { kind: 'project', project: value };
}

export function restriction(mode: ProfileRestriction['mode'], profiles: string[] = []): ProfileRestriction {
  return mode === 'Selected' ? { mode, profiles: [...new Set(profiles)] } : { mode: 'AllSupported' };
}

export function toRawAssignment(offering: string, audience: Audience, profiles: ProfileRestriction): RawMachineOfferingAssignment {
  return {
    metadata: { name: assignmentName(offering, audience) },
    spec: {
      machineOfferingRef: { name: offering },
      // Omitted means AllSupported.
      ...(profiles.mode === 'Selected' && { profiles: { mode: 'Selected', allowedProfiles: profiles.profiles.map((name) => ({ name })) } }),
      audience: audience.kind === 'all' ? { entitledProjects: { enabled: true } } : { projectRef: { name: audience.project } },
      state: 'Active',
    },
  };
}

/** A merge patch that changes only the profile restriction. AllSupported removes the field, which means the same. */
export function profilesPatch(profiles: ProfileRestriction) {
  return {
    spec: {
      profiles: profiles.mode === 'Selected' ? { mode: 'Selected', allowedProfiles: profiles.profiles.map((name) => ({ name })) } : null,
    },
  };
}

export function statePatch(state: AssignmentState) {
  return { spec: { state } };
}

export interface OfferingFormValues {
  name?: string;
  displayName?: string;
  allowedProfiles: string[];
  /** "<namespace>/<pool>", chosen from the pools that MachineCapacities carry. */
  capacity: string;
  powerControl?: boolean;
}

function capacitySelector(capacity: string) {
  const [namespace, pool] = capacity.split('/');
  return { namespace, pool };
}

/** A new offering. Custom profiles and console access stay off. */
export function toRawMachineOffering(values: OfferingFormValues & { name: string }): RawMachineOffering {
  const { namespace, pool } = capacitySelector(values.capacity);
  const displayName = values.displayName?.trim();
  return {
    metadata: { name: values.name, ...(displayName && { annotations: { [DISPLAY_NAME_ANNOTATION]: displayName } }) },
    spec: {
      profilePolicy: {
        allowedProfiles: values.allowedProfiles.map((name) => ({ name })),
        customProfiles: { enabled: false },
      },
      access: { consoleModes: [], powerControl: !!values.powerControl },
      capacity: {
        machineCapacities: { namespace, selector: { matchLabels: { [CAPACITY_POOL_LABEL]: pool } } },
      },
    },
  };
}

/** The pool an offering's form starts with, or undefined when it selects no pool. */
export function currentCapacity(offering: Pick<MachineOffering, 'capacityNamespace' | 'capacityPool'>): string | undefined {
  return offering.capacityNamespace && offering.capacityPool ? `${offering.capacityNamespace}/${offering.capacityPool}` : undefined;
}

/**
 * A merge patch for the fields the form edits, guarded by the version that
 * was read. Custom profiles and console modes are left as they are. The
 * selector is rewritten only when the pool changes, and then to exactly the
 * pool label.
 */
export function offeringPatch(offering: MachineOffering, values: OfferingFormValues) {
  const displayName = values.displayName?.trim() || undefined;
  const spec: Record<string, unknown> = {
    profilePolicy: { allowedProfiles: values.allowedProfiles.map((name) => ({ name })) },
    access: { powerControl: !!values.powerControl },
  };
  if (values.capacity !== currentCapacity(offering)) {
    const { namespace, pool } = capacitySelector(values.capacity);
    const cleared = Object.fromEntries(Object.keys(offering.selector?.matchLabels ?? {}).map((key) => [key, null]));
    spec.capacity = {
      machineCapacities: {
        namespace,
        selector: { matchLabels: { ...cleared, [CAPACITY_POOL_LABEL]: pool }, matchExpressions: null },
      },
    };
  }
  return {
    metadata: {
      resourceVersion: offering.resourceVersion,
      ...(displayName !== offering.displayName && { annotations: { [DISPLAY_NAME_ANNOTATION]: displayName ?? null } }),
    },
    spec,
  };
}

/** Assignments in reading order: by offering label, then all consumers before named projects, then by project label. */
export function sortAssignments(
  assignments: OfferingAssignment[],
  offeringLabel: (name: string) => string,
  projectLabel: (name: string) => string
): OfferingAssignment[] {
  const key = (a: OfferingAssignment) => (a.audience.kind === 'all' ? '' : projectLabel(a.audience.project));
  return [...assignments].sort(
    (a, b) => offeringLabel(a.offering).localeCompare(offeringLabel(b.offering)) || key(a).localeCompare(key(b)) || a.name.localeCompare(b.name)
  );
}
