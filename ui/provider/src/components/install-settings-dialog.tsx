// Install settings: the disk and network port a customer's operating system
// install uses on this server (spec.httpsInstall on its sale record). Staff
// choose from the drives Fleet observed and the ports on the device record,
// or clear both. A port only the BMC reports can be added to the device record
// first (record-port.tsx). The sale record, the Device and who holds it are read again
// when the dialog opens, and the write is guarded by the version read.

import { CHANGED } from './reserve-capacity-dialog';
import { FieldSelect, type FieldOption } from './field-select';
import { releasedFrom } from '../lib/server-page';
import { INSTALL_SETTINGS_WORDS as I } from '../../../shared/wording';
import { ApiError, PLUGIN_ID } from '../lib/api';
import { fetchCustody } from '../lib/device-power';
import { PERMISSION_QUERY_KEY } from '../lib/inventory-management';
import { INVENTORY_NAMESPACE } from '../lib/inventory-namespace';
import { useInventoryRead } from '../lib/inventory-read';
import { recordPortPermission, unrecordedPorts, type UnrecordedPort } from '../lib/record-port';
import { readFailure, writeFailure } from '../lib/failure';
import { InstallCheckError, clearRisk, diskChoices, fetchInstallDevice, observedDrives, portChoices, runsWorkload, serverDiskProblem, useWriteInstallSettings, wipeRisk, type Choice, type WipeRisk } from '../lib/install-settings';
import { useMachineAllocations } from '../lib/machines';
import { fetchCapacity, useProjectLabels, withBinding } from '../lib/reservation';
import type { MachineCapacity } from '../types';
import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { Button } from '@datum-cloud/datum-ui/button';
import { Checkbox } from '@datum-cloud/datum-ui/checkbox';
import { Dialog } from '@datum-cloud/datum-ui/dialog';
import { Label } from '@datum-cloud/datum-ui/label';
import { Text } from '@datum-cloud/datum-ui/typography';
import type { Device } from '../../../shared/fleet-api';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useId, useState } from 'react';
import { RecordPort } from './record-port';
import './capacity.css';

/** The server whose settings change: its sale record and the name the page shows. */
export type InstallTargetServer = Pick<MachineCapacity, 'name' | 'namespace'> & { label: string };

const RISK_WORDS: Record<WipeRisk, string> = { now: I.wipeNow, afterRelease: I.wipeAfterRelease, new: I.wipeNew, unread: I.wipeUnread };

const option = (choice: Choice): FieldOption => ({ value: choice.value, label: choice.label, disabled: !!choice.problem, hint: choice.problem ?? choice.label });

