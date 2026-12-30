import { hasServer, machinePower, type MachineDetail } from '../types';
import { MACHINE_PAGE_WORDS } from '../../../shared/wording';
import { PowerReading, useNow, When } from '../../../shared/ui';
import { Card, CardContent } from '@datum-cloud/datum-ui/card';
import type { ReactNode } from 'react';

const WORDS = MACHINE_PAGE_WORDS.details;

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
  const { acceptedProfile, machineProfile, createdAt } = machine;
  // As on the server card, only a server the Machine has now is described.
  const held = hasServer(machine);
  const hardware = held ? machine.hardware : undefined;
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
