import { MACHINE_PAGE_WORDS } from '../../../shared/wording';
import { Card, CardContent } from '@datum-cloud/datum-ui/card';
import { Text } from '@datum-cloud/datum-ui/typography';

const WORDS = MACHINE_PAGE_WORDS.readings;

/**
 * The places of the power and fan charts until a customer can read either
 * metric. Drawn as cloud-portal draws a chart without data (ChartBlock and
 * BaseMetric). datum-ui's EmptyContent is an illustrated greeting instead.
 */
export function Readings() {
  return (
    <section aria-labelledby="fleet-readings-title" className="flex flex-col gap-4" data-testid="fleet-plugin-readings">
      <h2 id="fleet-readings-title" className="text-base font-semibold">{WORDS.title}</h2>
      <div className="grid gap-4 lg:grid-cols-2">
        {(['power', 'fan'] as const).map((key) => (
          <div key={key} className="flex flex-col gap-2" data-testid={`fleet-plugin-reading-${key}`}>
            <Text as="h3" weight="medium">{WORDS.names[key]}</Text>
            <Card size="sm">
              <CardContent className="fleet-chart flex items-center justify-center">
                <Text as="p" textColor="muted">{WORDS.comingSoon}</Text>
              </CardContent>
            </Card>
          </div>
        ))}
      </div>
    </section>
  );
}
