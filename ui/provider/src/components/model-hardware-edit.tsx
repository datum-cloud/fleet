import { Input } from '@datum-cloud/datum-ui/input';
import { Label } from '@datum-cloud/datum-ui/label';
import { Button } from '@datum-cloud/datum-ui/button';
import { useContext, useId, useLayoutEffect, useRef, useState, type FormEvent } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { PhysicalRecord } from '../../../shared/fleet-api';
import { REFUSED_WORDS } from '../../../shared/wording';
import type { Inventory } from '../inventory';
import { ApiError, PLUGIN_ID, PROVIDER_PROJECT } from '../lib/api';
import { fleetRefusal } from '../lib/failure';
import { InventoryValidationError } from '../lib/inventory-hardware';
import { PERMISSION_QUERY_KEY } from '../lib/inventory-management';
import { useInventoryRead } from '../lib/inventory-read';
import { InventoryOperationContext, InventoryOperationGenerationContext, InventoryOperationReadyContext, InventoryOperationInvalidated, InventoryOperationScope } from '../lib/inventory-operation';
import { InventoryReferenceReadError } from '../lib/inventory-read-access';
import { modelHardware, modelHardwareBlock, modelHardwareFields, modelHardwarePermission, saveModelHardware, type ModelHardwareFields } from '../lib/model-hardware';
import { confirmInventoryDismissal, InventoryDraftGuard, InventoryForm, InventoryFormSurface } from './inventory-form-surface';

