// A site's Hardware cell: the server's hardware profile, and a card that lays
// out the server's hardware part by part, each with its icon.
// The card is a popover, as StatePopover is: a click, a tap, Enter or Space
// opens it, so it is reachable by touch and keyboard, and it stays open until
// clicked again, Escape or a click elsewhere. A mouse resting on the name opens
// it too, and leaving the name and the card closes it; a click on a card opened
// that way keeps it open. The trigger is described by the card's body, so a
// screen reader reads the hardware without leaving the table. One card is
// open at a time. It opens beside the cell, so it never covers the column a
// pointer moves down, or below it when the window has no room on the right.

import { Badge } from '@datum-cloud/datum-ui/badge';
import { Popover, PopoverContent, PopoverTrigger } from '@datum-cloud/datum-ui/popover';
import { Cpu, EthernetPort, Gpu, HardDrive, MemoryStick, TriangleAlert, type LucideIcon } from 'lucide-react';
import { useEffect, useId, useRef, useState, type MouseEvent, type PointerEvent } from 'react';
import { HARDWARE_CARD_WORDS as W } from '../../../shared/wording';
import type { HardwareSummary } from '../lib/server-hardware';
import type { HardwareSections, HardwareSpec } from '../lib/server-spec';
import './server-list.css';

const PARTS: { key: keyof HardwareSections; label: string; icon: LucideIcon }[] = [
  { key: 'gpus', label: W.parts.gpus, icon: Gpu },
  { key: 'cpu', label: W.parts.cpu, icon: Cpu },
  { key: 'memory', label: W.parts.memory, icon: MemoryStick },
  { key: 'storage', label: W.parts.storage, icon: HardDrive },
  { key: 'network', label: W.parts.network, icon: EthernetPort },
];

/** How long a mouse rests on the name before the card opens, and how long it may be off both before it closes. */
const OPEN_DELAY = 200;
const CLOSE_DELAY = 150;

/** The card's width (20rem) and the margin it keeps from the window's edge. */
const CARD_ROOM = 320 + 12;

/** The card open now, so opening another closes it: one card at a time. */
let openCard: { id: string; close: () => void } | undefined;

export interface HardwareCardProps {
  /** The hardware as the site's list reads it (hardwareSpec). */
  spec?: HardwareSpec;
  /** The profile the server is expected to satisfy or matches, from hardwareSummary. */
  profile?: HardwareSummary['profile'];
  /** The model's name and height: "Example 1U compute · 1U". */
  model?: string;
  /** What the cell shows when there is no profile and nothing discovered: the model's name. */
  fallback?: string;
}

