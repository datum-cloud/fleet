import { driveSummary, formatDrive, totalStorage, type Drive, type ServerHardware } from '../hardware';
import { primaryAddress, type AddressView } from '../../../shared/addresses';
import { CopyButton, useNow } from '../../../shared/ui';
import { elapsedMs, formatElapsed, hasServer, isExistingSystem, machineHold, serverComing, serverGone, type MachineDetail } from '../types';
import { INSTALL_WORDS, MACHINE_PAGE_WORDS } from '../../../shared/wording';
import { Card, CardContent } from '@datum-cloud/datum-ui/card';
import { SpinnerIcon } from '@datum-cloud/datum-ui/icons';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import type { CSSProperties, ReactNode } from 'react';

const WORDS = MACHINE_PAGE_WORDS.server;
const HOLD = MACHINE_PAGE_WORDS.hold;

// The most bays drawn. The Storage figure always gives the real number.
const MOST_BAYS = 24;

/**
 * The server's front, with one bay per reported drive. The lights are lit only
 * when the server was observed on. `ghost` draws a server that is not there yet.
 */
export function ServerFront({ drives, lit, ghost }: { drives: Drive[]; lit: boolean; ghost?: boolean }) {
  const shown = drives.slice(0, MOST_BAYS);
  const columns = shown.length > 12 ? 12 : shown.length > 6 ? 6 : shown.length;
  const narrow = shown.length > 12 ? 8 : shown.length > 6 ? 4 : Math.min(shown.length, 3);
  const label = WORDS.front(drives.length ? driveSummary(drives, WORDS.sizeNotReported) : WORDS.noDrives);
  return (
    <div
      className="fleet-server"
      role="img"
      aria-label={`${label}, ${lit ? WORDS.lightsOn : WORDS.lightsOff}`}
      data-testid="fleet-plugin-server-front"
      data-lit={lit || undefined}
      data-ghost={ghost || undefined}>
      <span className="fleet-server-lights">
        <span className="fleet-light" />
        <span className="fleet-light" />
      </span>
      {shown.length > 0 && (
        <span
          className="fleet-bays"
          data-few={shown.length < 3 || undefined}
          data-many={shown.length > 12 || undefined}
          style={{ '--bays-narrow': narrow, '--bays': columns } as CSSProperties}>
          {shown.map(({ bytes }, index) => (
            <span key={index} className="fleet-bay" data-testid="fleet-plugin-server-bay">
              <span className="fleet-light" />
              {bytes && <span className="fleet-bay-size">{formatDrive(bytes)}</span>}
            </span>
          ))}
        </span>
      )}
      <span className="fleet-vent" />
    </div>
  );
}

function Figure({ label, value, note, mono, action }: {
  label: string;
  value?: string;
  note?: string;
  /** An address, set in the code face. */
  mono?: boolean;
  /** Beside the value, such as Copy. */
  action?: ReactNode;
}) {
  const shown = <span className={`text-xl font-semibold wrap-anywhere${mono ? ' font-mono' : ''}`}>{value}</span>;
  return (
    <div className="flex min-w-0 flex-col gap-1" data-testid={`fleet-plugin-figure-${label.toLowerCase()}`}>
      <dt className="text-muted-foreground text-xs">{label}</dt>
      <dd className="flex min-w-0 flex-col gap-1">
        {value ? (
          action ? (
            <span className="flex min-w-0 flex-wrap items-center gap-2">
              {shown}
              {action}
            </span>
          ) : (
            shown
          )
        ) : (
          <span className="text-muted-foreground text-sm">{WORDS.notReported}</span>
        )}
        {note && <span className="text-muted-foreground text-xs wrap-anywhere">{note}</span>}
      </dd>
    </div>
  );
}

