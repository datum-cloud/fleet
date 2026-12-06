import { formatRate, portHistory } from '../lib/network-traffic';

export function PortHistory({ samples, now }: { samples: ReturnType<typeof portHistory>; now: number }) {
  if (!samples.length) return <p>Traffic history · No verified intervals in the last 10 min</p>;
  const peak = samples.reduce((max, sample) => Math.max(max, sample.rx, sample.tx), 0);
  const position = (time: number) => (time - now + 600) / 600 * 240;
  return <figure className="my-2 text-xs">
    <figcaption><strong>Traffic history</strong> · Last 10 min · Scale 0–{formatRate(Math.max(1, peak))}</figcaption>
    {(['rx', 'tx'] as const).map(direction => <div key={direction}>
      <span>{direction.toUpperCase()} · peak {formatRate(Math.max(...samples.map(sample => sample[direction])))}</span>
      <svg viewBox="0 0 240 36" preserveAspectRatio="none" className="block w-full max-h-16" role="img" aria-label={`${direction.toUpperCase()} interval rates, last ten minutes. Scale: zero to ${formatRate(Math.max(1, peak))}.`}>
        <path d="M0 34H240" stroke="currentColor" opacity="0.15" />
        {samples.map(sample => {
          const height = 34 - sample[direction] / Math.max(1, peak) * 32;
          return <line key={sample.end} x1={position(sample.start)} x2={position(sample.end)} y1={height} y2={height} stroke="currentColor" strokeWidth="2"><title>{formatRate(sample[direction])}</title></line>;
        })}
      </svg>
    </div>)}
    <div className="flex justify-between"><span>10 min ago</span><span>Now</span></div>
    <details><summary>Verified intervals</summary>
      <p>Times are UTC. Unlisted periods have no verified rate.</p>
      <ul>{samples.map(sample => <li key={sample.end}>
        {new Date(sample.start * 1000).toISOString().slice(11, 19)}–{new Date(sample.end * 1000).toISOString().slice(11, 19)}: RX {formatRate(sample.rx)}, TX {formatRate(sample.tx)}
      </li>)}</ul>
    </details>
  </figure>;
}
