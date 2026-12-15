import { StatePopover } from './state-popover';
import { writeFailure } from '../lib/failure';
import { profilesHref } from '../lib/links';
import { stepOffering, stepWrites, type ReservedOfferingStep } from '../lib/reserved-offering';
import { useEnsureReservedOffering } from '../lib/reservation';
import type { MachineCapacity } from '../types';
import { Button } from '@datum-cloud/datum-ui/button';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { TriangleAlert } from 'lucide-react';
import { useParams } from 'react-router';
import './capacity.css';

/** What a server reserved for a project lacks: an offering to create or extend, or a reason nothing the UI writes would help. */
export type ReservationFix = Exclude<ReservedOfferingStep, { kind: 'ready' } | { kind: 'unknown' }>;

/** What the page says once Open to project is done. */
export function madeUsable(project: string, offering: string): string {
  return `${project} can create a Machine from offering ${offering}.`;
}

/**
 * A server reserved for a project the project cannot use. When an offering
 * would fix it, one action writes it: the reserved-only offering for the
 * server's pool, or the server's profiles added to the one that selects it.
 * It grants nothing beyond the reservation, so it needs no confirmation;
 * `onUsable` then continues to the project's Machine. Otherwise a warning
 * says why, with the next step.
 */
export function MakeUsable({
  fix,
  project,
  capacity,
  onDone,
  onUsable,
}: {
  fix: ReservationFix;
  /** The project's label. */
  project: string;
  capacity: Pick<MachineCapacity, 'namespace' | 'pool' | 'labels'>;
  onDone?: (result: string) => void;
  /** Called once the offering is written, to create the project's Machine. */
  onUsable?: () => void;
}) {
  const { slug } = useParams();
  const ensure = useEnsureReservedOffering();
  if (fix.kind === 'blocked') {
    return (
      <span className="fleet-pool-warning">
        <StatePopover
          label={<TriangleAlert size={14} aria-hidden="true" />}
          labelText="Not usable"
          attention="unavailable"
          reason={`${project} cannot use this server. ${fix.reason}`}
          next={fix.profiles ? { text: 'Add a hardware profile', to: profilesHref(`/plugins/${slug}`) } : undefined}
          testId="fleet-plugin-stranded"
        />
      </span>
    );
  }
  const offering = stepOffering(fix) ?? '';
  const failed = ensure.error && !ensure.isPending;
  return (
    <span className="fleet-make-usable">
      {failed && (
        <StatePopover
          label={<TriangleAlert size={14} aria-hidden="true" />}
          labelText="Not made usable"
          attention="unavailable"
          reason={`${fix.kind === 'create' ? `Could not create offering ${offering}` : `Could not change ${offering}`}: ${writeFailure(ensure.error).reason}.`}
          testId="fleet-plugin-make-usable-failed"
        />
      )}
      <Tooltip message={`${stepWrites(fix)} ${project} can then create Machines on this server.`}>
        <Button
          type="secondary"
          theme="link"
          size="link"
          htmlType="button"
          className="fleet-link"
          disabled={ensure.isPending}
          data-testid="fleet-plugin-make-usable"
          onClick={() => ensure.mutate({ step: fix, capacity }, { onSuccess: () => { onDone?.(madeUsable(project, offering)); onUsable?.(); } })}>
          {ensure.isPending ? 'Opening…' : 'Open to project'}
        </Button>
      </Tooltip>
    </span>
  );
}
