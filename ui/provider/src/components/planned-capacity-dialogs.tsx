// A planned server's two own actions on the Servers page. Mark as capacity
// writes a slot's MachineCapacity before any server is there: the expected
// machine type, the pool and Location Register server asks for (PlaceFields),
// and an optional expected delivery date; it is Disabled and never for sale.
// Attach server is one confirm once the slot reports a matching server: it
// sets the Device on the capacity, and nothing else is entered again.

import { chosenPool, NEW_POOL, PlaceFields, registrationLocation } from './create-capacity-dialog';
import type { CapacityTableRow } from './capacity-table';
import { FieldSelect } from './field-select';
import { CHANGED } from './reserve-capacity-dialog';
import { ApiError, PLUGIN_ID, PROVIDER_PROJECT, useMachineProfiles } from '../lib/api';
import { attachDevice, attachRefusal, POOL_PATTERN, registerPlannedCapacity, registrationLocations, registrationPermission } from '../lib/capacity-registration';
import { plannedState } from '../lib/capacity-state';
import { labelWithModel } from '../lib/display-names';
import { readFailure, writeFailure } from '../lib/failure';
import { fetchCapacity } from '../lib/reservation';
import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { Button } from '@datum-cloud/datum-ui/button';
import { Dialog } from '@datum-cloud/datum-ui/dialog';
import { Input } from '@datum-cloud/datum-ui/input';
import { Label } from '@datum-cloud/datum-ui/label';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useEffect, useRef, useState } from 'react';
import './capacity.css';

function useCapacityWrite<T>(write: (input: T) => Promise<unknown>) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: write,
    onSettled: () =>
      Promise.all([
        queryClient.invalidateQueries({ queryKey: [PLUGIN_ID, 'machinecapacities', PROVIDER_PROJECT] }),
        queryClient.invalidateQueries({ queryKey: [PLUGIN_ID, 'machinecapacity'] }),
      ]),
  });
}

/** Marks a planned slot as capacity: Disabled, no Device, its expected machine type, pool and Location. */
export function MarkCapacityDialog({ row, pools, onClose, onDone }: { row: CapacityTableRow | undefined; pools: string[]; onClose: () => void; onDone?: (result: string) => void }) {
  const open = !!row?.slot;
  const permission = useQuery({ queryKey: ['capacity-registration-permission'], queryFn: registrationPermission, enabled: open, retry: false, refetchOnWindowFocus: false });
  const locations = useQuery({ queryKey: [PLUGIN_ID, 'provider-locations'], queryFn: registrationLocations, enabled: open, staleTime: 0, retry: false });
  const profiles = useMachineProfiles();
  const [profile, setProfile] = useState('');
  const [poolChoice, setPoolChoice] = useState('');
  const [newPool, setNewPool] = useState('');
  const [locationChoice, setLocationChoice] = useState('');
  const [delivery, setDelivery] = useState('');
  const operationID = useRef('');
  const write = useCapacityWrite(({ claim, operation, place }: { claim: Parameters<typeof registerPlannedCapacity>[0]; operation: string; place: Parameters<typeof registerPlannedCapacity>[2] }) => registerPlannedCapacity(claim, operation, place));
  // Each opening starts from the only existing pool, or a new one when there is none.
  const opened = row ? `${row.namespace}/${row.name}` : '';
  useEffect(() => {
    if (!opened) return;
    operationID.current = crypto.randomUUID();
    setProfile(''); setNewPool(''); setLocationChoice(''); setDelivery('');
    setPoolChoice(pools.length === 1 ? pools[0] : pools.length ? '' : NEW_POOL);
  }, [opened]);
  const close = () => { write.reset(); onClose(); };
  const pool = chosenPool(poolChoice, newPool);
  const location = registrationLocation(locations.data, locationChoice);
  const blocked = permission.data === false ? 'Registration denied or unavailable for this session.'
    : permission.error ? 'Registration unavailable: authorization could not be checked.'
      : locations.error ? `Locations could not be read: ${readFailure(locations.error).reason}.`
        : locations.data && !locations.data.length ? 'No location is ready to place servers in.'
          : profiles.error ? `Hardware profiles could not be read: ${readFailure(profiles.error).reason}.` : undefined;
  const reading = permission.isPending || locations.isPending || profiles.isPending;
  const failure = write.error ? writeFailure(write.error).reason : undefined;
  const ready = !blocked && !reading && !!profile && POOL_PATTERN.test(pool) && !!location;
  const save = async () => {
    if (!row?.slot || !ready) return;
    try {
      await write.mutateAsync({ claim: row.slot.claim, operation: operationID.current, place: { profile, pool, location, ...(delivery && { expectedDelivery: delivery }) } });
    } catch {
      return;
    }
    onDone?.(`${row.label} is capacity in ${pool}, not for sale until its server is attached.`);
    close();
  };
  return (
    <Dialog open={open} onOpenChange={(next) => !next && !write.isPending && close()}>
      <Dialog.Content className="fleet-dialog w-full focus:ring-0 focus:outline-none sm:max-w-lg">
        <Dialog.Header title={`Mark ${row?.label ?? ''} as capacity`} className="border-b" />
        <Dialog.Body className="space-y-0">
          <div className="space-y-4 px-5" data-testid="fleet-plugin-mark-capacity-form">
            {(blocked || failure) && (
              <Alert variant="destructive" data-testid="fleet-plugin-mark-capacity-blocked">
                <AlertDescription>{failure ?? blocked}</AlertDescription>
              </Alert>
            )}
            {!blocked && (
              <PlaceFields pools={pools} poolChoice={poolChoice} onPoolChoice={setPoolChoice} newPool={newPool} onNewPool={setNewPool} locations={locations.data} locationChoice={locationChoice} onLocationChoice={setLocationChoice}>
                <Label>
                  Machine type
                  <FieldSelect required value={profile} onValueChange={setProfile} placeholder={profiles.isPending ? 'Loading…' : 'Choose a machine type'} disabled={profiles.isPending} options={(profiles.data ?? []).map((item) => ({ value: item.name, label: item.name }))} />
                </Label>
                <Label>
                  Expected delivery
                  <Input type="date" value={delivery} onChange={(event) => setDelivery(event.target.value)} />
                </Label>
              </PlaceFields>
            )}
          </div>
        </Dialog.Body>
        <Dialog.Footer className="border-t">
          <Button type="quaternary" theme="outline" htmlType="button" onClick={close} disabled={write.isPending}>
            Cancel
          </Button>
          <Button type="primary" htmlType="button" onClick={() => void save()} disabled={!ready || write.isPending} loading={write.isPending}>
            {reading ? 'Reading…' : write.isPending ? 'Saving…' : 'Mark as capacity'}
          </Button>
        </Dialog.Footer>
      </Dialog.Content>
    </Dialog>
  );
}

