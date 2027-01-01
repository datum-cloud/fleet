import { act, fireEvent, render, screen } from '@testing-library/react';
import { afterAll, beforeAll, describe, expect, it, vi } from 'vitest';
import { StaffWhen } from './staff-when';

// 23:30 UTC on 9 Dec is 10 Dec in most zones east of it: the time shown must not follow the browser.
const AT = '2026-12-09T23:30:00Z';
const NOW = Date.parse('2026-12-09T23:45:00Z');

// CI runners default to UTC, where a local time reads the same. Kolkata is east of UTC all year.
beforeAll(() => { vi.stubEnv('TZ', 'Asia/Kolkata'); });
afterAll(() => { vi.unstubAllEnvs(); });

describe('StaffWhen', () => {
  it('runs in a browser zone other than UTC', () => {
    expect(new Intl.DateTimeFormat().resolvedOptions().timeZone).toMatch(/^Asia\/(Kolkata|Calcutta)$/);
  });

  it('shows an absolute time in UTC, whatever the browser zone', () => {
    render(<StaffWhen at={AT} form="absolute" now={NOW} />);
    const when = screen.getByTestId('fleet-when');
    expect(when).toHaveAttribute('data-form', 'absolute');
    expect(when).toHaveTextContent(/^23:30$/);
  });

  it('names the zone in the tooltip', async () => {
    render(<StaffWhen at={AT} form="absolute" now={NOW} />);
    await act(async () => { fireEvent.focus(screen.getByTestId('fleet-when')); });
    expect((await screen.findAllByText('UTC (UTC)')).length).toBeGreaterThan(0);
  });

  it('shows a relative time, and nothing for a missing or unreadable one', () => {
    render(<><StaffWhen at={AT} form="relative" now={NOW} /><StaffWhen at={undefined} form="absolute" /><StaffWhen at="not a time" form="absolute" /></>);
    expect(screen.getAllByTestId('fleet-when')).toHaveLength(1);
    expect(screen.getByTestId('fleet-when')).toHaveAttribute('data-form', 'relative');
  });
});
