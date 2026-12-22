import { cn } from '@datum-cloud/datum-ui/utils';

export function Eyebrow({ children, className }: { children: React.ReactNode; className?: string }) {
  return <span className={cn('fleet-eyebrow text-muted-foreground', className)}>{children}</span>;
}
