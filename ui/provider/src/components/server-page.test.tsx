// The Server page (slice 6): staff answer "is it OK, and who is using it?"
// from one page, for a healthy server, one needing action, one in use and one
// Fleet has no summary for; a Device that is not a server keeps the Device
// page. Summaries are the preview's own (summaries.json, derived by Fleet's
// projector), so nothing here computes a verdict.
import { fireEvent, render, screen, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { MemoryRouter } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { HEALTH_WORDS, SALE_WORDS, SERVER_PAGE, STAGES } from '../../../shared/wording';
import { PhysicalInventory } from './physical-inventory';
import { PLUGIN_ID, PROVIDER_PROJECT } from '../lib/api';
import { FIXTURE_INVENTORY_CAPACITIES, FIXTURE_INVENTORY_OFFERING } from '../lib/fixtures';
import { FIXTURE_ALLOCATIONS } from '../lib/machine-fixtures';
import { fixtureInventory } from '../lib/inventory-fixtures';
import { SERVER_STATUS_QUERY_KEY, SUMMARY_MAX_AGE_MS, type RawServerStatus } from '../lib/server-status';
import { fixtureServerStatuses } from '../lib/server-status-fixtures';
import { toMachineCapacity, toMachineOffering } from '../types';

const BASE = '/plugins/metal/inventory';
const HEALTHY = 'example-srv-a02-03';
const NEEDS_ACTION = 'example-srv-a01-05';
const IN_USE = 'example-srv-a01-01';
const NO_SUMMARY = 'example-srv-a03-01';

// The fixture summaries hold one for every Device; this one has none, as a server Fleet has not written a summary for.
const withoutSummary = (name: string) => fixtureServerStatuses().filter(status => status.metadata.name !== name);

function show(name: string, { tab, summaries = withoutSummary(NO_SUMMARY), salePermission = { allowed: true } }: { tab?: string; summaries?: RawServerStatus[]; salePermission?: { allowed: boolean; reason?: string } } = {}) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData([PLUGIN_ID, 'machinecapacities', PROVIDER_PROJECT], FIXTURE_INVENTORY_CAPACITIES.map(toMachineCapacity));
  client.setQueryData([PLUGIN_ID, 'machineallocations', PROVIDER_PROJECT], FIXTURE_ALLOCATIONS);
  client.setQueryData([PLUGIN_ID, 'machineofferings', PROVIDER_PROJECT], [toMachineOffering(FIXTURE_INVENTORY_OFFERING)]);
  client.setQueryData(SERVER_STATUS_QUERY_KEY, summaries);
  client.setQueryData([PLUGIN_ID, 'sale-permission', 'default'], salePermission);
  // The host labels a project "Organization / Project".
  client.setQueryData([PLUGIN_ID, 'project-label', 'example-project-alpha'], 'Example Org / Alpha');
  client.setQueryData([PLUGIN_ID, 'project-label', 'example-project-bravo'], 'Example Org / Bravo');
  vi.stubGlobal('fetch', vi.fn(async () => Response.json({ error: 'Not found' }, { status: 404 })));
  const query = `?kind=Device&record=${name}&namespace=default${tab ? `&tab=${tab}` : ''}`;
  return render(<QueryClientProvider client={client}><MemoryRouter initialEntries={[`${BASE}${query}`]}><PhysicalInventory inventory={fixtureInventory()} /></MemoryRouter></QueryClientProvider>);
}

afterEach(() => { vi.unstubAllGlobals(); });

const okCard = () => within(screen.getByTestId('fleet-plugin-server-ok'));
const whoCard = () => within(screen.getByTestId('fleet-plugin-server-who'));
const fact = (card: ReturnType<typeof okCard>, label: string) => card.getByText(label, { selector: 'dt' }).nextElementSibling as HTMLElement;
/** The health pill in the "Is it OK?" panel's head. */
const okHealth = () => screen.getByTestId('fleet-plugin-server-ok').querySelector('h2')!.parentElement as HTMLElement;
const current = () => screen.getByTestId('fleet-plugin-server-ladder').querySelector('[aria-current="step"]');
const W = SERVER_PAGE;

