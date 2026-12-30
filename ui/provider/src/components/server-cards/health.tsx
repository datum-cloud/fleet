import { Text } from '@datum-cloud/datum-ui/typography';
import { HEALTH_WORDS } from '../../../../shared/wording';
import type { RawDevice } from '../../inventory';
import { conditionChips } from '../../lib/device-discovery';
import { useSummaryClock } from '../../lib/server-status';
import { BmcChip } from '../device-discovery';
import { PowerReading, usePowerReading } from '../device-power';
import { healthTone, Pill, type Tone } from '../fleet-ui';
import { drawWords } from '../power-feed-path';
import { useTelemetry } from '../power-telemetry';
import { useServerSummary } from '../server-page';
import { SiteSection } from '../site-page';
import { age, Facts, HEALTH_KEY, NONE, or, serverCardId, W } from './shared';

const CONDITION_TONE = (status: string): Tone => status === 'True' ? 'ok' : status === 'False' ? 'fault' : 'unknown';

export function HealthCard({ device }: { device: RawDevice }) {
  const H = W.health;
  const { state } = useServerSummary(device);
  const now = useSummaryClock();
  const discovery = device.status?.discovery;
  const power = usePowerReading(device);
  const chips = conditionChips(device).filter(chip => ['Reachable', 'Authenticated', 'IdentityMatched'].includes(chip.type));
  const lastCheck = age(now, discovery?.lastAttemptAt);
  const telemetry = useTelemetry();
  const draw = drawWords(telemetry.source, telemetry.now, device);
  return <SiteSection id={serverCardId('health')} title={H.title} testId="fleet-plugin-server-health">
    <Facts rows={[
      { label: H.power, value: power ? <PowerReading reading={power} /> : NONE },
      ...(draw.freshness === 'missing' ? [] : [{ label: H.draw, value: <span className="inventory-telemetry-line inventory-numeric" data-freshness={draw.freshness} title={draw.text}>
        {draw.freshness === 'stale' && <span aria-hidden="true">◷ </span>}<span aria-hidden="true">{draw.short ?? draw.text}</span><span className="inventory-visually-hidden">{draw.text}</span>
      </span> }]),
      { label: H.bmc, value: device.status?.conditions?.length ? <span className="inline-flex flex-wrap items-center gap-1"><dl className="contents"><BmcChip device={device} /></dl>{chips.map(chip => <span key={chip.type} title={chip.reason}><Pill tone={CONDITION_TONE(chip.status)}>{chip.word}</Pill></span>)}</span> : NONE },
      { label: H.health, value: <span className="inline-flex flex-wrap items-center gap-2"><Pill tone={healthTone(state.health)}>{HEALTH_WORDS[HEALTH_KEY[state.health]].staff}</Pill>{state.current && <Text size="sm">{state.reason}</Text>}</span> },
      ...(state.current && state.next ? [{ label: H.next, value: <span data-testid="fleet-plugin-server-next">{state.next}</span> }] : []),
      { label: H.lastCheck, value: or(lastCheck && H.ago(lastCheck)) },
    ]} />
  </SiteSection>;
}
