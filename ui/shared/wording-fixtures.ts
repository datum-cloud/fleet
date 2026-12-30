// Shared by ui/consumer and ui/provider. Keep this file free of package
// imports: each plugin has its own node_modules, and a bare import here would
// not resolve from either. Only the components in ui/shared/ui import packages.

import type { Condition } from './conditions';
import type { Machine } from './fleet-api';
import { AWAITING_DELIVERY_REASON, RECLAIMED_REASON, type MachineWordKey } from './wording';

/**
 * The conditions that put a Machine in each machine word, with the
 * deletion flag. The shared wording test and each plugin's page test walk
 * this list, so a new word without a fixture fails both.
 */
export const MACHINE_WORD_FIXTURES: Record<MachineWordKey, { conditions: Condition[]; deleting?: boolean }> = {
  pending: { conditions: [] },
  waiting: {
    conditions: [
      { type: 'Accepted', status: 'True', reason: 'SyntheticFixtureAccepted' },
      { type: 'Bound', status: 'False', reason: 'InsufficientCapacity' },
    ],
  },
  'awaiting-delivery': {
    conditions: [
      { type: 'Accepted', status: 'True', reason: 'SyntheticFixtureAccepted' },
      { type: 'Bound', status: 'False', reason: AWAITING_DELIVERY_REASON },
    ],
  },
  preparing: {
    conditions: [
      { type: 'Accepted', status: 'True' },
      { type: 'Bound', status: 'True', reason: 'ExclusiveBinding' },
      { type: 'Ready', status: 'False', reason: 'NetworkPending' },
    ],
  },
  ready: {
    conditions: [
      { type: 'Accepted', status: 'True' },
      { type: 'Bound', status: 'True', reason: 'ExclusiveBinding' },
      { type: 'Ready', status: 'True', reason: 'PoweredOffHandoff' },
    ],
  },
  allocated: {
    conditions: [
      { type: 'Accepted', status: 'True' },
      { type: 'Bound', status: 'True', reason: 'ExclusiveBinding' },
      { type: 'Ready', status: 'False', reason: 'AllocationOnly' },
    ],
  },
  releasing: { conditions: [{ type: 'Ready', status: 'True' }], deleting: true },
  'release-unproven': { conditions: [{ type: 'Ready', status: 'False', reason: 'ReleaseUnproven' }], deleting: true },
  reclaimed: {
    conditions: [
      { type: 'Accepted', status: 'True' },
      { type: 'Bound', status: 'False', reason: RECLAIMED_REASON },
    ],
  },
  rejected: { conditions: [{ type: 'Accepted', status: 'False', reason: 'QuotaDenied' }] },
};

/** A synthetic Machine in the given machine word. */
export function fixtureMachine(key: MachineWordKey): Machine {
  const { conditions, deleting } = MACHINE_WORD_FIXTURES[key];
  return {
    metadata: { name: `m-${key}`, namespace: 'default', ...(deleting && { deletionTimestamp: '2026-12-08T00:00:00Z' }) },
    spec: { machineClassRef: { name: 'general' }, machineProfileRef: { name: 'm1-small' }, locationRef: { name: 'us-central-1' } },
    status: { conditions },
  };
}
