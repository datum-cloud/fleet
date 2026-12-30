import type { ReactNode } from 'react';

/** A readable tooltip: a bold plain title, one sentence of why or what next, and a short muted time. */
export function TipContent({ title, children, time }: { title: ReactNode; children?: ReactNode; time?: ReactNode }) {
  return (
    <span className="flex max-w-72 flex-col gap-0.5 text-left">
      <span className="font-semibold">{title}</span>
      {children && <span>{children}</span>}
      {time && <span className="fleet-tip-time text-xs">{time}</span>}
    </span>
  );
}
