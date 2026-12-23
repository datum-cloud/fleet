import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { MemoryRouter } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { PhysicalRecord } from '../../../shared/fleet-api';
import { ModelHardwareEdit } from './model-hardware-edit';
import { PhysicalInventory } from './physical-inventory';
import { fixtureInventory } from '../lib/inventory-fixtures';
import { InventoryOperationContext, InventoryOperationScope } from '../lib/inventory-operation';

const model: PhysicalRecord = {
  kind: 'DeviceType', metadata: { name: 'example-gpu-8u', namespace: 'default', uid: 'uid', resourceVersion: '7' },
  spec: { displayName: 'Example GPU 8U', model: 'example-gpu-8u', manufacturerRef: { name: 'example-vendor' }, modelShape: { heightUnits: 8 } },
};
const response = (data: unknown, status = 200) => ({ ok: status < 400, status, json: async () => ({ data }) });
function setup(record = model) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(<InventoryOperationContext.Provider value={new InventoryOperationScope()}><QueryClientProvider client={client}><ModelHardwareEdit model={record} /></QueryClientProvider></InventoryOperationContext.Provider>);
}
beforeEach(() => { vi.stubEnv('VITE_FLEET_FIXTURES', 'false'); vi.stubGlobal('confirm', vi.fn(() => true)); });
afterEach(() => { vi.unstubAllGlobals(); vi.unstubAllEnvs(); });

describe('declared hardware editor', () => {
  it('saves family, CPU sockets and GPUs as spec.hardware', async () => {
    const fetch = vi.fn().mockImplementation(async (_url: string, request: RequestInit) => {
      if (request.method === 'POST') return response({ status: { allowed: true } });
      if (request.method === 'PATCH') return response({ ...model, metadata: { ...model.metadata, resourceVersion: '8' }, spec: { ...model.spec, hardware: JSON.parse(request.body as string)[2].value } });
      return response(model);
    });
    vi.stubGlobal('fetch', fetch);
    setup();
    const edit = await screen.findByRole('button', { name: 'Edit hardware' });
    await waitFor(() => expect(edit).toBeEnabled());
    fireEvent.click(edit);
    const dialog = screen.getByRole('dialog');
    fireEvent.change(within(dialog).getByLabelText('Family'), { target: { value: 'GPU 8-way' } });
    fireEvent.change(within(dialog).getByLabelText('CPU sockets'), { target: { value: '2' } });
    fireEvent.change(within(dialog).getByLabelText('GPU count'), { target: { value: '8' } });
    fireEvent.change(within(dialog).getByLabelText('GPU model'), { target: { value: 'B200' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save changes' }));
    await waitFor(() => expect(screen.getByRole('status')).toHaveTextContent('Hardware saved.'));
    const patch = JSON.parse(fetch.mock.calls.find(([, request]) => request.method === 'PATCH')![1].body as string);
    expect(patch[2]).toEqual({ op: 'add', path: '/spec/hardware', value: { family: 'GPU 8-way', cpuSockets: 2, gpus: { count: 8, model: 'B200' } } });
  });

  it.each([
    ['Fleet’s own reason', 403, 'admission webhook "admission.example.test" denied the request: the server is held', 'Fleet refused it: the server is held. Nothing was saved. Reload the page to try again.'],
    ['Fleet’s own reason for a 422', 422, 'admission webhook "admission.example.test" denied the request: the server is held', 'Fleet refused it: the server is held. Nothing was saved. Reload the page to try again.'],
    ['a missing permission', 403, 'devices.example.test "srv-1" is forbidden: User "example-staff" cannot patch resource "devices"', 'Session or management access is no longer valid.'],
    ['a changed record', 422, 'secret internal detail', 'The model changed or disappeared. Refresh and reopen the form.'],
  ])('a refused save says %s', async (_, status, error, text) => {
    vi.stubGlobal('fetch', vi.fn(async (_url: string, request: RequestInit) => request.method === 'PATCH' ? { ok: false, status, json: async () => ({ error }) } : response(request.method === 'POST' ? { status: { allowed: true } } : model)));
    setup();
    const edit = await screen.findByRole('button', { name: 'Edit hardware' });
    await waitFor(() => expect(edit).toBeEnabled());
    fireEvent.click(edit);
    fireEvent.change(screen.getByLabelText('Family'), { target: { value: 'GPU 8-way' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
    await waitFor(() => expect(screen.getByRole('status').textContent).toBe(text));
  });

  it('shows a rejected value in the form and sends no PATCH', async () => {
    const fetch = vi.fn().mockImplementation(async (_url: string, request: RequestInit) => response(request.method === 'POST' ? { status: { allowed: true } } : model));
    vi.stubGlobal('fetch', fetch);
    setup();
    const edit = await screen.findByRole('button', { name: 'Edit hardware' });
    await waitFor(() => expect(edit).toBeEnabled());
    fireEvent.click(edit);
    fireEvent.change(screen.getByLabelText('GPU model'), { target: { value: 'B200' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
    await waitFor(() => expect(screen.getAllByText('A GPU model needs a GPU count.').length).toBeGreaterThan(0));
    expect(fetch.mock.calls.some(([, request]) => request.method === 'PATCH')).toBe(false);
  });

  it('is unavailable when another manager owns spec.hardware, and its hover text is the reason', () => {
    vi.stubGlobal('fetch', vi.fn());
    setup({ ...model, metadata: { ...model.metadata, managedFields: [{ manager: 'fleet-importer', fieldsV1: { 'f:spec': { 'f:hardware': {} } } }] } });
    const edit = screen.getByRole('button', { name: 'Edit hardware' });
    expect(edit).toBeDisabled();
    expect(edit).not.toHaveAttribute('title');
    expect(edit.closest('[title]')).toHaveAttribute('title', 'Declared hardware is managed by fleet-importer');
    expect(edit).toHaveAccessibleDescription('Declared hardware is managed by fleet-importer');
  });

  it('stays available when Flux owns other spec fields but not spec.hardware', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(response({ status: { allowed: true } })));
    setup({ ...model, metadata: { ...model.metadata, labels: { 'kustomize.toolkit.fluxcd.io/name': 'catalog' }, managedFields: [{ manager: 'kustomize-controller', fieldsV1: { 'f:spec': { 'f:displayName': {}, 'f:model': {} } } }] } });
    const edit = screen.getByRole('button', { name: 'Edit hardware' });
    await waitFor(() => expect(edit).toBeEnabled());
    expect(edit.closest('[title]')).toBeNull();
  });
});

describe('DeviceType page facts strip', () => {
  it('adds the declared hardware once, before the recorded size', () => {
    const inventory = fixtureInventory();
    const record = inventory.physical.find(item => item.kind === 'DeviceType' && item.metadata.name === 'example-server-1u')!;
    (record.spec as { hardware?: unknown }).hardware = { family: 'Compute 1U', cpuSockets: 2, gpus: { count: 2, model: 'L4' } };
    const { container } = render(<QueryClientProvider client={new QueryClient()}><MemoryRouter initialEntries={['/inventory?kind=DeviceType&record=example-server-1u&namespace=default']}><PhysicalInventory inventory={inventory} /></MemoryRouter></QueryClientProvider>);
    const summary = container.querySelector('.inventory-record-summary') as HTMLElement;
    expect(summary).toHaveTextContent(/^Example Compute Co. · EX-C1 · Server · Compute 1U · 2× L4 · 2× CPU · 1U · Full depth$/);
    expect(within(summary).getByText('Compute 1U')).toHaveAttribute('title', 'Declared by staff');
  });
});
