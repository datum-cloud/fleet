import { render, screen, within } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { describe, expect, it } from 'vitest';
import { OPERATION_BANNER_WORDS as W } from '../../../../shared/wording';
import { fixtureDeviceOperations, type DeviceOperationFixture } from '../../lib/operation-fixtures';
import { operationBanner } from '../../lib/operation-banner';
import { operationRecord, type OperationRecord } from '../../lib/operations';
import { OperationBannerRow } from './operation-banner';

// Synthetic operations only, drawn at one fixed time.
const NOW = Date.parse('2026-12-10T12:00:00Z');
const fixtures = fixtureDeviceOperations(NOW);
const record = (key: DeviceOperationFixture) => operationRecord(fixtures[key].kind, fixtures[key].raw);
const draw = (operation: OperationRecord, href = '/plugins/metal/operations?op_server=node7') => {
  const view = operationBanner(operation, NOW, { image: 'Debian 12' })!;
  return render(<MemoryRouter><OperationBannerRow view={view} now={NOW} href={href} /></MemoryRouter>);
};
const banner = () => screen.getByTestId('fleet-plugin-operation-banner');

describe('OperationBannerRow', () => {
  const CASES: [DeviceOperationFixture, string, string, RegExp][] = [
    ['running', 'info', 'running', /^Wiping · Erasing · 30m 30s so far · Must finish by 13:29/],
    ['waiting', 'info', 'waiting', /^Install waiting to start · Waiting for the site/],
    ['stalled', 'warning', 'stalled', /^Install stalled · Installer running · No report for 25m 30s/],
    ['failed', 'danger', 'ended', /^Install failed at Writing image · Disk may have changed · 09:29/],
    ['refused', 'warning', 'ended', /^Wipe refused · Nothing sent · 07:00/],
    ['interrupted', 'warning', 'ended', /^Qualification interrupted at Powering on · Disk unchanged · 05:39/],
    ['unknown', 'warning', 'ended', /^Install result unknown at Writing image · Disk may have changed · 05:09/],
    ['stopped', 'warning', 'ended', /^Wipe stopped at Erasing · Disk may have changed · 02:29/],
  ];
  it.each(CASES)('draws %s with its tint, lead and muted details, in UTC', (key, tone, state, text) => {
    draw(record(key));
    expect(banner()).toHaveAttribute('data-tone', tone);
    expect(banner()).toHaveAttribute('data-state', state);
    expect(banner()).toHaveTextContent(text);
    // No pill: the lead is bold text.
    expect(banner().querySelector('b')).not.toBeNull();
  });

  it('puts the API\'s Next sentence after Next:, as written, then Open detail', () => {
    draw(record('failed'));
    const next = within(banner()).getByTestId('fleet-plugin-operation-banner-next');
    expect(next.textContent).toBe(fixtures.failed.raw.status!.outcome!.nextMessage);
    expect(next.parentElement).toHaveTextContent(new RegExp(`^${W.next} `));
    expect(within(banner()).getByRole('link', { name: W.open })).toHaveAttribute('href', '/plugins/metal/operations?op_server=node7');
  });

  it('shows no Next when the API wrote none', () => {
    draw(record('refused'));
    expect(within(banner()).queryByTestId('fleet-plugin-operation-banner-next')).toBeNull();
  });

  it('is one status region', () => {
    draw(record('stalled'));
    expect(screen.getAllByRole('status')).toEqual([banner()]);
  });
});
