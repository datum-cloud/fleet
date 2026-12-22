import { driveSummary, type ServerHardware } from '../hardware';
import type { HistoryEvent } from '../history';
import { serverGone, type MachineDetail } from '../types';
import { MACHINE_PAGE_WORDS } from '../../../shared/wording';
import { Power } from './machine-status';
import { Card, CardContent } from '@datum-cloud/datum-ui/card';
import { DateTime } from '@datum-cloud/datum-ui/date-time';
import type { ReactNode } from 'react';

const WORDS = MACHINE_PAGE_WORDS.details;
const SERVER = MACHINE_PAGE_WORDS.server;
const HISTORY = MACHINE_PAGE_WORDS.history;

/** Leaves the year out while it is this one. */
export const dayFormat = (date: string, month: 'MMM' | 'MMMM') =>
  new Date(date).getFullYear() === new Date().getFullYear() ? `d ${month}` : `d ${month} yyyy`;

function Row({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex min-w-0 items-start justify-between gap-6 py-2.5 text-sm">
      <dt className="text-muted-foreground shrink-0">{label}</dt>
      <dd className="flex min-w-0 flex-col items-end gap-1 text-right wrap-anywhere">{children}</dd>
    </div>
  );
}

const Note = ({ children, warn }: { children: ReactNode; warn?: boolean }) => (
  <span className={warn ? 'fleet-warn text-xs' : 'text-muted-foreground text-xs'}>{children}</span>
);

function processor({ cpuModel, sockets, cores, threads, architecture }: ServerHardware): string {
  return [
    cpuModel,
    sockets && WORDS.sockets(sockets),
    cores && SERVER.cores(cores),
    threads && WORDS.threads(threads),
    architecture,
  ]
    .filter(Boolean)
    .join(' · ');
}

export function Details({ machine }: { machine: MachineDetail }) {
  const { acceptedProfile, machineProfile, createdAt, interfaces } = machine;
  // As on the server card, hardware of a server that was taken back is not shown.
  const gone = serverGone(machine);
  const hardware = gone ? undefined : machine.hardware;
  const cpu = hardware && processor(hardware);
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
          {cpu && <Row label={WORDS.processor}>{cpu}</Row>}
          {!!hardware?.gpus.length && <Row label={WORDS.gpus}>{hardware.gpus.map((gpu) => <span key={gpu}>{gpu}</span>)}</Row>}
          {!!hardware?.drives.length && <Row label={WORDS.drives}>{driveSummary(hardware.drives, SERVER.sizeNotReported)}</Row>}
          {!!hardware?.ports.length && (
            <Row label={WORDS.ports}>{hardware.ports.map((port, index) => <span key={index}>{port}</span>)}</Row>
          )}
          {interfaces.length > 0 && (
            <Row label={WORDS.interfaces}>
              {interfaces.map(({ name, network, addresses, ready }, index) => (
                <span key={index} className="flex min-w-0 flex-col items-end gap-1" data-testid={`fleet-plugin-interface-${name ?? index}`}>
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
          {!gone && machine.powerObserved && (
            <Row label={WORDS.power}>
              <Power machine={machine} />
              {machine.hardwareObservedAt && (
                <Note>
                  {WORDS.powerReported} <DateTime date={machine.hardwareObservedAt} variant="relative" addSuffix />
                </Note>
              )}
            </Row>
          )}
          <Row label={WORDS.location}>{machine.placement ?? machine.location}</Row>
          {createdAt && (
            <Row label={WORDS.created}>
              <DateTime date={createdAt} variant="absolute" format={`${dayFormat(createdAt, 'MMMM')}, HH:mm`} />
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
                <DateTime date={time} variant="absolute" format={`${dayFormat(time, 'MMM')}, HH:mm`} />
              </span>
            </li>
          ))}
        </ol>
      </CardContent>
    </Card>
  );
}