function Figures({ hardware, requested, connected, address }: {
  hardware?: ServerHardware;
  /** The hardware is what was asked for, not a server's own. */
  requested: boolean;
  /** Ports with a network attached; absent before any is. */
  connected?: number;
  /** The address to connect to; the Network figure shows it in place of the port count. */
  address?: AddressView;
}) {
  const note = requested ? WORDS.requested : undefined;
  const drives = hardware?.drives ?? [];
  const total = totalStorage(drives);
  const count = drives.length ? WORDS.drives(drives.length, !!hardware?.nvme) : undefined;
  const ports = hardware?.ports ? WORDS.ports(hardware.ports) : undefined;
  const cores = hardware?.cores ? WORDS.cores(hardware.cores) : undefined;
  const cpu = hardware?.cpuModel ?? hardware?.architecture;
  return (
    <dl className="fleet-figures py-5">
      <Figure label={WORDS.processor} value={cores ?? cpu} note={[cores && cpu, (cores || cpu) && note].filter(Boolean).join(' · ') || undefined} />
      <Figure
        label={WORDS.memory}
        value={hardware?.memory}
        note={hardware?.memory && (requested ? WORDS.requested : WORDS.dedicated)}
      />
      <Figure label={WORDS.storage} value={total ?? count} note={total ? count : count && note} />
      {address ? (
        <Figure
          label={WORDS.network}
          value={address.address}
          mono
          action={<CopyButton value={address.address} />}
          note={[ports, ports && connected && WORDS.connected(connected)].filter(Boolean).join(' · ') || undefined}
        />
      ) : (
        <Figure label={WORDS.network} value={ports} note={ports && connected ? WORDS.connected(connected) : undefined} />
      )}
    </dl>
  );
}

// Why the machine is not ready, or has no server. This is the only place that
// says it in full, so a machine that waits or was refused always shows it.
function Hold({ machine }: { machine: MachineDetail }) {
  const now = useNow();
  const hold = machineHold(machine);
  const coming = serverComing(machine);
  const missing = !coming && !hasServer(machine);
  if (!hold && !missing) return null;
  const moving = coming || (machine.word === 'preparing' && !missing && !isExistingSystem(machine));
  const elapsed = moving ? elapsedMs(machine, now) : undefined;
  const sentence = !coming ? undefined : machine.word === 'waiting' || machine.word === 'awaiting-delivery' ? HOLD[machine.word] : undefined;
  return (
    <div role="status" className="flex flex-col gap-1 px-5 pt-5" data-testid="fleet-plugin-machine-hold">
      <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1">
        {moving && <SpinnerIcon size="xs" aria-hidden />}
        {(coming || missing) && <span className="text-sm font-semibold">{coming ? WORDS.onItsWay : WORDS.none}</span>}
        {hold && (
          <Tooltip message={hold.tooltip} hidden={!hold.tooltip}>
            <span className="text-muted-foreground min-w-0 cursor-default text-sm wrap-anywhere">{hold.word}</span>
          </Tooltip>
        )}
        {elapsed !== undefined && (
          <span className="text-muted-foreground text-sm" data-testid="fleet-plugin-machine-elapsed">
            {INSTALL_WORDS.soFar(formatElapsed(elapsed))}
          </span>
        )}
      </div>
      {sentence && <span className="text-muted-foreground text-sm">{sentence}</span>}
      {missing && serverGone(machine) && !machine.deletingSince && (
        <span className="text-sm wrap-anywhere" data-testid="fleet-plugin-machine-failed-hint">
          {HOLD.hint(machine.name)}
        </span>
      )}
    </div>
  );
}

/** The machine's server: its front, and what is in it. The Network and Storage cards list its ports and drives. */
export function ServerCard({ machine }: { machine: MachineDetail }) {
  // Hardware read before the server was taken back is no longer this machine's.
  const held = hasServer(machine);
  const coming = serverComing(machine);
  const hardware = held ? machine.hardware : undefined;
  const connected = held ? machine.ports.filter((port) => port.state !== 'none').length : 0;
  return (
    <Card className="gap-0 overflow-hidden p-0" data-testid="fleet-plugin-machine-server" aria-label={WORDS.title} role="region">
      <CardContent className="p-0">
        {(held || coming) && (
          <div className="fleet-server-band">
            <ServerFront drives={hardware?.drives ?? []} lit={held && machine.powerObserved === 'On'} ghost={!held} />
          </div>
        )}
        <Hold machine={machine} />
        {held && !hardware && (
          <p className="text-muted-foreground px-5 pt-5 text-sm" data-testid="fleet-plugin-hardware-pending">
            {WORDS.hardwarePending}
          </p>
        )}
        <Figures
          hardware={hardware ?? machine.requested}
          requested={!hardware}
          connected={connected || undefined}
          address={held ? primaryAddress(machine.serverAddresses) : undefined}
        />
      </CardContent>
    </Card>
  );
}