describe('Server page: is it OK, and who is using it?', () => {
  it('reads a healthy, free server as OK with nothing to do and no holder', () => {
    show(HEALTHY);
    expect(current()).toHaveTextContent(/^Offered/);
    expect(screen.getByTestId('fleet-plugin-server-ladder').querySelectorAll('li')).toHaveLength(STAGES.length);
    expect(okHealth()).toHaveTextContent(HEALTH_WORDS.ok.staff);
    expect(fact(okCard(), W.ok.reason)).toHaveTextContent('Free for any project with an offering for its pool.');
    expect(screen.getByTestId('fleet-plugin-server-next')).toHaveTextContent(`${W.ok.next} ${W.ok.nothing}`);
    expect(fact(whoCard(), W.who.holder)).toHaveTextContent(/^No one$/);
    expect(whoCard().queryByText(W.who.customer, { selector: 'dt' })).toBeNull();
  });

  it('reads a server that needs action with its reason and one next step', () => {
    show(NEEDS_ACTION);
    expect(current()).toHaveTextContent(/^Qualified/);
    expect(okHealth()).toHaveTextContent(HEALTH_WORDS['needs-action'].staff);
    expect(fact(okCard(), W.ok.reason)).toHaveTextContent("The management controller's TLS key has not been approved.");
    const next = screen.getByTestId('fleet-plugin-server-next');
    expect(next).toHaveAttribute('data-tone', 'action');
    expect(next).toHaveTextContent('Approve the BMC key');
  });

  it('names the customer, project and Machine of a server in use, with links', () => {
    show(IN_USE);
    expect(current()).toHaveTextContent(/^In use/);
    expect(fact(whoCard(), W.who.holder)).toHaveTextContent(/^Customer$/);
    expect(fact(whoCard(), W.who.customer)).toHaveTextContent(/^Example Org$/);
    expect(whoCard().getByRole('link', { name: 'Alpha' })).toHaveAttribute('href', '/plugins/metal/machines?project=example-project-alpha');
    expect(whoCard().getByRole('link', { name: 'web-01' }).getAttribute('href')).toContain('machine=web-01');
    expect(fact(whoCard(), W.who.allocation)).toHaveTextContent('Active');
    // The reason reads the project by its label, as the Servers page does.
    expect(fact(okCard(), W.ok.reason)).toHaveTextContent('Used by web-01 in Example Org / Alpha');
  });

  it('reads health Unknown with one line when Fleet has no summary, and takes the rest from the records the header shows', () => {
    show(NO_SUMMARY);
    // The ladder marks the stage the records imply, and says so.
    expect(current()).toHaveTextContent(W.records.hint);
    expect(screen.getByTestId('fleet-plugin-server-badges')).toHaveTextContent(new RegExp(`${HEALTH_WORDS.unknown.staff}$`));
    expect(okHealth()).toHaveTextContent(HEALTH_WORDS.unknown.staff);
    // One quiet line, not Unknown in every row; no next step is offered without the summary.
    expect(screen.getByTestId('fleet-plugin-server-summary-missing')).toHaveTextContent(W.records.summaryMissing);
    expect(screen.queryByTestId('fleet-plugin-server-next')).toBeNull();
    expect(okCard().queryByText(W.ok.nothing)).toBeNull();
  });

  it('keeps the holder and Machine the records show when the summary goes stale, marked as from records', () => {
    const old = fixtureServerStatuses(Date.now() - SUMMARY_MAX_AGE_MS - 60_000);
    show(IN_USE, { summaries: old });
    expect(okHealth()).toHaveTextContent(HEALTH_WORDS.unknown.staff);
    expect(screen.getByTestId('fleet-plugin-server-summary-missing')).toBeInTheDocument();
    expect(fact(whoCard(), W.who.holder)).toHaveTextContent(`Customer · ${W.records.hint}`);
    expect(whoCard().getByRole('link', { name: 'web-01' })).toBeInTheDocument();
    expect(current()).toHaveTextContent(/^In use/);
    expect(screen.queryByTestId('fleet-plugin-server-next')).toBeNull();
    // The header's Sale badge says the same stage, from the same records, never only Unknown.
    const sale = screen.getByTestId('fleet-plugin-device-usage').querySelector('[data-from="records"]');
    expect(sale).toHaveTextContent(new RegExp(`^In use · ${HEALTH_WORDS.unknown.staff} · ${W.records.hint}$`));
  });
});

