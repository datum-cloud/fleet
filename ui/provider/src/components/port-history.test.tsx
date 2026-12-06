import { render, screen, waitFor } from '@testing-library/react';
import { expect, it, vi } from 'vitest';
import { PortHistory, trafficIntervalAt, trafficPoints } from './port-history';

const samples = [{ start: 30, end: 60, rx: 0, tx: 2 }, { start: 60, end: 120, rx: 4, tx: 2 }, { start: 300, end: 360, rx: 1, tx: 0 }];

it('keeps verified zeros and interval boundaries without padding the window or filling gaps', () => {
  expect(trafficPoints(samples)).toEqual([
    { time: 30, rx: 0, tx: 2 }, { time: 60, rx: 4, tx: 2 }, { time: 120, rx: 4, tx: 2 },
    { time: 210, rx: null, tx: null }, { time: 300, rx: 1, tx: 0 }, { time: 360, rx: 1, tx: 0 },
  ]);
});

it('selects the tooltip interval at zero, a shared edge, a gap and the final endpoint', () => {
  expect([30, 60, 210, 360].map(time => trafficIntervalAt(samples, time)?.rx)).toEqual([0, 4, undefined, undefined]);
});

it('renders two disconnected traces per direction on the same scale at port-card width', async () => {
  const size = vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockReturnValue(new DOMRect(0, 0, 250, 132));
  try {
    render(<PortHistory now={600} samples={samples} />);
    const paths: number[][][] = [];
    for (const direction of ['RX', 'TX']) {
      const chart = screen.getByRole('img', { name: `${direction} interval rates, last 10 minutes. Scale: zero to 4 b/s.` });
      await waitFor(() => expect(chart.querySelector('.recharts-line-curve')?.getAttribute('d')?.match(/M/g)).toHaveLength(2));
      const path = chart.querySelector('.recharts-line-curve')!.getAttribute('d')!;
      paths.push(Array.from(path.matchAll(/[ML]([\d.-]+),([\d.-]+)/g), match => [Number(match[1]), Number(match[2])]));
    }
    const [rx, tx] = paths;
    expect(rx[1][0]).toBeGreaterThan(rx[0][0]);
    expect(rx[1][1]).toBe(rx[0][1]);
    expect(rx[2][0]).toBe(rx[1][0]);
    expect(rx[2][1]).toBeLessThan(rx[1][1]);
    expect(tx[0][1]).toBeCloseTo((rx[0][1] + rx[2][1]) / 2, 2);
  } finally { size.mockRestore(); }
});
