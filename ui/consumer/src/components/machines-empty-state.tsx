import { ProfileGrid, deployOptions, type DeployOption } from './deploy-options';
import { DocsLink } from './docs-link';
import { Eyebrow } from './fact';
import type { CatalogOffering } from '../types';
import { Button } from '@datum-cloud/datum-ui/button';
import { Card } from '@datum-cloud/datum-ui/card';
import { Icon } from '@datum-cloud/datum-ui/icons';
import { Text } from '@datum-cloud/datum-ui/typography';
import { PlusIcon, ServerIcon } from 'lucide-react';
import { useId } from 'react';

// Shown while the project has no Machines. With hardware to deploy it offers
// the Deploy button and the profiles. Without, it says who assigns servers and
// links to the docs, and never suggests that people can get one by themselves.
export function MachinesEmptyState({
  offerings,
  onRetryOfferings,
  onDeploy,
}: {
  /** Undefined if the catalog couldn't be read. */
  offerings: CatalogOffering[] | undefined;
  /** Set when that read failed, so the page doesn't pass it off as nothing to deploy. */
  onRetryOfferings?: () => void;
  onDeploy: (option?: DeployOption) => void;
}) {
  const startersId = useId();
  const canDeploy = deployOptions(offerings).length > 0;

  return (
    <Card className="flex flex-col items-center gap-6 px-6 py-10 text-center md:px-10" data-testid="fleet-plugin-machine-empty">
      <span className="bg-muted fleet-accent flex size-14 items-center justify-center rounded-xl">
        <Icon icon={ServerIcon} size={24} />
      </span>

      <h2 className="font-title text-3xl leading-tight">Run on dedicated bare metal</h2>

      {canDeploy && offerings ? (
        <>
          <div className="flex flex-col items-center gap-3">
            <Button type="primary" theme="solid" htmlType="button" onClick={() => onDeploy()}>
              <Icon icon={PlusIcon} className="size-4" />
              Deploy machine
            </Button>
            <DocsLink type="secondary" theme="link" size="small" />
          </div>
          <section
            aria-labelledby={startersId}
            className="border-border flex w-full flex-col gap-3 border-t pt-6 text-left">
            <Eyebrow className="text-foreground">
              <span id={startersId}>Start from a hardware profile</span>
            </Eyebrow>
            <ProfileGrid offerings={offerings} onDeploy={onDeploy} />
          </section>
        </>
      ) : (
        <>
          <Text as="p" textColor="muted">
            This project has no machines yet. Datum assigns servers to each project.
          </Text>
          <DocsLink type="primary" theme="solid" />
          {onRetryOfferings && (
            <div role="status" className="flex flex-wrap items-center justify-center gap-3" data-testid="fleet-plugin-offerings-failed">
              <Text as="p" className="fleet-warn text-sm">
                Couldn't check for hardware to deploy.
              </Text>
              <Button type="secondary" theme="outline" size="xs" htmlType="button" onClick={onRetryOfferings}>
                Retry
              </Button>
            </div>
          )}
        </>
      )}
    </Card>
  );
}