describe('Server page: header actions', () => {
  it('shows Qualify and the unbuilt More actions disabled, each with its reason', async () => {
    show(HEALTHY);
    const actions = within(screen.getByTestId('fleet-plugin-server-actions'));
    const qualify = actions.getByRole('button', { name: W.actions.qualify });
    expect(qualify).toBeDisabled();
    expect(qualify).toHaveAccessibleDescription(W.notBuilt.qualify);
    expect(actions.getByRole('button', { name: W.actions.edit })).toBeInTheDocument();
    fireEvent.keyDown(actions.getByRole('button', { name: W.actions.moreLabel }), { key: 'Enter' });
    const menu = within(await screen.findByRole('menu'));
    expect(menu.getByRole('menuitem', { name: W.actions.copyCli })).not.toHaveAttribute('aria-disabled', 'true');
    for (const [label, reason] of [[W.actions.reserve, W.notBuilt.reserve], [W.actions.retire, W.notBuilt.retire]]) {
      const item = menu.getByRole('menuitem', { name: new RegExp(`^${label}`) });
      expect(item).toHaveAttribute('aria-disabled', 'true');
      expect(item).toHaveTextContent(reason);
    }
  });
});

describe('Server page: Put up for sale / Take off sale', () => {
  it('offers Take off sale on a server that is for sale, and opens the sale dialog', async () => {
    show(HEALTHY);
    const button = within(screen.getByTestId('fleet-plugin-server-actions')).getByRole('button', { name: W.actions.takeOffSale });
    expect(button).toBeEnabled();
    fireEvent.click(button);
    expect(await screen.findByTestId('fleet-plugin-sale-dialog')).toBeInTheDocument();
    expect(screen.getByRole('dialog')).toHaveTextContent(SALE_WORDS.title(SALE_WORDS.takeOff, ''));
  });

  it('disables it with the reason when the staff user may not patch sale records', () => {
    show(HEALTHY, { salePermission: { allowed: false, reason: SALE_WORDS.denied } });
    const button = within(screen.getByTestId('fleet-plugin-server-actions')).getByRole('button', { name: W.actions.takeOffSale });
    expect(button).toBeDisabled();
    expect(button).toHaveAccessibleDescription(SALE_WORDS.denied);
  });
});

describe('Server page: tabs', () => {
  it("has Overview, Hardware & cabling, Operations and History, with History the server's timeline", () => {
    show(HEALTHY, { tab: 'history' });
    const tabs = within(screen.getByRole('tablist', { name: /details$/ }));
    expect(tabs.getAllByRole('tab').map(tab => tab.textContent?.replace(/\s*\d+$/, ''))).toEqual([W.tabs.overview, W.tabs.hardware, W.tabs.operations, W.tabs.history]);
    expect(within(screen.getByTestId('fleet-plugin-server-history')).getByRole('region', { name: /^History/ })).toBeInTheDocument();
  });

  it('lists uplinks from Cable records, naming the switch port, and an uncabled port as Not recorded', () => {
    const uplinks = () => within(screen.getByRole('table', { name: W.hardware.uplinks })).getAllByRole('row').slice(1).map(row => within(row).getAllByRole('cell').map(cell => cell.textContent));
    const view = show(IN_USE, { tab: 'hardware' });
    expect(uplinks()[0]).toEqual(['Ethernet 0', 'Leaf a01 › swp1', '25 Gb/s', 'Up', W.hardware.notReported]);
    // Two Cables name Ethernet 1: the records disagree, and no peer is picked.
    expect(uplinks()[1][1]).toBe('Records disagree');
    view.unmount();
    show(HEALTHY, { tab: 'hardware' });
    expect(uplinks().map(([, peer]) => peer)).toContain(W.hardware.notRecorded);
  });

  it('follows each PSU to its feed and PDU outlet, with draw Not reported until a collector reports it', () => {
    show(IN_USE, { tab: 'hardware' });
    const power = within(screen.getByRole('table', { name: W.hardware.power }));
    const rows = power.getAllByRole('row').slice(1).map(row => within(row).getAllByRole('cell').map(cell => cell.textContent));
    expect(rows.length).toBeGreaterThan(0);
    expect(rows.some(([, , outlet]) => / › /.test(outlet ?? ''))).toBe(true);
    for (const row of rows) expect(row[4]).toBe(W.hardware.notReported);
    expect(screen.getByRole('region', { name: W.hardware.sensors })).toHaveTextContent(W.hardware.notReported);
  });
});

describe('Device page for a Device that is not a server', () => {
  it('keeps the plain Device page: no ladder, no answer cards, the Location tab', () => {
    show('example-leaf-a01');
    expect(screen.queryByTestId('fleet-plugin-server-ladder')).toBeNull();
    expect(screen.queryByTestId('fleet-plugin-server-ok')).toBeNull();
    expect(screen.queryByTestId('fleet-plugin-server-actions')).toBeNull();
    expect(within(screen.getByRole('tablist', { name: /details$/ })).getByRole('tab', { name: 'Location' })).toBeInTheDocument();
  });
});