/** Sets a hardware model's declared family, CPU sockets and GPUs. It writes spec.hardware only. */
export function ModelHardwareEdit({ model, issues }: { model: PhysicalRecord; issues?: Inventory['issues'] }) {
  const client = useQueryClient();
  const session = useContext(InventoryOperationContext);
  const ready = useContext(InventoryOperationReadyContext);
  const generation = useContext(InventoryOperationGenerationContext);
  const scope = useRef(new InventoryOperationScope());
  const [baseline, setBaseline] = useState<PhysicalRecord>();
  const [open, setOpen] = useState(false);
  const [fields, setFields] = useState<ModelHardwareFields>(() => modelHardwareFields());
  const [initial, setInitial] = useState('');
  const [pending, setPending] = useState(false);
  const [blocked, setBlocked] = useState(false);
  const [needsRefresh, setNeedsRefresh] = useState(false);
  const [uncertain, setUncertain] = useState(false);
  const [message, setMessage] = useState('');
  const namespace = model.metadata.namespace ?? '';
  const block = modelHardwareBlock(model);
  const editable = !block;
  const read = useInventoryRead(() => modelHardwarePermission(namespace));
  const permission = useQuery({ queryKey: [...PERMISSION_QUERY_KEY, 'DeviceType', namespace, 'patch'], queryFn: read, enabled: editable && !!namespace, retry: false, gcTime: 600_000, staleTime: 600_000 });
  const permitted = editable && permission.data === true && !permission.error && !issues?.DeviceType;
  const allowed = ready && permitted && !permission.isFetching;
  const hintID = useId();
  const field = (key: keyof ModelHardwareFields, value: string) => setFields(previous => ({ ...previous, [key]: value }));
  useLayoutEffect(() => () => { scope.current.invalidate(); }, []);
  useLayoutEffect(() => {
    scope.current.invalidate();
    setBlocked(true); setBaseline(undefined);
  }, [model.metadata.uid, model.metadata.resourceVersion, allowed, permission.isFetching, session, generation]);
  useLayoutEffect(() => { setNeedsRefresh(false); }, [model.metadata.uid, model.metadata.resourceVersion]);
  async function save(event: FormEvent) {
    event.preventDefault();
    if (!baseline || !allowed || pending || blocked) return;
    const operation = scope.current.begin(session);
    setPending(true); setMessage('');
    try {
      await saveModelHardware(baseline, fields, operation);
      operation.assertCurrent();
      setBaseline(undefined); setOpen(false); setMessage('Hardware saved.');
      await client.invalidateQueries({ queryKey: [PLUGIN_ID, 'inventory', PROVIDER_PROJECT] });
    } catch (error) {
      const refusal = fleetRefusal(error);
      setBlocked(true); setNeedsRefresh(true);
      if (error instanceof InventoryOperationInvalidated) { setMessage(error.message); setUncertain(error.dispatched); }
      else if (error instanceof InventoryValidationError) { setBlocked(false); setNeedsRefresh(false); setMessage(error.message); }
      else if (error instanceof InventoryReferenceReadError) setMessage('The model is unavailable. No write was dispatched.');
      else if (refusal) setMessage(REFUSED_WORDS.notSaved(refusal));
      else if (error instanceof ApiError && [401, 403].includes(error.status)) setMessage('Session or management access is no longer valid.');
      else if (error instanceof ApiError && [404, 409].includes(error.status)) setMessage('The model changed or disappeared. Refresh and reopen the form.');
      else { setMessage('The save outcome is unknown. Check the model before another attempt.'); setUncertain(true); }
    } finally { setPending(false); }
  }
  const dirty = open && JSON.stringify(fields) !== initial;
  function dismiss() {
    if (!confirmInventoryDismissal(dirty, pending, uncertain)) return;
    scope.current.invalidate(); setBaseline(undefined); setOpen(false); setFields(modelHardwareFields());
  }
  const reason = block ? block : !ready || permission.isFetching ? 'Checking access…' : !permitted ? 'Needs inventory management access' : needsRefresh ? 'Refresh to retry' : '';
  const hint = reason ? { id: hintID, text: reason } : undefined;
  const status = <p role="status" className="inventory-management-status">{message || (open && blocked ? 'Close and reopen to continue.' : '')}</p>;
  return <section className="inventory-management" aria-label="Declared hardware">
    {open && <InventoryDraftGuard dirty={dirty} pending={pending} uncertain={uncertain} />}
    <InventoryFormSurface open={open && permitted} title="Declared hardware" status={status} hint={hint} onDismiss={dismiss} trigger={<Button type="secondary" theme="outline" size="small" htmlType="button" disabled={!allowed || needsRefresh} aria-describedby={hint?.id} onClick={() => {
      if (!allowed) return;
      scope.current = new InventoryOperationScope();
      const next = modelHardwareFields(modelHardware(model));
      setBaseline(structuredClone(model)); setFields(next); setInitial(JSON.stringify(next));
      setOpen(true); setBlocked(false); setMessage(''); setUncertain(false);
    }}>Edit hardware</Button>}>
      <InventoryForm onSubmit={save} message={message}>
        <fieldset className="inventory-form-gate" disabled={!allowed || blocked || pending}>
          <div className="inventory-form-grid">
            <Label>Family<Input maxLength={32} placeholder="GPU 8-way" value={fields.family} onChange={event => field('family', event.target.value)} /></Label>
            <Label>CPU sockets<Input type="number" min={1} max={8} step={1} value={fields.cpuSockets} onChange={event => field('cpuSockets', event.target.value)} /></Label>
            <Label>GPU count<Input type="number" min={1} max={64} step={1} value={fields.gpuCount} onChange={event => field('gpuCount', event.target.value)} /></Label>
            <Label>GPU model<Input maxLength={63} placeholder="B200" value={fields.gpuModel} onChange={event => field('gpuModel', event.target.value)} /></Label>
          </div>
        </fieldset>
        <div className="inventory-form-actions"><Button type="secondary" theme="outline" size="small" htmlType="button" disabled={pending} onClick={dismiss}>{uncertain ? 'Leave form' : 'Cancel'}</Button><Button type="primary" theme="solid" size="small" htmlType="submit" disabled={!allowed || pending || blocked}>{pending ? 'Saving hardware…' : 'Save changes'}</Button></div>
      </InventoryForm>
    </InventoryFormSurface>
  </section>;
}
