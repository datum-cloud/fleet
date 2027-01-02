import { ApiError } from '../lib/api';
import { Button } from '@datum-cloud/datum-ui/button';
import { Card, CardContent } from '@datum-cloud/datum-ui/card';
import { Icon } from '@datum-cloud/datum-ui/icons';
import { Skeleton } from '@datum-cloud/datum-ui/skeleton';
import { Text } from '@datum-cloud/datum-ui/typography';
import { LockIcon, ServerCrashIcon } from 'lucide-react';
import type { ReactNode } from 'react';

export function LoadingState() {
  return (
    <div
      className="flex flex-col gap-3"
      aria-busy="true"
      aria-label="Loading"
      data-testid="fleet-plugin-loading">
      <Skeleton className="h-9 w-full sm:max-w-xs" />
      {Array.from({ length: 4 }, (_, i) => (
        <Skeleton key={i} className="h-10 w-full" />
      ))}
    </div>
  );
}

export function RestrictedState({ message, action }: { message: string; action?: ReactNode }) {
  return (
    <Card className="max-w-md" data-testid="fleet-plugin-restricted">
      <CardContent className="flex flex-col items-start gap-3">
        <Icon icon={LockIcon} size={24} className="text-muted-foreground" />
        <div>
          <Text as="p" weight="semibold">Access restricted</Text>
          <Text as="p" textColor="muted" className="mt-1">{message}</Text>
        </div>
        {action}
      </CardContent>
    </Card>
  );
}

// The API's message names paths and API groups, so the card says only what
// failed.
export function ErrorState({ title, onRetry }: { title: string; onRetry: () => void }) {
  return (
    <Card className="max-w-md" data-testid="fleet-plugin-error">
      <CardContent className="flex flex-col items-start gap-3">
        <Icon icon={ServerCrashIcon} size={24} className="text-destructive" />
        <Text as="p" weight="semibold">{title}</Text>
        <Button type="secondary" theme="outline" size="small" htmlType="button" onClick={onRetry}>
          Retry
        </Button>
      </CardContent>
    </Card>
  );
}

/** Above data that is still shown: the latest read failed, so it may be out of date. */
export function RefreshFailed({ what, onRetry }: { what: string; onRetry: () => void }) {
  return (
    <div role="status" className="flex flex-wrap items-center gap-3" data-testid="fleet-plugin-refresh-failed">
      <Text as="p" className="fleet-warn text-sm">
        {`Couldn't refresh ${what}. This may be out of date.`}
      </Text>
      <Button type="secondary" theme="outline" size="xs" htmlType="button" onClick={onRetry}>
        Retry
      </Button>
    </div>
  );
}

export function ErrorOrRestrictedState({
  error,
  errorTitle,
  restrictedMessage,
  restrictedAction,
  onRetry,
}: {
  error: unknown;
  errorTitle: string;
  restrictedMessage: string;
  /** Under the message, such as a link to the docs. */
  restrictedAction?: ReactNode;
  onRetry: () => void;
}) {
  if (error instanceof ApiError && error.status === 403) {
    return <RestrictedState message={restrictedMessage} action={restrictedAction} />;
  }
  return <ErrorState title={errorTitle} onRetry={onRetry} />;
}
