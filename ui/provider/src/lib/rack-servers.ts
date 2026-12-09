// Which rack Devices are servers, and each server's stage and health, read
// the way the Servers list reads them: the same server test
// (isServerDevice, with the sale records and hardware models), Fleet's
// summary through serverState, the records' stage while no summary is
// current (recordView), and serverVerdict to name them. The rack page and
// the facility's rack table use it, so a rack never disagrees with the list.

import { useCallback, useMemo } from 'react';
import type { Device } from '../../../shared/fleet-api';
import type { HealthKey, StageKey } from '../../../shared/wording';
import type { Inventory } from '../inventory';
import { useDeviceCapacity } from './device-capacity';
import { INVENTORY_NAMESPACE } from './inventory-namespace';
import { serverVerdict } from './server-facets';
import { isServerDevice, recordView } from './server-page';
import { serverState, summaryForDevice } from './server-status';

export interface RackServerMark {
  stage?: StageKey;
  health: HealthKey;
  /** The stage comes from the records: no current summary. */
  fromRecords?: boolean;
}

export interface RackServers {
  isServer: (device: Device) => boolean;
  /** Undefined for a Device that is not a server. */
  markOf: (device: Device) => RackServerMark | undefined;
}

/** Every Device the inventory lists, slotted or not. */
export function inventoryDevices(inventory: Inventory): Device[] {
  return inventory.issues?.Device ? [] : [...inventory.slots.flatMap(slot => slot.devices), ...inventory.unboundDevices];
}

export function useRackServers(inventory: Inventory, enabled = true): RackServers {
  const read = useDeviceCapacity(enabled && !inventory.issues?.Device);
  const devices = useMemo(() => inventoryDevices(inventory), [inventory]);
  const types = inventory.issues?.DeviceType ? undefined : inventory.physical;
  const capacityOf = useCallback((device: Device) => device.metadata.namespace === INVENTORY_NAMESPACE ? read.byDevice?.get(device.metadata.name)?.[0] : undefined, [read.byDevice]);
  const isServer = useCallback((device: Device) => isServerDevice(device, devices, !!capacityOf(device), types), [devices, capacityOf, types]);
  const markOf = useCallback((device: Device): RackServerMark | undefined => {
    if (!isServer(device)) return undefined;
    const summary = read.summaries && summaryForDevice(read.summaries, device);
    const state = serverState(summary, { missing: read.summariesMissing ?? 'pending', now: read.summariesNow });
    const verdict = serverVerdict({ state, records: recordView(device, capacityOf(device)) });
    return { ...(verdict.stage && { stage: verdict.stage }), health: verdict.health, ...(verdict.fromRecords && { fromRecords: true }) };
  }, [isServer, read.summaries, read.summariesMissing, read.summariesNow, capacityOf]);
  return { isServer, markOf };
}
