import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { Device } from '../../../shared/fleet-api';
import { FIXTURE_NAMES } from '../lib/inventory-fixtures';
import { FIXTURE_POWER_REQUEST, FIXTURE_TAKE_OFF_REQUEST, fixtureActivityQuery } from '../lib/history-fixtures';
import { ServerHistory } from './server-history';

// Synthetic fixture activity and notes; the API is a stub and nothing is written.
const device = { metadata: { name: FIXTURE_NAMES.server, namespace: 'default', uid: `synthetic-${FIXTURE_NAMES.server}` }, spec: { displayName: 'Compute a01-01', claimRef: { name: 'p' }, identity: { model: 'X' } } } as unknown as Device;

function stubApi({ notes }: { notes: 'absent' | unknown[] }) {
  const posts: { url: string; body: Record<string, unknown> }[] = [];
  vi.stubGlobal('fetch', vi.fn(async (url: string, init: RequestInit = {}) => {
    const reply = (status: number, payload: unknown) => ({ ok: status < 300, status, json: async () => payload });
    const body = init.body ? JSON.parse(String(init.body)) : undefined;
    if (url.includes('/activityqueries')) {
      // Milo answers at most 30 days per query; the fixture entries are all in the newest window.
      if (Date.now() - Date.parse(body.spec.endTime) > 86_400_000) return reply(200, { data: { status: { results: [] } } });
      const found = fixtureActivityQuery(body.spec.filter, body.spec.continue);
      return reply(200, { data: { status: { results: found.items, ...(found.next && { continue: found.next }) } } });
    }
    if (url.endsWith('/apis/fleet.datumapis.com/v1alpha1')) return reply(200, { data: { resources: notes === 'absent' ? [{ name: 'devicecustodies' }] : [{ name: 'devicecustodies' }, { name: 'assetnotes', verbs: ['create', 'get', 'list', 'watch'] }] } });
    if (url.includes('/assetnotes')) {
      if (notes === 'absent') return reply(404, { error: 'the server could not find the requested resource' });
      if ((init.method ?? 'GET') === 'POST') { posts.push({ url, body }); return reply(201, { data: { ...body, metadata: { name: 'note-new', creationTimestamp: new Date().toISOString() }, status: { author: { username: 'staff@example.com' } } } }); }
      return reply(200, { data: { items: notes, metadata: {} } });
    }
    return reply(404, { error: 'not found' });
  }));
  return posts;
}
afterEach(() => vi.unstubAllGlobals());

const show = () => render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><ServerHistory device={device} /></QueryClientProvider>);
const entry = (text: RegExp) => screen.getAllByTestId('fleet-plugin-history-entry').find((item) => text.test(item.textContent ?? ''))!;

