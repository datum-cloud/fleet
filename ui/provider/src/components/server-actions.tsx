// A server's reservation actions, wherever the server shows: the Servers
// table, a project's Machines and a Machine's page use the same row menu
// (capacityMenu), the same Reserve/Edit/Release/Take back dialog and the same
// Deliver a machine dialog.

import { capacityMenu, type CapacityTableRow, type ReservationMode } from './capacity-table';
import { CreateMachineDialog } from './create-machine-dialog';
import { InstallSettingsDialog, type InstallTargetServer } from './install-settings-dialog';
import { ReserveCapacityDialog } from './reserve-capacity-dialog';
import { SetLocationDialog, type LocationTarget } from './set-location-dialog';
import type { Result } from './result-note';
import { RowMenu } from './row-menu';
import { QualifyDialog, type QualifyTarget } from './qualify-dialog';
import { SaleDialog, useSalePermission, type SaleTarget } from './sale-dialog';
import { isReservedFor } from '../lib/capacity-state';
import { RecoveryDialog } from './device-recovery';
import { WipeDialog } from './device-wipe';
import type { EraseTarget } from './erase-request';
import { useQualifyDenied } from '../lib/commissioning';
import { useRecoveryPermission } from '../lib/device-recovery';
import { useWipePermission } from '../lib/device-wipe';
import type { Device } from '../../../shared/fleet-api';
import { WIPE_WORDS } from '../../../shared/wording';
import type { ServerStateView } from '../lib/server-status';
import { capacityActions, useReserveDenied } from '../lib/reservation';
import type { MachineTarget } from '../lib/reserved-machine';
import type { MachineCapacity } from '../types';
import { useCallback, useRef, useState, type ReactNode } from 'react';

export interface ServerActions {
  startReserve: (capacity: CapacityTableRow, mode: ReservationMode) => void;
  /** Why this staff user cannot change reservations, or undefined when they can. */
  reserveBlocked: string | undefined;
  startCreate: (target: MachineTarget, auto?: boolean) => void;
  startSetLocation: (capacity: LocationTarget) => void;
  /** Opens Put up for sale / Take off sale; absent where the page does not offer it. */
  startSale?: (target: SaleTarget) => void;
  /** Opens Install settings; offered wherever the sale actions are. */
  startInstall?: (server: InstallTargetServer) => void;
  /** Why this staff user cannot change sale settings, or undefined when they can. */
  saleBlocked?: string;
  /** Opens Qualify; absent where the page does not offer it. */
  startQualify?: (target: QualifyTarget) => void;
  /** Why this staff user cannot qualify a server, or undefined when they can. */
  qualifyBlocked?: string;
  /** Opens Wipe; absent where the page does not offer it or this staff user may not wipe. */
  startWipe?: (target: EraseTarget) => void;
  /** Opens Recover; absent where the page does not offer it or this staff user may not recover a server. */
  startRecover?: (target: EraseTarget) => void;
  /** The dialogs; render once on the page. */
  dialogs: ReactNode;
}

/**
 * The dialogs a server's menu opens, and what opens them. What a write did is
 * said with `show`; `onWritten` then refreshes what the page reads beyond the
 * capacities, which every reservation write refreshes itself.
 */
