// Staff Recover on the Server page and in the Servers row menu: a
// DeviceReleaseRecovery that wipes and releases a server whose release
// stopped, behind a confirmation naming it. See "Server page: Recover" in
// docs/development/staff-inventory-ui.md.
import { useContext, useMemo } from 'react';
import type { Device } from '../../../shared/fleet-api';
import { RECOVER_WORDS as W } from '../../../shared/wording';
import { useCaller, useCustody } from '../lib/device-power';
import { createRecovery, recoveryOutcome, recoveryTarget, useRecoveries, useRecoveryAllocations, useRecoveryPermission, RECOVERY_QUERY_KEY } from '../lib/device-recovery';
import { InventoryOperationReadyContext } from '../lib/inventory-operation';
import { indexServerStatuses, recoveryIsNext, serverState, summaryForDevice, SERVER_STATUS_QUERY_KEY, useServerStatuses, useSummaryClock } from '../lib/server-status';
import { EraseSurface, useRowDevice, type EraseRow, type OpenedErase } from './erase-request';

/**
 * The Recover button and its dialog. Shown only to staff with the release
 * recovery operator role, and only while Fleet's summary says a recovery is
 * the next step; the latest recovery's outcome stays beside it after that.
 */
export function DeviceRecoveryControl({ device, label = W.action }: { device: Device; label?: string }) {
  return <RecoverySurface device={device} label={label} />;
}

/** The same dialog, opened from a Servers row's menu: no button of its own. */
export function RecoveryDialog(row: EraseRow) {
  const device = useRowDevice(row);
  if (!row.target || !device) return null;
  return <RecoverySurface key={`${row.target.device}/${row.target.uid}`} device={device} label={W.action} opened={row} />;
}

function RecoverySurface({ device, label, opened }: { device: Device; label: string; opened?: OpenedErase }) {
  const ready = useContext(InventoryOperationReadyContext);
  const permission = useRecoveryPermission(true);
  const permitted = permission.data === true && !permission.error;
  const summaries = useServerStatuses(permitted);
  const now = useSummaryClock();
  const status = useMemo(() => summaryForDevice(indexServerStatuses(summaries.data), device), [summaries.data, device]);
  const next = !summaries.error && recoveryIsNext(serverState(status, { now }));
  const caller = useCaller(permitted);
  const custody = useCustody(permitted ? device : undefined);
  const allocations = useRecoveryAllocations(permitted && next);
  const recoveries = useRecoveries(device, permitted);
  const { target, block: unavailable } = recoveryTarget(device, { custody: custody.data, custodyError: custody.error, allocations: allocations.data, allocationsError: allocations.error, recoveries: recoveries.data });
  const block = (next ? undefined : W.blocked.notNext)
    ?? unavailable
    ?? (caller.error ? W.blocked.caller : !caller.data || !ready || permission.isFetching ? W.checking : undefined)
    ?? (recoveries.error ? W.blocked.requestsUnreadable : undefined)
    ?? (!recoveries.data ? W.blocked.checkingRequests : undefined);
  const latest = recoveries.data?.[0];
  const outcome = latest && recoveryOutcome(latest);
  // Why the last one ended without the server, so staff read it before they ask again.
  const failed = latest && outcome?.tone && outcome.tone !== 'progress' ? W.last(latest.metadata.name, outcome.label, outcome.reason) : undefined;
  return <EraseSurface kind="recover" device={device} label={label} opened={opened} words={W} block={block} permitted={permitted} offered={next}
    pin={target && JSON.stringify(target)}
    note={(target || failed) && <>
      {target && <p className="inventory-management-status" data-testid="fleet-plugin-recover-names">{W.names(target.allocation, target.holder, target.fence)}</p>}
      {failed && <p className="inventory-management-status" data-testid="fleet-plugin-recover-last">{failed}</p>}
    </>}
    latest={latest && outcome && { outcome, finishedAt: latest.status?.finishedAt }}
    send={(reason, operation) => createRecovery(device, target!, reason, caller.data!, operation)} invalidates={[RECOVERY_QUERY_KEY, SERVER_STATUS_QUERY_KEY]} />;
}