export function InstallSettingsDialog({ server, onClose, onDone }: { server: InstallTargetServer | undefined; onClose: () => void; onDone?: (result: string) => void }) {
  const open = !!server;
  const live = useQuery({ queryKey: [PLUGIN_ID, 'machinecapacity', server?.namespace, server?.name], queryFn: () => fetchCapacity(server!), enabled: open, staleTime: 0, gcTime: 0, retry: false });
  const record = live.data;
  const hardware = useQuery({ queryKey: [PLUGIN_ID, 'install-device', record?.namespace, record?.device], queryFn: () => fetchInstallDevice(record!), enabled: open && !!record?.device, staleTime: 0, gcTime: 0, retry: false });
  const device = hardware.data;
  const custody = useQuery({ queryKey: [PLUGIN_ID, 'install-custody', device?.metadata.name, device?.metadata.uid], queryFn: () => fetchCustody(device!), enabled: open && !!device, staleTime: 0, gcTime: 0, retry: false });
  const allocations = useMachineAllocations(open);
  const write = useWriteInstallSettings();
  const confirmId = useId();
  const eraseId = useId();
  const [disk, setDisk] = useState<string>();
  const [port, setPort] = useState<string>();
  const [clearing, setClearing] = useState(false);
  const [confirmed, setConfirmed] = useState(false);
  /** The disk staff confirmed an install erases. */
  const [erases, setErases] = useState<string>();
  const [changed, setChanged] = useState(false);
  /** The port being added, with the record as it was read when staff chose it. */
  const [adding, setAdding] = useState<{ port: UnrecordedPort; device: Device }>();
  const [added, setAdded] = useState<string>();
  const [addBusy, setAddBusy] = useState(false);
  const client = useQueryClient();

  const current = record?.installTarget;
  const bound = record && withBinding(record, allocations.isError ? undefined : allocations.data);
  const projectLabel = useProjectLabels([bound?.machineProject]);
  const project = bound?.machineProject ? projectLabel(bound.machineProject) : bound?.machineNamespace ?? '';
  const disks = device ? diskChoices(device) : [];
  const ports = device ? portChoices(device) : [];
  const unrecorded = device ? unrecordedPorts(device) : [];
  const mayRecord = useQuery({ queryKey: [...PERMISSION_QUERY_KEY, 'Device', INVENTORY_NAMESPACE, 'patch', 'port'], queryFn: useInventoryRead(() => recordPortPermission()), enabled: open && !!unrecorded.length, retry: false, gcTime: 600_000, staleTime: 600_000 });
  const recordDenied = mayRecord.isError ? I.addPort.permissionUnknown : mayRecord.data === undefined ? I.addPort.checking : mayRecord.data ? undefined : I.addPort.denied;
  // The current values stay chosen only while the allocator would still accept them.
  const offered = (choices: Choice[], value?: string) => (choices.some((choice) => !choice.problem && choice.value === value) ? value! : '');
  const chosenDisk = disk ?? offered(disks, current?.targetDiskSerial);
  const chosenPort = port ?? offered(ports, current?.bootInterface);

  const reading = open && (live.isPending || (!!record?.device && hardware.isPending) || (!!device && custody.isPending) || allocations.isPending);
  const blocked = live.error ? readFailure(live.error).reason
    : record && !record.device ? I.noDevice
      : record && !record.resourceVersion ? I.noVersion : undefined;
  // Without the hardware nothing can be chosen, but settings can still be cleared.
  const unread = hardware.error ? readFailure(hardware.error).reason : undefined;
  const missing = device && !clearing ? [
    !observedDrives(device)?.length && I.noDisks,
    !ports.length && I.noPorts,
    current && disk === undefined && !!disks.length && !chosenDisk && I.diskGone(current.targetDiskSerial),
    current && port === undefined && !!ports.length && !chosenPort && I.portGone(current.bootInterface),
    serverDiskProblem(device),
  ].filter((line): line is string => !!line) : [];
  const risk = !clearing && !reading && device && bound ? wipeRisk(bound, custody.isError ? undefined : custody.data) : undefined;
  const mustConfirm = !!risk && risk !== 'unread';
  const unwiped = clearing && !reading && bound ? clearRisk(bound, custody.isError ? undefined : custody.data) : undefined;
  const workload = !clearing && !reading && bound && chosenDisk && chosenDisk !== current?.targetDiskSerial ? runsWorkload(bound, custody.isError ? undefined : custody.data) : undefined;
  const unchanged = !!current && !clearing && chosenDisk === current.targetDiskSerial && chosenPort === current.bootInterface;
  const ready = clearing ? !!current && (!unwiped || confirmed) : !!chosenDisk && !!chosenPort && !unchanged && (!mustConfirm || confirmed) && (!workload || erases === chosenDisk);
  const failure = write.error && !(write.error instanceof ApiError && write.error.status === 409) ? writeFailure(write.error).reason : undefined;

  const close = () => {
    write.reset();
    setDisk(undefined); setPort(undefined); setClearing(false); setConfirmed(false); setErases(undefined); setChanged(false); setAdding(undefined); setAdded(undefined);
    onClose();
  };
  const save = async () => {
    if (!server || !record?.resourceVersion || !ready) return;
    setChanged(false);
    try {
      await write.mutateAsync({ capacity: record, ...(!clearing && { target: { bootInterface: chosenPort, targetDiskSerial: chosenDisk }, accepted: erases === chosenDisk }) });
    } catch (error) {
      if (error instanceof ApiError && error.status === 409) {
        // Someone else wrote first: show what is there now, and let only a new click write.
        setChanged(true); setDisk(undefined); setPort(undefined); setClearing(false); setConfirmed(false); setErases(undefined);
        void live.refetch(); void allocations.refetch();
      } else if (error instanceof InstallCheckError) {
        // Show the server as it is now, and let only a new choice and click write.
        setDisk(undefined); setPort(undefined); setConfirmed(false); setErases(undefined);
        void hardware.refetch(); void custody.refetch(); void allocations.refetch();
      }
      return;
    }
    onDone?.((clearing ? I.cleared : I.saved)(server.label));
    close();
  };

  const choosing = !blocked && !clearing && !unread;
  return (
    <Dialog open={open} onOpenChange={(next) => !next && !write.isPending && !addBusy && close()}>
      <Dialog.Content className="fleet-dialog w-full focus:ring-0 focus:outline-none sm:max-w-lg">
        {adding ? (
          <RecordPort label={server?.label ?? ''} device={adding.device} port={adding.port} busy={addBusy} setBusy={setAddBusy}
            onBack={() => { setAdding(undefined); void hardware.refetch(); }}
            onAdded={(saved) => {
              client.setQueryData([PLUGIN_ID, 'install-device', record?.namespace, record?.device], saved);
              setPort(adding.port.name); setAdded(adding.port.name); setAdding(undefined);
            }} />
        ) : <>
        <Dialog.Header title={I.title(server?.label ?? '')} className="border-b" />
        <Dialog.Body className="space-y-0">
          <div className="space-y-4 px-5" data-testid="fleet-plugin-install-settings">
            {changed && <Alert variant="warning" data-testid="fleet-plugin-install-changed"><AlertDescription>{CHANGED}</AlertDescription></Alert>}
            {(failure || blocked || unread) && <Alert variant="destructive" data-testid="fleet-plugin-install-blocked"><AlertDescription>{failure ?? blocked ?? unread}</AlertDescription></Alert>}
            {!blocked && record && (
              <Text as="p" size="sm" data-testid="fleet-plugin-install-current">
                <Text as="span" size="sm" textColor="muted">{I.current}: </Text>{current ? I.target(current.targetDiskSerial, current.bootInterface) : I.notSetUp}
              </Text>
            )}
            {!blocked && !reading && bound?.machine && (
              <Alert variant="info" data-testid="fleet-plugin-install-in-use"><AlertDescription>{(releasedFrom(bound) ? I.releasing : bound.machinePhase === 'Pending' ? I.pending : I.inUse)(bound.machine, project)}</AlertDescription></Alert>
            )}
            {!blocked && !reading && bound?.bindingUnknown && <Alert variant="warning" data-testid="fleet-plugin-install-binding-unread"><AlertDescription>{I.bindingUnread}</AlertDescription></Alert>}
            {choosing && <>
              <Label className="flex flex-col items-stretch gap-1">
                {I.disk}
                <FieldSelect required value={chosenDisk} onValueChange={setDisk} placeholder={reading ? I.reading : I.chooseDisk} disabled={reading || !disks.length} options={disks.map(option)} />
              </Label>
              <Label className="flex flex-col items-stretch gap-1">
                {I.port}
                <FieldSelect required value={chosenPort} onValueChange={setPort} placeholder={reading ? I.reading : I.choosePort} disabled={reading || !ports.length} options={ports.map(option)} />
              </Label>
              {added && <Text as="p" size="sm" role="status" data-testid="fleet-plugin-install-port-added">{I.addPort.added(added)}</Text>}
              {!!unrecorded.length && (
                <div className="space-y-1" data-testid="fleet-plugin-install-unrecorded">
                  <Text as="p" size="xs" textColor="muted">{I.portsUnrecorded}</Text>
                  <ul className="space-y-1">
                    {unrecorded.map((item, index) => {
                      const why = item.problem ?? recordDenied;
                      return (
                        <li key={`${item.name}-${index}`} className="flex flex-wrap items-center justify-between gap-2">
                          <span className="min-w-0"><Text as="span" size="sm" className="break-all">{item.name} · {item.mac}</Text>{why && <Text as="span" size="xs" textColor="muted" className="block">{why}</Text>}</span>
                          <Button type="secondary" theme="outline" size="small" htmlType="button" aria-label={I.addPort.actionFor(item.name)} disabled={!!why || reading || write.isPending} onClick={() => { setAdded(undefined); setAdding({ port: item, device: device! }); }}>{I.addPort.action}</Button>
                        </li>
                      );
                    })}
                  </ul>
                </div>
              )}
            </>}
            {!blocked && missing.map((line) => <Alert key={line} variant="warning" data-testid="fleet-plugin-install-hardware"><AlertDescription>{line}</AlertDescription></Alert>)}
            {choosing && risk && (
              <Alert variant="warning" data-testid="fleet-plugin-install-wipe" data-risk={risk}>
                <AlertDescription>{RISK_WORDS[risk]}</AlertDescription>
              </Alert>
            )}
            {choosing && mustConfirm && (
              <label htmlFor={confirmId} className="flex items-start gap-2 text-sm">
                <Checkbox id={confirmId} checked={confirmed} onCheckedChange={(next) => setConfirmed(next === true)} data-testid="fleet-plugin-install-confirm" />
                <span>{I.wipeConfirm}</span>
              </label>
            )}
            {choosing && workload && <>
              <Alert variant="warning" data-testid="fleet-plugin-install-erase"><AlertDescription className="text-amber-700 break-words">{{ machine: I.eraseDiskNext, bare: I.eraseDiskBare, adopted: I.eraseDisk, pending: I.eraseDiskPending, unread: I.eraseDiskUnread }[workload](chosenDisk)}</AlertDescription></Alert>
              <label htmlFor={eraseId} className="flex items-start gap-2 text-sm">
                <Checkbox id={eraseId} checked={erases === chosenDisk} onCheckedChange={(next) => setErases(next === true ? chosenDisk : undefined)} data-testid="fleet-plugin-install-erase-confirm" />
                <span className="min-w-0 break-words">{I.eraseConfirm(chosenDisk)}</span>
              </label>
            </>}
            {!blocked && clearing && <Alert variant="warning" data-testid="fleet-plugin-install-clear-effect"><AlertDescription>{record?.adopted && !bound?.machine ? I.clearAdopted : `${I.clearEffect}${record?.reservedForRef ? '' : ` ${I.warningUnreserved}`}`}</AlertDescription></Alert>}
            {!blocked && unwiped && <>
              <Alert variant="warning" data-testid="fleet-plugin-install-clear-unwiped"><AlertDescription className="text-amber-700">{unwiped === 'held' ? I.clearUnwiped : I.clearUnread}</AlertDescription></Alert>
              <label htmlFor={confirmId} className="flex items-start gap-2 text-sm">
                <Checkbox id={confirmId} checked={confirmed} onCheckedChange={(next) => setConfirmed(next === true)} data-testid="fleet-plugin-install-clear-confirm" />
                <span>{I.clearConfirm}</span>
              </label>
            </>}
          </div>
        </Dialog.Body>
        <Dialog.Footer className="border-t">
          {current && !blocked && !clearing && (
            <Button type="danger" theme="outline" htmlType="button" className="mr-auto" onClick={() => { setConfirmed(false); setClearing(true); }} disabled={reading || write.isPending} data-testid="fleet-plugin-install-clear">{I.clear}</Button>
          )}
          <Button type="quaternary" theme="outline" htmlType="button" onClick={clearing ? () => { setConfirmed(false); setClearing(false); } : close} disabled={write.isPending}>{clearing ? I.back : I.cancel}</Button>
          <Button type={clearing ? 'danger' : 'primary'} htmlType="button" onClick={() => void save()} disabled={reading || !!blocked || !ready || write.isPending} loading={write.isPending} data-testid="fleet-plugin-install-save">
            {reading ? I.reading : write.isPending ? I.saving : clearing ? I.clear : I.save}
          </Button>
        </Dialog.Footer>
        </>}
      </Dialog.Content>
    </Dialog>
  );
}