export function HardwareCard({ spec, profile, model, fallback }: HardwareCardProps) {
  const id = useId();
  const [open, setOpenState] = useState(false);
  // Beside the cell when the window has room on its right, else below it: a phone has no room on either side.
  const [side, setSide] = useState<'right' | 'bottom'>('right');
  const triggerRef = useRef<HTMLButtonElement>(null);
  const bodyId = `${id}-body`;
  const timer = useRef<ReturnType<typeof setTimeout>>(undefined);
  // Opened by a click, a tap or a key, rather than by a mouse resting on it: the pointer leaving does not close it.
  const pinned = useRef(false);
  const setOpen = (next: boolean) => {
    clearTimeout(timer.current);
    if (!next) pinned.current = false;
    if (next && !open) {
      const right = triggerRef.current?.getBoundingClientRect().right ?? 0;
      setSide(window.innerWidth - right >= CARD_ROOM ? 'right' : 'bottom');
    }
    if (next && openCard?.id !== id) {
      openCard?.close();
      openCard = { id, close: () => { clearTimeout(timer.current); pinned.current = false; setOpenState(false); } };
    }
    if (!next && openCard?.id === id) openCard = undefined;
    setOpenState(next);
  };
  useEffect(() => () => {
    clearTimeout(timer.current);
    if (openCard?.id === id) openCard = undefined;
  }, [id]);
  // A mouse only: a touch or a pen taps, and the tap opens it.
  const later = (next: boolean) => (event: PointerEvent) => {
    if (event.pointerType !== 'mouse' || (!next && pinned.current)) return;
    clearTimeout(timer.current);
    timer.current = setTimeout(() => setOpen(next), next ? OPEN_DELAY : CLOSE_DELAY);
  };

  // The trigger toggles on a click. A click on a card the mouse opened pins it instead of closing it.
  const click = (event: MouseEvent) => {
    clearTimeout(timer.current);
    if (open && !pinned.current) event.preventDefault();
    pinned.current = true;
  };

  const discovered = !!(spec?.lead || spec?.rest.length);
  const label = profile?.name ?? (discovered ? spec!.lead ?? spec!.rest[0] : fallback);
  if (!label) return <span className="fleet-hwcard-none">—</span>;
  const server = spec?.sections;
  // GPUs show only on a server that has them.
  const parts = PARTS.filter(({ key }) => (key === 'gpus' ? !!server?.gpus.length : true));
  const title = profile?.name ?? W.noProfile;
  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <button
          ref={triggerRef}
          type="button"
          className="fleet-hwcard-trigger"
          data-profile={profile ? '' : undefined}
          data-discovered={discovered ? '' : undefined}
          onPointerEnter={later(true)}
          onPointerLeave={later(false)}
          onClick={click}
          aria-describedby={open ? bodyId : undefined}
          data-testid="fleet-plugin-server-spec"
        >
          {profile?.mismatch && <TriangleAlert size={12} aria-hidden="true" className="fleet-hw-mismatch" />}
          <span data-testid={profile ? 'fleet-plugin-server-spec-profile' : undefined}>{label}</span>
          {profile?.mismatch && <span className="sr-only">: {profile.mismatch}</span>}
        </button>
      </PopoverTrigger>
      <PopoverContent
        side={side}
        align="start"
        collisionPadding={12}
        className="fleet-hwcard"
        aria-label={title}
        onPointerEnter={later(true)}
        onPointerLeave={later(false)}
        onOpenAutoFocus={(event) => event.preventDefault()}
        data-testid="fleet-plugin-hardware-card"
      >
        <div id={bodyId}>
          <div className="fleet-hwcard-head">
            <div className="fleet-hwcard-title">
              <span className="fleet-hwcard-name">{title}</span>
              {profile && (
                <Badge type="muted" theme="outline" className="fleet-hwcard-tag h-5 rounded-sm px-1.5 py-0 text-xs font-medium whitespace-nowrap border-border text-muted-foreground dark:border-border dark:text-muted-foreground" data-expected={profile.expected ? '' : undefined} data-bmc={profile.bmc ? '' : undefined} title={profile.bmc ? W.matchesBmcHint : undefined}>
                  {profile.expected ? W.expected : profile.bmc ? W.matchesBmc : W.matches}
                  {profile.bmc && <span className="sr-only">: {W.matchesBmcHint}</span>}
                </Badge>
              )}
            </div>
            {model && <span className="fleet-hwcard-model">{model}</span>}
          </div>
          {profile?.mismatch && (
            <p className="fleet-hwcard-mismatch"><TriangleAlert size={14} aria-hidden="true" />{profile.mismatch}</p>
          )}
          {discovered ? (
            <dl className="fleet-hwcard-parts">
              {parts.map(({ key, label: part, icon: Icon }) => (
                <div key={key} className="fleet-hwcard-part" data-part={key}>
                  <dt><Icon size={14} aria-hidden="true" />{part}</dt>
                  <dd>
                    {server?.[key].length
                      ? server[key].map((line) => <span key={line} className="fleet-hwcard-line">{line}</span>)
                      : <span className="fleet-hwcard-none">—</span>}
                  </dd>
                </div>
              ))}
            </dl>
          ) : (
            <p className="fleet-hwcard-foot">{W.notDiscovered}</p>
          )}
        </div>
      </PopoverContent>
    </Popover>
  );
}
