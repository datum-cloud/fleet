import { render, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { Device, DeviceHostReport } from '../../../shared/fleet-api';
import { fixtureHostReport } from '../lib/host-report-fixtures';
import { FIXTURE_NAMES, inventoryFixture } from '../lib/inventory-fixtures';
import { HostNetworkPorts } from './host-network-ports';

const server = (): Device => ({ ...structuredClone(inventoryFixture.devices.find(device => device.metadata.name === FIXTURE_NAMES.server)!) });
const reportFor = (device: Device) => structuredClone(fixtureHostReport(device)!);

function show(device: Device, response: DeviceHostReport | number) {
  const fetch = vi.fn(async (_url: string) => typeof response === 'number' ? Response.json({ error: 'Failed' }, { status: response }) : Response.json({ data: response }));
  vi.stubGlobal('fetch', fetch);
  const view = render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><HostNetworkPorts device={device} /></QueryClientProvider>);
  return { ...view, fetch };
}
const row = async (name: string) => within((await screen.findByRole('cell', { name })).closest('tr')!).getAllByRole('cell').map(cell => cell.textContent);

afterEach(() => vi.unstubAllGlobals());

describe('Network ports a server reports', () => {
  it('shows each port with its card, and names the source', async () => {
    const device = server();
    const report = reportFor(device);
    const { fetch } = show(device, report);
    expect(await row('enp1s0f0np0')).toEqual(['enp1s0f0np0', report.spec.networkPorts![0].macAddress, 'Example 25G network card', '0000:01:00.0', '8086:159b', 'ice', '4.80', '25 Gb/s', 'Up']);
    expect(screen.getByRole('heading')).toHaveTextContent(/reported by the running system, /);
    expect(String(fetch.mock.calls[0][0])).toContain(`/devicehostreports/${device.metadata.name}`);
  });

  it('shows a value the server did not report as Unknown', async () => {
    const device = server();
    const report = reportFor(device);
    report.spec.networkPorts = [{ name: 'eth9', macAddress: '00:00:5e:00:53:99' }];
    show(device, report);
    expect(await row('eth9')).toEqual(['eth9', '00:00:5e:00:53:99', ...Array(7).fill('Unknown')]);
  });

  it('hides the ports of a report from another system', async () => {
    const device = server();
    const report = reportFor(device);
    report.spec.systemUUID = '00000000-0000-4000-8000-0000000000ff';
    show(device, report);
    expect(await screen.findByText(/^Not shown: The report came from system 00000000-0000-4000-8000-0000000000ff/)).toBeVisible();
    expect(screen.queryByRole('table')).toBeNull();
  });

  it('says when the ports were not read', async () => {
    const device = server();
    const report = reportFor(device);
    delete report.spec.networkPorts;
    show(device, report);
    expect(await screen.findByText('Network ports were not read')).toBeVisible();
  });

  it.each([
    ['a time ahead of this clock', new Date(Date.now() + 3_600_000).toISOString(), /at a time in the future, so a clock is wrong$/],
    ['a time it cannot read', 'not-a-time', /at an unknown time$/],
    ['a time seconds ahead as fresh', new Date(Date.now() + 20_000).toISOString(), /, 0 s ago$/],
  ])('shows %s', async (_, observedAt, words) => {
    const device = server();
    const report = reportFor(device);
    report.spec.observedAt = observedAt;
    show(device, report);
    expect(await screen.findByRole('heading')).toHaveTextContent(words);
  });

  it('shows nothing without a report, or with one for an earlier Device of the same name', async () => {
    const device = server();
    const missing = show(device, 404);
    await waitFor(() => expect(missing.fetch).toHaveBeenCalled());
    expect(missing.container).toBeEmptyDOMElement();
    missing.unmount();
    const report = reportFor(device);
    report.spec.deviceRef.uid = 'an-earlier-device';
    const stale = show(device, report);
    await waitFor(() => expect(stale.fetch).toHaveBeenCalled());
    expect(stale.container).toBeEmptyDOMElement();
  });

  it('says when staff may not read the report', async () => {
    show(server(), 403);
    expect(await screen.findByText(/You don't have permission to read what this server reports/)).toBeVisible();
  });
});
