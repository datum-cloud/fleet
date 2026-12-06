// Set Location (a server without one) and Change Location (from its Device
// page): the provider project's usable Locations, as Register server lists
// them. With exactly one, the dialog is a one-click confirm; with several, one
// select; with none, one blocked line. The capacity is read again when the
// dialog opens and the write is guarded by its version.

import { CHANGED } from './reserve-capacity-dialog';
import { FieldSelect } from './field-select';
import { PLUGIN_ID, useSetCapacityLocation, ApiError } from '../lib/api';
import { registrationLocations } from '../lib/capacity-registration';
import { displayLabel } from '../lib/display-names';
import { readFailure, writeFailure } from '../lib/failure';
import { fetchCapacity } from '../lib/reservation';
import type { MachineCapacity } from '../types';
import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { Button } from '@datum-cloud/datum-ui/button';
import { Dialog } from '@datum-cloud/datum-ui/dialog';
import { Label } from '@datum-cloud/datum-ui/label';
import { useQuery } from '@tanstack/react-query';
import { useState } from 'react';
import './capacity.css';

/** The server a Location is set for: its record and the name the page shows. */
export type LocationTarget = Pick<MachineCapacity, 'name' | 'namespace' | 'location'> & { label: string };

export function SetLocationDialog({ capacity, onClose, onDone }: { capacity: LocationTarget | undefined; onClose: () => void; onDone?: (result: string) => void }) {
  const open = !!capacity;
  const live = useQuery({ queryKey: [PLUGIN_ID, 'machinecapacity', capacity?.namespace, capacity?.name], queryFn: () => fetchCapacity(capacity!), enabled: open, staleTime: 0, gcTime: 0, retry: false });
  const locations = useQuery({ queryKey: [PLUGIN_ID, 'provider-locations'], queryFn: registrationLocations, enabled: open, staleTime: 0, retry: false });
  const write = useSetCapacityLocation();
  const [choice, setChoice] = useState<string>();
  const [changed, setChanged] = useState(false);
  const current = live.data ? live.data.location : capacity?.location;
  const usable = locations.data ?? [];
  // The only usable Location, else the one chosen, starting from the server's own.
  const location = usable.length === 1 ? usable[0].metadata.name : choice ?? current ?? '';
  const name = (value: string) => {
    const found = usable.find((item) => item.metadata.name === value);
    return found ? displayLabel(found) : value;
  };
  const close = () => {
    write.reset();
    setChoice(undefined);
    setChanged(false);
    onClose();
  };
  const reading = live.isPending || locations.isPending;
  const blocked = live.error ? readFailure(live.error).reason
    : locations.error ? `Locations could not be read: ${readFailure(locations.error).reason}.`
      : locations.data && !usable.length ? 'No Location is ready to place servers in.'
        : live.data && !live.data.resourceVersion ? 'The server was read without a version, so a write cannot be guarded.' : undefined;
  const unchanged = !!location && location === current;
  const failure = write.error && !(write.error instanceof ApiError && write.error.status === 409) ? writeFailure(write.error).reason : undefined;
  const save = async () => {
    if (!capacity || !live.data?.resourceVersion || !location) return;
    setChanged(false);
    try {
      await write.mutateAsync({ capacity: live.data, location });
    } catch (error) {
      if (error instanceof ApiError && error.status === 409) {
        setChanged(true);
        void live.refetch();
      }
      return;
    }
    onDone?.(`${capacity.label} is in ${name(location)}.`);
    close();
  };
  const verb = current ? 'Change' : 'Set';
  return (
    <Dialog open={open} onOpenChange={(next) => !next && !write.isPending && close()}>
      <Dialog.Content className="fleet-dialog w-full focus:ring-0 focus:outline-none sm:max-w-lg">
        <Dialog.Header title={`${verb} Location of ${capacity?.label ?? ''}`} className="border-b" />
        <Dialog.Body className="space-y-0">
          <div className="space-y-4 px-5" data-testid="fleet-plugin-set-location-form">
            {changed && (
              <Alert variant="warning" data-testid="fleet-plugin-set-location-changed">
                <AlertDescription>{CHANGED}</AlertDescription>
              </Alert>
            )}
            {(blocked || failure) && (
              <Alert variant="destructive" data-testid="fleet-plugin-set-location-blocked">
                <AlertDescription>{failure ?? blocked}</AlertDescription>
              </Alert>
            )}
            {!blocked && usable.length > 1 && (
              <Label>
                Location
                <FieldSelect
                  required
                  value={location}
                  onValueChange={setChoice}
                  placeholder="Choose a Location"
                  options={usable.map((item) => ({ value: item.metadata.name, label: displayLabel(item), hint: displayLabel(item) === item.metadata.name ? undefined : item.metadata.name }))}
                />
              </Label>
            )}
            {!blocked && usable.length === 1 && (
              <p className="fleet-register-effect" data-testid="fleet-plugin-set-location-effect" title={location}>
                {name(location)}
              </p>
            )}
          </div>
        </Dialog.Body>
        <Dialog.Footer className="border-t">
          <Button type="quaternary" theme="outline" htmlType="button" onClick={close} disabled={write.isPending}>
            Cancel
          </Button>
          <Button type="primary" htmlType="button" onClick={() => void save()} disabled={reading || !!blocked || !location || unchanged || write.isPending} loading={write.isPending}>
            {reading ? 'Reading…' : write.isPending ? 'Saving…' : `${verb} Location`}
          </Button>
        </Dialog.Footer>
      </Dialog.Content>
    </Dialog>
  );
}
