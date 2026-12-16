// Server summaries for tests, shaped as Fleet's projector writes them.
import type { RawServerStatus, ServerHealth, ServerStage } from '../lib/server-status';
import { serverState } from '../lib/server-status';

type Status = NonNullable<RawServerStatus['status']>;

/** A fresh summary for a sale record, in the provider namespace unless one is given. */
export function summary(capacity: { name: string; namespace?: string; device?: string }, status: Partial<Status> & { stage: ServerStage; health?: ServerHealth }, now = Date.now()): RawServerStatus {
  const device = capacity.device ?? capacity.name;
  return {
    apiVersion: 'fleet.datumapis.com/v1alpha1',
    kind: 'ServerStatus',
    metadata: { name: device, namespace: capacity.namespace ?? 'default' },
    status: {
      displayName: device,
      deviceRef: { name: device },
      machineCapacityRef: { name: capacity.name },
      health: 'OK',
      heldBy: { type: 'None', summary: 'No one' },
      computedAt: new Date(now).toISOString(),
      ...status,
    },
  };
}

/** The page's view of a summary written just now. */
export const stateOf = (status: Partial<Status> & { stage: ServerStage; health?: ServerHealth }) => serverState(summary({ name: 'example' }, status));
