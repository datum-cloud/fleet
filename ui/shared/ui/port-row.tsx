// One network port: its name, speed and network, its addresses with Copy, and
// a mark only while it attaches or failed to, with the reason in its tooltip.
// Opening the row shows its MAC, MTU, gateway, routes and DNS.

import type { PortView } from '../machine-status';
import { NETWORK_ATTACH_WORDS, NETWORK_WORDS } from '../wording';
import { CopyButton } from './copy-button';
import { TipContent } from './tip';
import { When } from './when';
import { Badge } from '@datum-cloud/datum-ui/badge';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { ChevronRightIcon, ClockIcon, TriangleAlertIcon } from 'lucide-react';
import { useId, useState, type ReactNode } from 'react';

const W = NETWORK_WORDS;

function Mark({ port, now }: { port: PortView; now: number }) {
  if (port.state !== 'waiting' && port.state !== 'failing') return null;
  const failing = port.state === 'failing';
  const words = port.step && Object.prototype.hasOwnProperty.call(NETWORK_ATTACH_WORDS, port.step.type) ? NETWORK_ATTACH_WORDS[port.step.type as keyof typeof NETWORK_ATTACH_WORDS] : undefined;
  const tip = (
    <TipContent title={failing ? W.failingTitle : W.waitingTitle} time={port.step?.since && <>{W.since} <When at={port.step.since} form="absolute" now={now} /></>}>
      {words?.[port.state]}
    </TipContent>
  );
  return (
    <Tooltip message={tip}>
      <span className="inline-flex cursor-default" tabIndex={0}>
        <Badge
          type={failing ? 'danger' : 'muted'}
          theme="light"
          className="fleet-chip shrink-0 gap-1 rounded-full whitespace-nowrap"
          data-tone={failing ? 'danger' : 'quiet'}
          data-testid="fleet-port-mark"
          data-state={port.state}>
          {failing ? <TriangleAlertIcon size={12} aria-hidden /> : <ClockIcon size={12} aria-hidden />}
          {failing ? W.failing : W.waiting}
        </Badge>
      </span>
    </Tooltip>
  );
}

function Fact({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="fleet-port-fact">
      <dt className="text-muted-foreground">{label}</dt>
      <dd className="flex min-w-0 flex-col">{children}</dd>
    </div>
  );
}

const Mono = ({ children }: { children: ReactNode }) => <span className="font-mono text-xs wrap-anywhere">{children}</span>;

export function PortRow({ port, now, children }: {
  port: PortView;
  now: number;
  /** Staff extras, after the port's own facts. */
  children?: ReactNode;
}) {
  const [open, setOpen] = useState(false);
  const id = useId();
  const facts: [string, ReactNode][] = [];
  if (port.mac) facts.push([W.mac, <Mono>{port.mac}</Mono>]);
  if (port.mtu) facts.push([W.mtu, port.mtu]);
  if (port.gateways.length) facts.push([W.gateway, port.gateways.map((g) => <Mono key={g}>{g}</Mono>)]);
  if (port.routes.length) facts.push([W.routes, port.routes.map((r, i) => <Mono key={i}>{W.route(r.destination, r.gateway)}</Mono>)]);
  if (port.dns.length) facts.push([W.dns, port.dns.map((d) => <Mono key={d}>{d}</Mono>)]);
  if (port.searchDomains.length) facts.push([W.search, port.searchDomains.map((d) => <Mono key={d}>{d}</Mono>)]);
  const opens = facts.length > 0 || !!children;
  const name = <span className="font-medium">{port.name}</span>;
  return (
    <li className="fleet-port" data-testid="fleet-port" data-state={port.state}>
      <div className="fleet-port-head">
        {opens ? (
          <button
            type="button"
            className="fleet-port-toggle"
            aria-expanded={open}
            aria-controls={id}
            aria-label={W.details(port.name)}
            onClick={() => setOpen((was) => !was)}>
            <ChevronRightIcon size={14} aria-hidden className="fleet-port-chevron" />
            {name}
          </button>
        ) : (
          <span className="fleet-port-toggle">
            <span className="fleet-port-chevron" aria-hidden />
            {name}
          </span>
        )}
        {port.speed && <span className="text-muted-foreground text-sm">{port.speed}</span>}
        {port.network ? <span className="text-sm wrap-anywhere">{port.network}</span> : <span className="text-muted-foreground text-sm">{W.notConnected}</span>}
        <Mark port={port} now={now} />
      </div>
      {port.addresses.length > 0 && (
        <ul className="fleet-port-addresses">
          {port.addresses.map((a) => (
            <li key={a.address} data-testid="fleet-port-address" data-public={a.public || undefined}>
              <span className="flex min-w-0 flex-wrap items-baseline gap-x-2">
                <Mono>{a.address}</Mono>
                {a.public && <span className="text-muted-foreground text-xs">{W.public}</span>}
              </span>
              <CopyButton value={a.address} />
            </li>
          ))}
        </ul>
      )}
      {opens && (
        <dl id={id} className="fleet-port-facts" hidden={!open}>
          {facts.map(([label, value]) => (
            <Fact key={label} label={label}>
              {value}
            </Fact>
          ))}
          {children}
        </dl>
      )}
    </li>
  );
}
