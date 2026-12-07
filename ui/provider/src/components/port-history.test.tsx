import { render, screen, waitFor } from '@testing-library/react';
import { expect, it, vi } from 'vitest';
import { PortHistory, trafficIntervalAt, trafficPoints, trafficScale } from './port-history';

const samples = [{ start: 30, end: 60, rx: 0, tx: 2 }, { start: 60, end: 120, rx: 4, tx: 2 }, { start: 300, end: 360, rx: 1, tx: 0 }];

it('keeps zeros and interval boundaries without padding the window or filling gaps', () => {
  expect(trafficPoints(samples)).toEqual([
    { time: 30, rx: 0, tx: 2 }, { time: 60, rx: 4, tx: 2 }, { time: 120, rx: 4, tx: 2 },
    { time: 210, rx: null, tx: null }, { time: 300, rx: 1, tx: 0 }, { time: 360, rx: 1, tx: 0 },
  ]);
});

it('selects the tooltip interval at zero, a shared edge, a gap and the final endpoint', () => {
  expect([30, 60, 210, 360].map(time => trafficIntervalAt(samples, time)?.rx)).toEqual([0, 4, undefined, undefined]);
});

it('mirrors receive above and transmit below one zero line, with gaps left open, at port-card width', async () => {
  const size = vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockReturnValue(new DOMRect(0, 0, 250, 168));
  try {
    render(<PortHistory now={600} samples={samples} />);
    const chart = screen.getByRole('img', { name: 'Traffic interval rates, last 10 minutes. RX above zero, TX below. Scale: 5 b/s each way.' });
    await waitFor(() => expect(chart.querySelectorAll('.recharts-area-curve')).toHaveLength(2));
    const [rx, tx] = Array.from(chart.querySelectorAll('.recharts-area-curve'), curve => {
      const path = curve.getAttribute('d')!;
      expect(path.match(/M/g)).toHaveLength(2);
      return Array.from(path.matchAll(/[ML]([\d.-]+),([\d.-]+)/g), match => [Number(match[1]), Number(match[2])]);
    });
    expect(Array.from(document.querySelectorAll('.inventory-traffic-scale'), label => label.textContent)).toEqual(['RX 5 b/s', 'TX 5 b/s']);
    expect(chart.querySelectorAll('.recharts-reference-line-line')).toHaveLength(3);
    expect(Array.from(chart.querySelectorAll('text'), text => text.textContent)).toEqual(['10 min ago', '5 min ago', 'Now']);
    const zero = rx[0][1];
    const top = rx[2][1];
    expect(rx[1][0]).toBeGreaterThan(rx[0][0]);
    expect(rx[1][1]).toBe(zero);
    expect(rx[2][0]).toBe(rx[1][0]);
    expect(top).toBeLessThan(zero);
    expect(tx[0][1]).toBeCloseTo(zero + (zero - top) / 2, 2);
    expect(tx[tx.length - 1][1]).toBeCloseTo(zero, 2);
  } finally { size.mockRestore(); }
});

it('rounds the scale up to leave a quarter of headroom above the peak', () => {
  expect([0, 4, 128_700, 800_000, 1_000_000].map(trafficScale)).toEqual([1.5, 5, 200_000, 1_000_000, 1_500_000]);
});