export function useServerActions({ show, clear, onWritten, projectLabel, sale = false, qualify = false, wipe }: { show: (text: string, more?: Omit<Result, 'text'>) => void; clear: () => void; onWritten?: () => void; projectLabel?: (project: string) => string; /** Offer Put up for sale / Take off sale: the Servers list does, a project's pages do not. */ sale?: boolean; /** Offer Qualify: the Servers list does, a project's pages do not. */ qualify?: boolean; /** Offer Wipe and Recover, with the Devices the page read: the Servers list does, a project's pages do not. */ wipe?: (device: string) => Device | undefined }): ServerActions {
  const [reserving, setReserving] = useState<{ capacity: CapacityTableRow; mode: ReservationMode }>();
  const [creating, setCreating] = useState<{ target: MachineTarget; auto?: boolean }>();
  const [locating, setLocating] = useState<LocationTarget>();
  const [selling, setSelling] = useState<SaleTarget>();
  const [qualifying, setQualifying] = useState<QualifyTarget>();
  const qualifyBlocked = useQualifyDenied(qualify);
  const [installing, setInstalling] = useState<InstallTargetServer>();
  const [wiping, setWiping] = useState<EraseTarget>();
  const [recovering, setRecovering] = useState<EraseTarget>();
  // As on the Server page, Wipe is not offered at all without the wipe request operator role.
  const wipePermission = useWipePermission(!!wipe);
  const wipePermitted = !!wipe && wipePermission.data === true && !wipePermission.error;
  // Likewise Recover, without the release recovery operator role.
  const recoveryPermission = useRecoveryPermission(!!wipe);
  const recoveryPermitted = !!wipe && recoveryPermission.data === true && !recoveryPermission.error;
  const deviceOf = useRef(wipe);
  deviceOf.current = wipe;
  const saleBlocked = useSalePermission('default', sale);
  const reserveBlocked = useReserveDenied();
  // The latest refresh, so the callbacks below stay the same across renders.
  const written = useRef(onWritten);
  written.current = onWritten;
  const startReserve = useCallback((capacity: CapacityTableRow, mode: ReservationMode) => {
    clear();
    setReserving({ capacity, mode });
  }, [clear]);
  const startSetLocation = useCallback((capacity: LocationTarget) => {
    clear();
    setLocating(capacity);
  }, [clear]);
  const startSale = useCallback((target: SaleTarget) => {
    clear();
    setSelling(target);
  }, [clear]);
  const startQualify = useCallback((target: QualifyTarget) => {
    clear();
    setQualifying(target);
  }, [clear]);
  const startInstall = useCallback((server: InstallTargetServer) => {
    clear();
    setInstalling(server);
  }, [clear]);
  const startErase = useCallback((target: EraseTarget, open: (target: EraseTarget) => void) => {
    clear();
    // The row and the Device come from the same read; a Device that has since changed incarnation is not the row's server.
    if (deviceOf.current?.(target.device)?.metadata.uid !== target.uid) { show(WIPE_WORDS.changed, { failure: true }); return; }
    open(target);
  }, [clear, show]);
  const startWipe = useCallback((target: EraseTarget) => startErase(target, setWiping), [startErase]);
  const startRecover = useCallback((target: EraseTarget) => startErase(target, setRecovering), [startErase]);
  const lookUp = useCallback((name: string) => deviceOf.current?.(name), []);
  const stopWiping = useCallback(() => setWiping(undefined), []);
  const stopRecovering = useCallback(() => setRecovering(undefined), []);
  // A line a row's own action (Open to project) just said stays while its Machine is created.
  const startCreate = useCallback((target: MachineTarget, auto?: boolean) => setCreating({ target, auto }), []);
  // A reservation whose Machine failed says so, with Deliver a machine to try again.
  const reserved = useCallback(
    (text: string, retry?: MachineTarget) => {
      show(text, retry && { failure: true, action: { label: 'Deliver a machine', onSelect: () => startCreate(retry) } });
      written.current?.();
    },
    [show, startCreate]
  );
  const created = useCallback((text: string) => {
    show(text);
    written.current?.();
  }, [show]);
  return {
    startReserve,
    reserveBlocked,
    startCreate,
    startSetLocation,
    ...(sale && { startSale, startInstall, saleBlocked }),
    ...(qualify && { startQualify, qualifyBlocked }),
    ...(wipePermitted && { startWipe }),
    ...(recoveryPermitted && { startRecover }),
    dialogs: (
      <>
        <ReserveCapacityDialog capacity={reserving?.capacity} mode={reserving?.mode} onClose={() => setReserving(undefined)} onDone={reserved} />
        <CreateMachineDialog target={creating?.target} auto={creating?.auto} onClose={() => setCreating(undefined)} onDone={created} />
        <SetLocationDialog capacity={locating} onClose={() => setLocating(undefined)} onDone={created} />
        <InstallSettingsDialog server={installing} onClose={() => setInstalling(undefined)} onDone={created} />
        <SaleDialog target={selling} onClose={() => setSelling(undefined)} onDone={created} projectLabel={projectLabel} />
        <QualifyDialog target={qualifying} onClose={() => setQualifying(undefined)} onDone={created} />
        <WipeDialog target={wiping} deviceOf={lookUp} onClose={stopWiping} onDone={created} />
        <RecoveryDialog target={recovering} deviceOf={lookUp} onClose={stopRecovering} onDone={created} />
      </>
    ),
  };
}

/** A capacity as the Servers table's row: Fleet's summary of the server and the actions it allows. */
export function serverRow(capacity: MachineCapacity, state: ServerStateView, label: string, projectLabel: (project: string) => string, machineTarget?: MachineTarget): CapacityTableRow {
  return {
    ...capacity,
    label,
    reservedForLabel: capacity.reservedFor && projectLabel(capacity.reservedFor),
    machineProjectLabel: capacity.machineProject && projectLabel(capacity.machineProject),
    state,
    actions: capacityActions(capacity, state),
    machineTarget,
  };
}

/** The Machine a project's row or page stands for, as far as the menu needs it. */
export interface MenuMachine {
  namespace: string;
  name: string;
  /** Deleted: its server is on its way back. */
  deleting?: boolean;
  /** Taken back by the provider: it never binds again. */
  reclaimed?: boolean;
}

/**
 * Whether a project's row or Machine page offers the server's menu: only for
 * a server whose reservation the project holds, or one reserved for nobody
 * that this row's own Machine is bound to. Never while that Machine is
 * deleted or taken back, or while the server's binding is releasing or
 * unread: the server is on its way back, or whose it is cannot be told.
 */
export function offersServerMenu(capacity: MachineCapacity, project: string, machine?: MenuMachine): boolean {
  if (machine?.deleting || machine?.reclaimed) return false;
  if (capacity.bindingUnknown || capacity.machinePhase === 'Releasing' || capacity.machineReclaim === 'releasing') return false;
  if (isReservedFor(capacity, project)) return true;
  if (capacity.reservedFor || capacity.reservedForRef) return false;
  return !!machine && capacity.machine === machine.name && capacity.machineNamespace === machine.namespace && capacity.machineProject === project;
}

/** The Servers table's row menu for one server, outside the Servers tab: the same entries, without Delete. */
export function ServerMenu({ row, actions }: { row: CapacityTableRow; actions: Pick<ServerActions, 'startReserve' | 'reserveBlocked' | 'startCreate' | 'startSetLocation'> & Partial<Pick<ServerActions, 'startSale' | 'saleBlocked'>> }) {
  return <RowMenu label={`Actions for ${row.label}`} actions={capacityMenu(row, actions.startReserve, undefined, actions.startCreate, actions.startSetLocation, actions.startSale && { start: actions.startSale, blocked: actions.saleBlocked }, undefined, undefined, undefined, undefined, actions.reserveBlocked)} />;
}
