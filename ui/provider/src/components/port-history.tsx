import { formatRate, portHistory, type TrafficMinutes } from '../lib/network-traffic';

export function PortHistory({ samples, now, minutes = 10 }: { samples: ReturnType<typeof portHistory>; now: number; minutes?: TrafficMinutes }) {
  const label = minutes >= 60 ? `${minutes / 60} h` : `${minutes} min`;
  if (!samples.length) return <p>Traffic history · No verified intervals in the last {label}</p>;
  const peak = samples.reduce((max, sample) => Math.max(max, sample.rx, sample.tx), 0);
  const position = (time: number) => (time - (now - minutes * 60)) * 240 / (minutes * 60);
  return <figure className="inventory-traffic-history">
    <figcaption><strong>Traffic history</strong> · Last {label}</figcaption>
    {(['rx', 'tx'] as const).map(direction => {
      const limit = Math.max(1, peak);
      const steps = samples.map((sample, index) => {
        const level = 84 - sample[direction] / limit * 80;
        const start = samples[index - 1]?.end === sample.start ? `V${level}` : `M${position(sample.start)} ${level}`;
        return `${start}H${position(sample.end)}`;
      }).join(' ');
      return <div key={direction} className="inventory-traffic-series">
        <div className="inventory-traffic-key"><strong>{direction === 'rx' ? 'Receive' : 'Transmit'}</strong>
          <span>{direction.toUpperCase()} · peak {formatRate(Math.max(...samples.map(sample => sample[direction])))}</span></div>
        <div className="inventory-traffic-grid">
          <div aria-hidden="true" className="inventory-traffic-rates"><span>{formatRate(limit)}</span><span>{formatRate(limit / 2)}</span><span>0 b/s</span></div>
          <svg viewBox="0 0 240 88" preserveAspectRatio="none" role="img" aria-label={`${direction.toUpperCase()} interval rates, last ${minutes} minutes. Scale: zero to ${formatRate(limit)}.`}>
            <path d="M0 4H240 M0 44H240 M0 84H240" stroke="currentColor" opacity="0.2" vectorEffect="non-scaling-stroke" />
            <path d={steps} fill="none" stroke={direction === 'rx' ? 'var(--primary, currentColor)' : 'currentColor'} strokeWidth="2" vectorEffect="non-scaling-stroke" />
          </svg>
          <div className="inventory-traffic-times"><span>{label} ago</span><span>{minutes / 2} min ago</span><span>Now</span></div>
        </div>
      </div>;
    })}
    <details><summary>Verified intervals</summary>
      <p>Times are UTC. Unlisted periods have no verified rate.</p>
      <ul>{samples.map(sample => <li key={sample.end}>
        {new Date(sample.start * 1000).toISOString().slice(11, 19)}–{new Date(sample.end * 1000).toISOString().slice(11, 19)}: RX {formatRate(sample.rx)}, TX {formatRate(sample.tx)}
      </li>)}</ul>
    </details>
  </figure>;
}
