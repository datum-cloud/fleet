// Staff times are UTC, so staff in any office read the same time. The shared
// When draws it; its tooltip carries the other form and the zone.
import type { TimeForm } from '../../../shared/time';
import { When } from '../../../shared/ui/when';

export function StaffWhen(props: { at: string | undefined; form: TimeForm; now?: number; className?: string }) {
  return <When {...props} timezone="UTC" />;
}
