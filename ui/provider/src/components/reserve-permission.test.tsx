import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { capacityMenu, type CapacityTableRow } from './capacity-table';
import { useReserveDenied } from '../lib/reservation';
import { FIXTURE_CAPACITIES } from '../lib/fixtures';
import { RESERVE_WORDS } from '../../../shared/wording';
import { toMachineCapacity } from '../types';

const P = RESERVE_WORDS.permission;

afterEach(() => vi.unstubAllGlobals());

function Probe() {
  return <span data-testid="probe">{useReserveDenied() ?? 'allowed'}</span>;
}

function probe(answer: () => Promise<Response>) {
  const fetch = vi.fn((_url: string, _init?: RequestInit) => answer());
  vi.stubGlobal('fetch', fetch);
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><Probe /></QueryClientProvider>);
  return fetch;
}

const review = (status: object) => async () => Response.json({ data: { status } });

describe('Who may change reservations', () => {
  it('asks the API for the verb admission reviews', async () => {
    const fetch = probe(review({ allowed: true }));
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('allowed'));
    const [url, init] = fetch.mock.calls[0];
    expect(url).toContain('selfsubjectaccessreviews');
    expect(JSON.parse(String(init!.body)).spec.resourceAttributes).toEqual({ group: 'metal.datumapis.com', version: 'v1alpha1', resource: 'machinecapacities', namespace: 'default', verb: 'reserve' });
  });

  it.each([
    ['denied', review({ allowed: false }), P.denied],
    ['not evaluated', review({ allowed: true, evaluationError: 'authorizer unavailable' }), P.denied],
    ['failed', async () => Response.json({ error: 'unavailable' }, { status: 503 }), P.unknown],
    ['not answered yet', () => new Promise<Response>(() => {}), P.checking],
  ] as const)('blocks when the review is %s', async (_, answer, text) => {
    probe(answer);
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent(text));
  });

  it('disables every action that writes the reservation or its release choice, and no other', () => {
    const row = { ...toMachineCapacity(FIXTURE_CAPACITIES[0]), label: 'srv-a02', actions: { reserve: { reason: 'Not ready' }, change: {}, release: {}, takeBack: {}, setLocation: {}, delete: {} } } as unknown as CapacityTableRow;
    const reasons = (blocked?: string) => Object.fromEntries(capacityMenu(row, vi.fn(), vi.fn(), undefined, vi.fn(), undefined, undefined, undefined, undefined, undefined, blocked).map((entry) => [entry.key, entry.disabledReason]));
    expect(reasons()).toEqual({ 'set-location': undefined, reserve: 'Not ready', change: undefined, release: undefined, 'take-back': undefined, delete: undefined });
    expect(reasons(P.denied)).toEqual({ 'set-location': undefined, reserve: P.denied, change: P.denied, release: P.denied, 'take-back': P.denied, delete: undefined });
  });

  it('disables Delete with the reason on a reserved or adopted server only', () => {
    const base = { ...toMachineCapacity(FIXTURE_CAPACITIES[0]), reservedFor: undefined, reservedForRef: undefined, adopted: undefined, label: 'srv-a02', actions: { delete: { reason: 'Not idle' } } } as unknown as CapacityTableRow;
    const reason = (over: Partial<CapacityTableRow>, blocked?: string) => capacityMenu({ ...base, ...over }, undefined, vi.fn(), undefined, undefined, undefined, undefined, undefined, undefined, undefined, blocked)[0].disabledReason;
    const ref = { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: 'acme' };
    for (const over of [{ reservedFor: 'acme', reservedForRef: ref }, { reservedForRef: { ...ref, kind: 'Other' } }, { adopted: true }]) {
      expect(reason(over, P.denied)).toBe(RESERVE_WORDS.deleteEnds(P.denied));
      expect(reason(over)).toBe('Not idle');
    }
    expect(reason({}, P.denied)).toBe('Not idle');
    expect(reason({ reclaimOnRelease: true }, P.denied)).toBe('Not idle');
  });
});
