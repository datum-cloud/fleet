import { Text } from '@datum-cloud/datum-ui/typography';
import { ArrowLeft, MapPin, Power, Server } from 'lucide-react';
import type { ReactNode } from 'react';
import { Link } from 'react-router';
import { HEALTH_WORDS } from '../../../../shared/wording';
import type { RawDevice } from '../../inventory';
import type { PhysicalRecord } from '../../../../shared/fleet-api';
import { displayLabel } from '../../lib/display-names';
import { deviceModelLabel } from '../../lib/hardware-catalog';
import { PowerReading, usePowerReading } from '../device-power';
import { healthTone, Pill, stageTone } from '../fleet-ui';
import type { DetailHelpers } from '../inventory-record-detail';
import { OperationBanner } from './operation-banner';
import { HEALTH_KEY, usePlace, useStage, W, type CardScope } from './shared';

/** The header: back link, name with stage and health, then model · location · power, the Power action, and the operation banner. */
export function ServerHeader({ device, helpers, title, back, backLabel, actions, headingRef }: { device: RawDevice; helpers: DetailHelpers; title: string; back: string; backLabel: string; actions: ReactNode; headingRef?: React.Ref<HTMLDivElement> }) {
  const { stage, label, health } = useStage(device);
  const power = usePowerReading(device);
  return <RecordHeader device={device} helpers={helpers} title={title} back={back} backLabel={backLabel} actions={actions} headingRef={headingRef} scope="server"
    badges={<>{stage && label && <Pill tone={stageTone(stage)}>{label}</Pill>}<Pill tone={healthTone(health)}>{HEALTH_WORDS[HEALTH_KEY[health]].staff}</Pill></>}
    power={power && <PowerReading reading={power} />} banner={<OperationBanner device={device} />} />;
}

/** The header every Device page shares: back link, name and badges, then model · location · power, its actions at the right, and the `banner` under them. */
export function RecordHeader({ device, helpers, title, back, backLabel, actions, headingRef, badges, power, scope, banner }: { device: RawDevice; helpers: DetailHelpers; title: string; back: string; backLabel: string; actions?: ReactNode; headingRef?: React.Ref<HTMLDivElement>; badges: ReactNode; power?: ReactNode; scope: CardScope; banner?: ReactNode }) {
  const { placement, facility, units } = usePlace(device, helpers);
  const named = (kind: 'Facility' | 'Rack', name?: string) => { const record = name ? helpers.find(kind, device.metadata.namespace, name)?.record : undefined; return record ? displayLabel(record as PhysicalRecord) : name; };
  const where = [named('Facility', facility), named('Rack', placement?.rackRef?.name), units].filter(Boolean).join(' › ');
  return <div ref={headingRef} tabIndex={-1} className="inventory-record-header flex flex-col gap-2" data-testid={`fleet-plugin-${scope}-header`}>
    <Link to={back} className="fleet-link inline-flex w-fit items-center gap-1 text-sm"><ArrowLeft size={14} aria-hidden="true" />{backLabel}</Link>
    <div className="flex flex-wrap items-center gap-x-4 gap-y-3">
      <div className="flex min-w-0 flex-col gap-1">
        <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
          <Text as="h1" className="text-3xl font-bold leading-tight tracking-tight">{title}</Text>
          <span className="inline-flex items-center gap-1" data-testid={`fleet-plugin-${scope}-badges`}>{badges}</span>
        </div>
        <div className="fleet-site-facts">
          <span className="fleet-site-fact"><Server size={14} aria-hidden="true" /><span className="sr-only">{W.model}: </span>{deviceModelLabel(device, helpers.inventory)}</span>
          <span className="fleet-site-fact"><MapPin size={14} aria-hidden="true" /><span className="sr-only">{W.location}: </span>{where || W.notRecorded}</span>
          {power && <span className="fleet-site-fact"><Power size={14} aria-hidden="true" /><span className="sr-only">{W.power}: </span>{power}</span>}
        </div>
      </div>
      {actions && <div className="fleet-site-header-actions ml-auto flex flex-wrap items-center gap-2">{actions}</div>}
    </div>
    {banner}
  </div>;
}
