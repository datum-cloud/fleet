// A time, drawn by the rule in ../time.ts on datum-ui's DateTime.

import { shownForm, type TimeForm } from '../time';
import { DateTime, formatAbsoluteDate, formatRelativeDate, getTimezoneAbbreviation } from '@datum-cloud/datum-ui/date-time';
import { Tooltip } from '@datum-cloud/datum-ui/tooltip';
import { useEffect, useState } from 'react';

/** The current time, every `intervalMs`, for times and durations that tick. */
export function useNow(intervalMs = 30_000): number {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const id = setInterval(() => setNow(Date.now()), intervalMs);
    return () => clearInterval(id);
  }, [intervalMs]);
  return now;
}

const zone = () => {
  try {
    return new Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC';
  } catch {
    return 'UTC';
  }
};

// In the zone the time is shown in.
const parts = (at: Date, timezone: string) =>
  new Intl.DateTimeFormat('en-CA', { timeZone: timezone, year: 'numeric', month: '2-digit', day: '2-digit' }).format(at).split('-');

/**
 * One time. `relative` is for freshness and how long ago ("5 minutes ago",
 * then the date after a day); `absolute` is for times compared with others
 * ("13:10" today, "24 Dec, 14:43" another day). The tooltip carries the other
 * form and the zone, the browser's unless `timezone` names one.
 */
export function When({ at, form, now = Date.now(), timezone = zone(), className }: { at: string | undefined; form: TimeForm; now?: number; timezone?: string; className?: string }) {
  const date = at ? new Date(at) : undefined;
  if (!date || Number.isNaN(date.getTime())) return null;
  const options = { timezone, disableTimezone: false, addSuffix: true };
  const shown = shownForm(date.getTime(), form, now);
  const [year, month, day] = parts(date, timezone);
  const [nowYear, nowMonth, nowDay] = parts(new Date(now), timezone);
  const yearPart = year === nowYear ? '' : ' yyyy';
  const today = year === nowYear && month === nowMonth && day === nowDay;
  const format = shown === 'date' ? `d MMM${yearPart}` : today ? 'HH:mm' : `d MMM${yearPart}, HH:mm`;
  const full = formatAbsoluteDate(date, { ...options, format: 'd MMM yyyy, HH:mm:ss' });
  const other = shown === 'relative' ? full : `${formatRelativeDate(date, options)}${shown === 'date' ? ` · ${full}` : ''}`;
  return (
    <Tooltip
      message={
        <span className="flex flex-col gap-0.5">
          <span>{other}</span>
          <span className="fleet-tip-time text-xs">{`${timezone.replaceAll('_', ' ')} (${getTimezoneAbbreviation(date, timezone)})`}</span>
        </span>
      }>
      <span className="inline-flex cursor-default" tabIndex={0} data-testid="fleet-when" data-form={shown}>
        <DateTime
          date={date}
          variant={shown === 'relative' ? 'relative' : 'absolute'}
          format={format}
          tooltip={false}
          timezone={timezone}
          className={className ?? 'text-inherit'}
        />
      </span>
    </Tooltip>
  );
}
