import { afterEach, describe, expect, it, vi } from 'vitest';
import type { PhysicalRecord } from '../../../shared/fleet-api';
import { canEditModelHardware, modelHardwareFields, modelHardwarePayload, modelHardwareSummary, saveModelHardware, type ModelHardware } from './model-hardware';
import { INVENTORY_FIELD_MANAGER } from './inventory-management';
import { InventoryOperationScope } from './inventory-operation';

const model = (hardware?: ModelHardware, heightUnits?: number, extra: Partial<PhysicalRecord['metadata']> = {}): PhysicalRecord => ({
  kind: 'DeviceType', metadata: { name: 'example-gpu-8u', namespace: 'default', uid: 'uid', resourceVersion: '7', ...extra },
  spec: { displayName: 'Example GPU 8U', model: 'example-gpu-8u', manufacturerRef: { name: 'example-vendor' }, ...heightUnits !== undefined && { modelShape: { heightUnits } }, ...hardware && { hardware } } as PhysicalRecord['spec'],
});

describe('modelHardwareSummary', () => {
  it('formats every declared part with the recorded height', () => {
    expect(modelHardwareSummary(model({ family: 'GPU 8-way', cpuSockets: 2, gpus: { count: 8, model: 'B200' } }, 8))).toBe('GPU 8-way · 8× B200 · 2× CPU · 8U');
  });
  it('omits unknown parts', () => {
    expect(modelHardwareSummary(model({ cpuSockets: 1 }))).toBe('1× CPU');
    expect(modelHardwareSummary(model({ family: 'Compute 1U' }, 1))).toBe('Compute 1U · 1U');
    expect(modelHardwareSummary(model({ gpus: { count: 4 } }))).toBe('4× GPU');
  });
  it('is undefined when nothing is declared, even with a height', () => {
    expect(modelHardwareSummary(model(undefined, 8))).toBeUndefined();
    expect(modelHardwareSummary(model({}, 8))).toBeUndefined();
    expect(modelHardwareSummary(undefined)).toBeUndefined();
  });
});

describe('modelHardwarePayload', () => {
  it('round-trips declared fields and clears an empty form', () => {
    const hardware = { family: 'GPU 8-way', cpuSockets: 2, gpus: { count: 8, model: 'B200' } };
    expect(modelHardwarePayload(modelHardwareFields(hardware))).toEqual(hardware);
    expect(modelHardwarePayload(modelHardwareFields())).toBeUndefined();
    expect(modelHardwarePayload({ family: '  ', cpuSockets: '', gpuCount: '', gpuModel: '' })).toBeUndefined();
  });
  it.each([
    [{ cpuSockets: '9' }, /CPU sockets/], [{ cpuSockets: '1.5' }, /CPU sockets/], [{ cpuSockets: '0' }, /CPU sockets/],
    [{ gpuCount: '65' }, /GPU count/], [{ gpuModel: 'B200' }, /needs a GPU count/],
    [{ family: 'x'.repeat(33) }, /Family/], [{ gpuCount: '1', gpuModel: 'x'.repeat(64) }, /GPU model/],
  ])('rejects %o', (change, message) => {
    expect(() => modelHardwarePayload({ ...modelHardwareFields(), ...change })).toThrow(message);
  });
});

describe('canEditModelHardware', () => {
  it('allows a current inventory model nobody else declares hardware on', () => {
    expect(canEditModelHardware(model(undefined, 8, { managedFields: [{ manager: 'kubectl' }] }))).toBe(true);
  });
  it('refuses GitOps-managed models, other namespaces, and hardware another writer owns', () => {
    expect(canEditModelHardware(model(undefined, 8, { labels: { 'kustomize.toolkit.fluxcd.io/name': 'x' } }))).toBe(false);
    expect(canEditModelHardware(model(undefined, 8, { namespace: 'other' }))).toBe(false);
    expect(canEditModelHardware(model(undefined, 8, { deletionTimestamp: '2026-01-01T00:00:00Z' }))).toBe(false);
    const owned = [{ manager: 'importer', fieldsV1: { 'f:spec': { 'f:hardware': {} } } }] as never;
    expect(canEditModelHardware(model(undefined, 8, { managedFields: owned }))).toBe(false);
    const ours = [{ manager: INVENTORY_FIELD_MANAGER, fieldsV1: { 'f:spec': { 'f:hardware': {} } } }] as never;
    expect(canEditModelHardware(model(undefined, 8, { managedFields: ours }))).toBe(true);
  });
});

describe('saveModelHardware', () => {
  afterEach(() => { vi.unstubAllGlobals(); vi.unstubAllEnvs(); });
  const response = (data: unknown, status = 200) => ({ ok: status < 400, status, json: async () => ({ data }) });
  it('patches spec.hardware alone against the exact baseline and checks the readback', async () => {
    const original = model(undefined, 8);
    const fetch = vi.fn().mockImplementation(async (_url: string, request: RequestInit) => {
      if (request.method === 'POST') return response({ status: { allowed: true } });
      if (request.method === 'PATCH') {
        // The server returns keys in its own order.
        return response({ ...original, metadata: { ...original.metadata, resourceVersion: '8' }, spec: { ...original.spec, hardware: { cpuSockets: 2, family: 'GPU 8-way', gpus: { model: 'B200', count: 8 } } } });
      }
      return response(original);
    });
    vi.stubGlobal('fetch', fetch);
    vi.stubEnv('VITE_FLEET_FIXTURES', 'false');
    const saved = await saveModelHardware(original, { family: 'GPU 8-way', cpuSockets: '2', gpuCount: '8', gpuModel: 'B200' }, new InventoryOperationScope().begin());
    expect(saved.metadata.resourceVersion).toBe('8');
    const [url, request] = fetch.mock.calls.find(([, call]) => call.method === 'PATCH')!;
    expect(url).toMatch(/devicetypes\/example-gpu-8u\?fieldManager=fleet-staff-inventory-ui&fieldValidation=Strict$/);
    expect(JSON.parse(request.body as string)).toEqual([
      { op: 'test', path: '/metadata/uid', value: 'uid' },
      { op: 'test', path: '/metadata/resourceVersion', value: '7' },
      { op: 'add', path: '/spec/hardware', value: { family: 'GPU 8-way', cpuSockets: 2, gpus: { count: 8, model: 'B200' } } },
    ]);
  });
  it('removes spec.hardware when the form is cleared, and refuses a changed baseline before any write', async () => {
    const original = model({ family: 'GPU 8-way' }, 8);
    let current = original;
    const fetch = vi.fn().mockImplementation(async (_url: string, request: RequestInit) => {
      if (request.method === 'POST') return response({ status: { allowed: true } });
      if (request.method === 'PATCH') return response({ ...original, metadata: { ...original.metadata, resourceVersion: '8' }, spec: { ...original.spec, hardware: undefined } });
      return response(current);
    });
    vi.stubGlobal('fetch', fetch);
    vi.stubEnv('VITE_FLEET_FIXTURES', 'false');
    await saveModelHardware(original, modelHardwareFields(), new InventoryOperationScope().begin());
    expect(JSON.parse(fetch.mock.calls.find(([, call]) => call.method === 'PATCH')![1].body as string)[2]).toEqual({ op: 'remove', path: '/spec/hardware' });
    fetch.mockClear();
    current = { ...original, metadata: { ...original.metadata, resourceVersion: '9' } };
    await expect(saveModelHardware(original, modelHardwareFields(), new InventoryOperationScope().begin())).rejects.toMatchObject({ status: 409 });
    expect(fetch.mock.calls.some(([, call]) => call.method === 'PATCH')).toBe(false);
  });
});
