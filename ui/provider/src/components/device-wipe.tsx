// Staff Wipe on the Server page: a DeviceWipeRequest for a verified wipe of a
// free server, behind a confirmation naming it, and the latest request's
// outcome beside the button with its wipes in the tooltip. See "Server page:
// Wipe" in docs/development/staff-inventory-ui.md.
import { useContext } from 'react';
import type { Device } from '../../../shared/fleet-api';
import { WIPE_WORDS as W } from '../../../shared/wording';
import { useCaller, useCustody } from '../lib/device-power';
import { createWipeRequest, useWipePermission, useWipeRequests, wipeBlock, wipeOutcome, WIPE_QUERY_KEY } from '../lib/device-wipe';
import { InventoryOperationReadyContext } from '../lib/inventory-operation';
import { OPERATIONS_QUERY_KEY } from '../lib/operations';
import { EraseSurface, useRowDevice, type EraseRow, type OpenedErase } from './erase-request';

/**
 * The Wipe button and its dialog. Hidden without the wipe request operator
 * role; disabled, with the reason as its tooltip, when the server cannot be
 * wiped now. Wiping erases every drive, so the dialog asks again, naming the
 * server, before it sends.
 */
export function DeviceWipeControl({ device, label = 'Wipe' }: { device: Device; label?: string }) {
  return <WipeSurface device={device} label={label} />;
}

/**
 * The same dialog, opened from a Servers row's menu: no button of its own.
 * It checks what the Server page checks before it sends, and says the result
 * with `onDone` once the request is created.
 */
export function WipeDialog(row: EraseRow) {
  const device = useRowDevice(row);
  if (!row.target || !device) return null;
  return <WipeSurface key={`${row.target.device}/${row.target.uid}`} device={device} label={W.action} opened={row} />;
}

function WipeSurface({ device, label, opened }: { device: Device; label: string; opened?: OpenedErase }) {
  const ready = useContext(InventoryOperationReadyContext);
  const permission = useWipePermission(true);
  const permitted = permission.data === true && !permission.error;
  const caller = useCaller(permitted);
  const custody = useCustody(device);
  const requests = useWipeRequests(device, permitted);
  const block = wipeBlock(device, { custody: custody.data, custodyError: custody.error, requests: requests.data })
    ?? (caller.error ? W.blocked.caller : !caller.data || !ready || permission.isFetching ? W.checking : undefined)
    ?? (requests.error ? W.blocked.requestsUnreadable : undefined)
    ?? (!requests.data ? W.blocked.checkingRequests : undefined);
  const latest = requests.data?.[0];
  return <EraseSurface kind="wipe" device={device} label={label} opened={opened} words={W} block={block} permitted={permitted}
    latest={latest && { outcome: wipeOutcome(latest), finishedAt: latest.status?.finishedAt }}
    send={(reason, operation) => createWipeRequest(device, reason, caller.data!, operation)} invalidates={[WIPE_QUERY_KEY, OPERATIONS_QUERY_KEY]} />;
}
