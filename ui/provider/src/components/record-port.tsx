// The confirm step of Add to record, inside Install settings: what will be
// written to the Device record, after reading it again and checking that no
// other Device has the MAC address. The checks and the write are in lib/record-port.ts.
import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { Button } from '@datum-cloud/datum-ui/button';
import { Dialog } from '@datum-cloud/datum-ui/dialog';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useContext, useEffect, useLayoutEffect, useRef, useState } from 'react';
import type { Device } from '../../../shared/fleet-api';
import { INSTALL_SETTINGS_WORDS as I } from '../../../shared/wording';
import { ApiError, PLUGIN_ID, PROVIDER_PROJECT } from '../lib/api';
import { fleetRefusal } from '../lib/failure';
import { InventoryOperationContext, InventoryOperationGenerationContext, InventoryOperationInvalidated, InventoryOperationReadyContext, InventoryOperationScope } from '../lib/inventory-operation';
import { PortCheckError, imported, openRecordPort, recordPort, type UnrecordedPort } from '../lib/record-port';
import { FactRows } from './fleet-ui';

const A = I.addPort;

function failureOf(error: unknown, sent: boolean): string {
  if (error instanceof InventoryOperationInvalidated) return error.dispatched ? A.outcome.unknown : A.outcome.sessionChanged;
  if (error instanceof PortCheckError) return error.message;
  const refusal = fleetRefusal(error);
  if (refusal) return A.outcome.refusedBecause(refusal);
  if (error instanceof ApiError && error.status === 409) return A.outcome.changed;
  if (error instanceof ApiError && [401, 403].includes(error.status)) return A.outcome.denied;
  if (error instanceof ApiError && error.status === 400) return A.outcome.refused;
  return sent ? A.outcome.unknown : A.outcome.notSent;
}

/** The dialog's content while a port is being added. `onBack` returns to the settings and reads the record again. */
export function RecordPort({ label, device, port, busy, setBusy, onBack, onAdded }: {
  label: string; device: Device; port: UnrecordedPort;
  /** Held by the dialog, which does not close while the write is out. */
  busy: boolean; setBusy: (busy: boolean) => void;
  onBack: () => void; onAdded: (saved: Device) => void;
}) {
  const session = useContext(InventoryOperationContext);
  const ready = useContext(InventoryOperationReadyContext);
  const generation = useContext(InventoryOperationGenerationContext);
  const client = useQueryClient();
  const scope = useRef(new InventoryOperationScope());
  const sending = useRef(false);
  const [failure, setFailure] = useState<string>();
  const opened = useQuery({ queryKey: [PLUGIN_ID, 'record-port', device.metadata.uid, port.mac], queryFn: () => openRecordPort(device, port), staleTime: 0, gcTime: 0, retry: false, refetchOnWindowFocus: false });
  useEffect(() => () => scope.current.invalidate(), []);
  useLayoutEffect(() => { scope.current.invalidate(); }, [session, generation]);
  useLayoutEffect(() => {
    const invalidate = () => scope.current.invalidate();
    window.addEventListener('pagehide', invalidate);
    return () => window.removeEventListener('pagehide', invalidate);
  }, []);

  const problem = failure ?? (opened.error ? failureOf(opened.error, false) : undefined);
  const send = async () => {
    if (!opened.data || failure || !ready || sending.current) return;
    sending.current = true;
    scope.current = new InventoryOperationScope();
    const operation = scope.current.begin(session);
    setBusy(true);
    try {
      onAdded(await recordPort(opened.data, port, operation));
    } catch (error) {
      setFailure(failureOf(error, operation.sent));
    } finally {
      sending.current = false;
      setBusy(false);
      if (operation.sent) {
        void client.invalidateQueries({ queryKey: [PLUGIN_ID, 'inventory', PROVIDER_PROJECT] });
        void client.invalidateQueries({ queryKey: [PLUGIN_ID, 'capacity-devices', PROVIDER_PROJECT] });
      }
    }
  };

  return <>
    <Dialog.Header title={A.title(label)} description={A.effect} className="border-b" />
    <Dialog.Body className="space-y-0">
      <div className="space-y-4 px-5" data-testid="fleet-plugin-record-port" aria-busy={busy || opened.isPending}>
        {problem && <Alert variant="destructive" data-testid="fleet-plugin-record-port-problem"><AlertDescription>{problem}</AlertDescription></Alert>}
        <FactRows rows={[
          { label: I.port, value: <span className="break-all">{port.name}</span> },
          { label: A.mac, value: <span className="font-mono">{port.mac}</span> },
        ]} />
        {!problem && imported(device) && <Alert variant="warning" data-testid="fleet-plugin-record-port-netbox"><AlertDescription>{A.netbox}</AlertDescription></Alert>}
      </div>
    </Dialog.Body>
    <Dialog.Footer className="border-t">
      <Button type="quaternary" theme="outline" htmlType="button" onClick={onBack} disabled={busy}>{I.back}</Button>
      <Button type="primary" htmlType="button" onClick={() => void send()} disabled={!opened.data || !!failure || !ready || busy} loading={busy} data-testid="fleet-plugin-record-port-send">{busy ? A.sending : opened.isPending ? A.checking : A.action}</Button>
    </Dialog.Footer>
  </>;
}