describe('Server page › History', () => {
  it('tells a bulk power cycle and a bulk Take off sale as sentences with the actor, the reason and the request', async () => {
    stubApi({ notes: 'absent' });
    show();
    await waitFor(() => expect(screen.getAllByTestId('fleet-plugin-history-entry').length).toBeGreaterThan(3));
    const offSale = entry(/took server Compute a01-01 off sale/);
    expect(within(offSale).getByTestId('fleet-plugin-history-sentence')).toHaveTextContent('staff@example.com took server Compute a01-01 off sale');
    expect(within(offSale).getByTestId('fleet-plugin-history-reason')).toHaveTextContent('PDU swap in rack A01, change CHG-0077');
    expect(within(offSale).getByTestId('fleet-plugin-history-request')).toHaveTextContent(`Part of request ${FIXTURE_TAKE_OFF_REQUEST}`);
    expect(offSale).toHaveAttribute('data-category', 'change');
    const cycle = entry(/asked to power-cycle/);
    expect(within(cycle).getByTestId('fleet-plugin-history-reason')).toHaveTextContent('customer reported a hang, support 5521');
    expect(within(cycle).getByTestId('fleet-plugin-history-request')).toHaveTextContent(`Part of request ${FIXTURE_POWER_REQUEST}`);
    expect(cycle).toHaveAttribute('data-category', 'operation');
    // Fleet's own outcome reads as Fleet.
    expect(entry(/Power cycle of server Compute a01-01 succeeded/)).toHaveAttribute('data-actor', 'fleet');
    // The request opens every entry it wrote, across servers.
    fireEvent.click(within(offSale).getByTestId('fleet-plugin-history-request'));
    const dialog = await screen.findByTestId('fleet-plugin-history-request-dialog');
    await waitFor(() => expect(within(dialog).getByTestId('fleet-plugin-history-request-servers')).toHaveTextContent('4 servers'));
  });

  it('filters by changes, operations and notes, and by people or Fleet', async () => {
    stubApi({ notes: 'absent' });
    show();
    await waitFor(() => expect(screen.getAllByTestId('fleet-plugin-history-entry').length).toBeGreaterThan(3));
    fireEvent.click(screen.getByTestId('fleet-plugin-history-filter-operation'));
    expect(screen.getAllByTestId('fleet-plugin-history-entry').every((item) => item.dataset.category === 'operation')).toBe(true);
    fireEvent.click(screen.getByRole('button', { name: 'People' }));
    expect(screen.getAllByTestId('fleet-plugin-history-entry').map((item) => item.dataset.actor)).toEqual(['person']);
  });

  it('says notes are coming and shows no composer while the API\'s discovery does not list the note kind', async () => {
    stubApi({ notes: 'absent' });
    show();
    expect(await screen.findByTestId('fleet-plugin-notes-coming')).toHaveTextContent(/Notes are coming/);
    expect(screen.queryByTestId('fleet-plugin-note-composer')).toBeNull();
  });

  it('shows notes in the timeline and adds one with the kind, text and link; the API sets the author', async () => {
    const posts = stubApi({ notes: [{ metadata: { name: 'note-psu', creationTimestamp: new Date().toISOString() }, spec: { targetRef: { apiGroup: 'fleet.datumapis.com', kind: 'Device', name: FIXTURE_NAMES.server, uid: `synthetic-${FIXTURE_NAMES.server}` }, kind: 'Warning', text: 'PSU 2 fan noisy; ticket 1234' }, status: { author: { username: 'tech@example.com' } } },
      // A note on an earlier Device of the same name is not this one's.
      { metadata: { name: 'note-old', creationTimestamp: new Date().toISOString() }, spec: { targetRef: { apiGroup: 'fleet.datumapis.com', kind: 'Device', name: FIXTURE_NAMES.server, uid: 'synthetic-removed' }, kind: 'Info', text: 'Note on the removed server' } }] });
    show();
    await screen.findByTestId('fleet-plugin-note-composer');
    await waitFor(() => expect(entry(/PSU 2 fan noisy/)).toHaveAttribute('data-category', 'note'));
    expect(entry(/PSU 2 fan noisy/)).toHaveTextContent('Added by tech@example.com');
    expect(screen.queryByText('Note on the removed server')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Warning' }));
    fireEvent.change(screen.getByTestId('fleet-plugin-note-text'), { target: { value: 'Disk 3 replaced, ticket 1240' } });
    fireEvent.change(screen.getByTestId('fleet-plugin-note-link'), { target: { value: 'http://example.com' } });
    expect(screen.getByTestId('fleet-plugin-note-add')).toBeDisabled();
    fireEvent.change(screen.getByTestId('fleet-plugin-note-link'), { target: { value: 'https://example.com/t/1240' } });
    fireEvent.click(screen.getByTestId('fleet-plugin-note-add'));
    await waitFor(() => expect(posts).toHaveLength(1));
    expect(posts[0].body).toMatchObject({ kind: 'AssetNote', spec: { targetRef: { kind: 'Device', name: FIXTURE_NAMES.server, uid: `synthetic-${FIXTURE_NAMES.server}` }, kind: 'Warning', text: 'Disk 3 replaced, ticket 1240', links: [{ url: 'https://example.com/t/1240' }] } });
    // Nobody can name the author: the request carries none.
    expect(JSON.stringify(posts[0].body)).not.toMatch(/author/);
  });

  it('reads one 30-day window at a time, as Milo allows, and steps back a window for older entries', async () => {
    stubApi({ notes: 'absent' });
    show();
    await waitFor(() => expect(screen.getAllByTestId('fleet-plugin-history-entry').length).toBeGreaterThan(3));
    const queries = () => vi.mocked(fetch).mock.calls.filter(([url]) => String(url).includes('/activityqueries')).map(([, init]) => JSON.parse(String((init as RequestInit).body)).spec);
    const days = (spec: { startTime: string; endTime: string }) => [spec.startTime, spec.endTime].map((time) => Date.parse(time));
    const [first] = queries();
    const [start, end] = days(first);
    expect(end - start).toBe(30 * 86_400_000);
    fireEvent.click(screen.getByTestId('fleet-plugin-history-older'));
    await waitFor(() => expect(queries()).toHaveLength(2));
    // The older window joins the first exactly: the same anchor, no gap, no overlap.
    expect(days(queries()[1])).toEqual([start - 30 * 86_400_000, start]);
  });
});
