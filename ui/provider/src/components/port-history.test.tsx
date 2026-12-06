import { render, screen } from '@testing-library/react';
import { expect, it } from 'vitest';
import { PortHistory } from './port-history';

it('joins adjacent verified intervals but starts a new trace after a gap', () => {
  render(<PortHistory now={600} samples={[{ start: 0, end: 60, rx: 0, tx: 2 }, { start: 60, end: 120, rx: 4, tx: 2 }, { start: 300, end: 360, rx: 1, tx: 0 }]} />);
  const trace = (name: RegExp) => screen.getByRole('img', { name }).querySelector('path[fill="none"]');
  expect(trace(/^RX /)).toHaveAttribute('d', 'M0 84H24 V4H48 M120 64H144');
  expect(trace(/^TX /)).toHaveAttribute('d', 'M0 44H24 V44H48 M120 84H144');
});