/** Attaches the server recorded at a planned capacity's slot. The capacity is read again, and the write guarded by its version. */
export function AttachServerDialog({ row, onClose, onDone }: { row: CapacityTableRow | undefined; onClose: () => void; onDone?: (result: string) => void }) {
  const open = !!row;
  const live = useQuery({ queryKey: [PLUGIN_ID, 'machinecapacity', row?.namespace, row?.name], queryFn: () => fetchCapacity(row!), enabled: open, staleTime: 0, gcTime: 0, retry: false });
  const write = useCapacityWrite(({ capacity, device }: { capacity: Parameters<typeof attachDevice>[0]; device: Parameters<typeof attachDevice>[1] }) => attachDevice(capacity, device));
  const [changed, setChanged] = useState(false);
  const device = row?.arrived?.length === 1 ? row.arrived[0] : undefined;
  const close = () => { write.reset(); setChanged(false); onClose(); };
  const state = live.data && plannedState(live.data);
  const blocked = live.error ? readFailure(live.error).reason
    : !row?.arrived?.length ? 'No server is recorded at this slot.'
      : !device ? 'More than one server is recorded at this slot.'
        : live.data && state?.key !== 'arrived' ? state?.reason
          : live.data ? attachRefusal(live.data, device) : undefined;
  const failure = write.error && !(write.error instanceof ApiError && write.error.status === 409) ? writeFailure(write.error).reason : undefined;
  const save = async () => {
    if (!row || !device || !live.data || blocked) return;
    setChanged(false);
    try {
      await write.mutateAsync({ capacity: live.data, device });
    } catch (error) {
      if (error instanceof ApiError && error.status === 409) {
        setChanged(true);
        void live.refetch();
      }
      return;
    }
    onDone?.(`Attached ${labelWithModel(device)} to ${row.label}.`);
    close();
  };
  return (
    <Dialog open={open} onOpenChange={(next) => !next && !write.isPending && close()}>
      <Dialog.Content className="fleet-dialog w-full focus:ring-0 focus:outline-none sm:max-w-lg">
        <Dialog.Header title={`Attach server to ${row?.label ?? ''}`} className="border-b" />
        <Dialog.Body className="space-y-0">
          <div className="space-y-4 px-5" data-testid="fleet-plugin-attach-form">
            {changed && (
              <Alert variant="warning" data-testid="fleet-plugin-attach-changed">
                <AlertDescription>{CHANGED}</AlertDescription>
              </Alert>
            )}
            {(blocked || failure) && (
              <Alert variant="destructive" data-testid="fleet-plugin-attach-blocked">
                <AlertDescription>{failure ?? blocked}</AlertDescription>
              </Alert>
            )}
            {device && !blocked && (
              <p className="fleet-register-effect" data-testid="fleet-plugin-attach-effect" title={`Sets Device ${device.metadata.name} on MachineCapacity ${row?.name}.`}>
                {labelWithModel(device)} → {row?.label}
              </p>
            )}
          </div>
        </Dialog.Body>
        <Dialog.Footer className="border-t">
          <Button type="quaternary" theme="outline" htmlType="button" onClick={close} disabled={write.isPending}>
            Cancel
          </Button>
          <Button type="primary" htmlType="button" onClick={() => void save()} disabled={live.isPending || !!blocked || write.isPending} loading={write.isPending}>
            {live.isPending ? 'Reading…' : write.isPending ? 'Saving…' : 'Attach'}
          </Button>
        </Dialog.Footer>
      </Dialog.Content>
    </Dialog>
  );
}
