import { driveSummary } from '../hardware';
import type { HistoryEvent } from '../history';
import { hasServer, machinePower, type MachineDetail } from '../types';
import { MACHINE_PAGE_WORDS } from '../../../shared/wording';
import { PowerReading, useNow, When } from '../../../shared/ui';
import { Card, CardContent } from '@datum-cloud/datum-ui/card';
import type { ReactNode } from 'react';

const WORDS = MACHINE_PAGE_WORDS.details;
const SERVER = MACHINE_PAGE_WORDS.server;
const HISTORY = MACHINE_PAGE_WORDS.history;

function Row({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="fleet-detail py-2.5 text-sm">
      <dt className="text-muted-foreground">{label}</dt>
      <dd className="flex min-w-0 flex-col items-start gap-1 wrap-anywhere">{children}</dd>
    </div>
  );
}

const Note = ({ children, warn }: { children: ReactNode; warn?: boolean }) => (
  <span className={warn ? 'fleet-warn text-xs' : 'text-muted-foreground text-xs'}>{children}</span>
);

export function Details({ machine }: { machine: MachineDetail }) {
  const { acceptedProfile, machineProfile, createdAt, interfaces } = machine;
  // As on the server card, only a server the Machine has now is described.
  const held = hasServer(machine);
  const hardware = held ? machine.hardware : undefined;
  // One with no address that is ready says nothing the customer can use.
  const shown = interfaces.filter(({ addresses, ready }) => addresses.length > 0 || ready !== 'True');
  const now = useNow();
  const power = machinePower(machine, now);
  return (
    <Card size="sm" className="min-w-0" data-testid="fleet-plugin-machine-details">
      <CardContent className="flex flex-col gap-2">
        <h2 className="text-base font-semibold">{WORDS.title}</h2>
        <dl className="fleet-rows">
          <Row label={WORDS.type}>
            {acceptedProfile || machineProfile}
            {acceptedProfile && acceptedProfile !== machineProfile && <Note warn>{WORDS.typeDiffers(machineProfile)}</Note>}
          </Row>
          <Row label={WORDS.class}>{machine.machineClass}</Row>
          {!!hardware?.gpus.length && <Row label={WORDS.gpus}>{hardware.gpus.map((gpu) => <span key={gpu}>{gpu}</span>)}</Row>}
          {!!hardware?.drives.length && <Row label={WORDS.drives}>{driveSummary(hardware.drives, SERVER.sizeNotReported)}</Row>}
          {shown.length > 0 && (
            <Row label={WORDS.interfaces}>
              {shown.map(({ name, network, addresses, ready }, index) => (
                <span key={index} className="flex min-w-0 flex-col items-start gap-1" data-testid={`fleet-plugin-interface-${name ?? index}`}>
                  <span>{[name ?? WORDS.unnamedInterface, network].filter(Boolean).join(' · ')}</span>
                  {addresses.map((address) => (
                    <span key={address} className="font-mono text-xs break-all select-all">{address}</span>
                  ))}
                  {addresses.length === 0 && <Note>{WORDS.noAddress}</Note>}
                  {ready !== 'True' && <Note warn>{WORDS.notReady}</Note>}
                </span>
              ))}
            </Row>
          )}
          {held && power && (
            <Row label={WORDS.power}>
              <PowerReading power={power} now={now} />
            </Row>
          )}
          <Row label={WORDS.location}>{machine.placement ?? machine.location}</Row>
          {createdAt && (
            <Row label={WORDS.created}>
              <When at={createdAt} form="absolute" now={now} />
            </Row>
          )}
        </dl>
      </CardContent>
    </Card>
  );
}

export function History({ events, installs }: {
  events: HistoryEvent[];
  /** `failed` when the installs could not be read, so theirs may be missing or old. */
  installs: 'read' | 'loading' | 'failed';
}) {
  return (
    <Card size="sm" className="min-w-0" data-testid="fleet-plugin-machine-history">
      <CardContent className="flex flex-col gap-2">
        <h2 className="text-base font-semibold">{HISTORY.title}</h2>
        {installs !== 'read' && (
          <p role="status" className={installs === 'failed' ? 'fleet-warn text-sm' : 'text-muted-foreground text-sm'}>
            {installs === 'failed' ? HISTORY.incomplete : HISTORY.loading}
          </p>
        )}
        <ol className="fleet-rows">
          {events.map(({ id, text, time }) => (
            <li key={id} className="flex min-w-0 items-start justify-between gap-6 py-2.5 text-sm">
              <span className="min-w-0 wrap-anywhere">{text}</span>
              <span className="text-muted-foreground shrink-0">
                <When at={time} form="absolute" />
              </span>
            </li>
          ))}
        </ol>
      </CardContent>
    </Card>
  );
}
