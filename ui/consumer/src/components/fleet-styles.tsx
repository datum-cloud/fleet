// The few styles the host's Tailwind build doesn't include. The plugin has no
// CSS build, so they ship inline, as network-services-operator's NLB pages do.
// Colours come from the host theme's variables, so dark mode follows.
const FLEET_CSS = `
.fleet-eyebrow { font-size: 0.6875rem; font-weight: 600; letter-spacing: 0.06em; text-transform: uppercase; }
.fleet-accent { color: var(--btn-primary); }
.fleet-dot { display: inline-block; width: 8px; height: 8px; flex-shrink: 0; border-radius: 9999px; background: var(--muted-foreground); }
.fleet-dot[data-tone="running"] { background: var(--success); }
.fleet-dot[data-tone="next"] { background: var(--btn-primary); }
.fleet-dot[data-tone="ok"] { background: var(--foreground); }
.fleet-dot[data-tone="warning"] { background: var(--warning); }
.fleet-dot[data-tone="danger"] { background: var(--destructive); }
/* Badges whose text reads at 4.5:1. datum-ui's light badges draw a pale colour on a tint of itself. */
.fleet-chip { --tone: var(--muted-foreground); background: color-mix(in srgb, var(--tone) 12%, var(--background)); color: color-mix(in srgb, var(--tone) 60%, var(--foreground)); }
.fleet-chip[data-tone="quiet"] { color: color-mix(in srgb, var(--tone) 80%, var(--foreground)); }
.fleet-chip[data-tone="running"] { --tone: var(--success); }
.fleet-chip[data-tone="next"] { --tone: var(--primary); }
.fleet-chip[data-tone="warning"] { --tone: var(--warning); }
.fleet-chip[data-tone="danger"] { --tone: var(--destructive); }
/* Amber mixed with the text colour, as in the chips: the plain one is too pale to read on a light card. */
.fleet-warn { color: color-mix(in srgb, var(--warning) 60%, var(--foreground)); }
.fleet-profile-grid { display: grid; gap: 0.75rem; grid-template-columns: repeat(auto-fill, minmax(17rem, 1fr)); }
/* A tinted card for the one step the page asks for. */
.fleet-next { background: color-mix(in srgb, var(--btn-primary) 10%, var(--card)); border-color: color-mix(in srgb, var(--btn-primary) 35%, var(--border)); }
/* Rows and figures divided by lines: the host ships no such dividers. */
.fleet-rows > * + * { border-top: 1px solid var(--border); }
.fleet-figures { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 1.25rem 0; }
.fleet-figures > * { padding: 0 1.25rem; }
.fleet-figures > :nth-child(even) { border-left: 1px solid var(--border); }
/* A label beside its value, with every value in one column. */
.fleet-detail { display: grid; grid-template-columns: 6.5rem minmax(0, 1fr); gap: 0 0.75rem; }
/* The slot: the name takes a fixed part, the commands fill the rest, and each takes a line where they don't fit. */
.fleet-slot-state[data-login] { flex: 1 1 18rem; }
.fleet-slot-login { flex: 1 1 20rem; }
.fleet-chart { height: 11rem; width: 100%; aspect-ratio: auto; }
/* The drawing of the server's front. Dark in both themes, as metal is. */
.fleet-server-band { background: var(--glacier-mist-900); padding: 1.25rem; container-type: inline-size; }
.dark .fleet-server-band { background: var(--sidebar); }
.fleet-server { --front: color-mix(in srgb, var(--midnight-fjord) 88%, black); --bay: color-mix(in srgb, var(--glacier-mist-700) 14%, var(--front)); --unlit: color-mix(in srgb, var(--glacier-mist-700) 38%, var(--front)); --lit: color-mix(in srgb, var(--success) 60%, var(--glacier-mist-700)); display: flex; align-items: stretch; gap: 10px; padding: 10px; min-height: 88px; border-radius: 6px; border: 1px solid var(--bay); background: var(--front); color: var(--glacier-mist-700); }
.fleet-server[data-ghost] { opacity: 0.45; }
.fleet-server-lights { display: flex; flex-direction: column; justify-content: center; gap: 10px; padding: 0 8px; }
.fleet-light { width: 6px; height: 6px; flex-shrink: 0; border-radius: 9999px; background: var(--unlit); }
.fleet-server-lights .fleet-light { width: 9px; height: 9px; }
.fleet-server[data-lit] .fleet-light:first-child { background: var(--lit); box-shadow: 0 0 6px color-mix(in srgb, var(--success) 70%, transparent); }
.fleet-bays { display: grid; flex: 0 1 auto; gap: 6px; grid-template-columns: repeat(var(--bays), minmax(0, 1fr)); width: calc(var(--bays) * 5.875rem); min-width: 0; }
.fleet-bay { display: flex; flex-direction: column; justify-content: space-between; gap: 6px; min-width: 0; min-height: 30px; padding: 7px; overflow: hidden; border-radius: 3px; background: var(--bay); }
.fleet-bay-size { font-size: 11px; line-height: 1; white-space: nowrap; }
.fleet-bays[data-many] .fleet-bay { flex-direction: row; align-items: center; }
.fleet-vent { flex: 1 1 2rem; min-width: 1rem; border-radius: 3px; border: 8px solid var(--bay); background: repeating-linear-gradient(to bottom, var(--front) 0 4px, var(--bay) 4px 9px); }
@container (max-width: 60rem) {
  .fleet-bays[data-many] .fleet-bay-size { display: none; }
}
@container (max-width: 40rem) {
  .fleet-server-lights { padding: 0 2px; }
  .fleet-bays { grid-template-columns: repeat(var(--bays-narrow), minmax(0, 1fr)); flex: 1 1 0; }
  .fleet-bays[data-few] { flex: 0 1 auto; width: calc(var(--bays) * 4.5rem); }
  .fleet-bays:not([data-few]) + .fleet-vent { display: none; }
}
@media (min-width: 64rem) {
  .fleet-server-band { padding: 2.75rem 2.5rem; }
  .fleet-detail { grid-template-columns: 7.5rem minmax(0, 1fr); }
  .fleet-slot-state[data-login="installed"] { flex: 0 0 16rem; }
  .fleet-figures { grid-template-columns: repeat(4, minmax(0, 1fr)); }
  .fleet-figures > * + * { border-left: 1px solid var(--border); }
}`;

export function FleetStyles() {
  return <style>{FLEET_CSS}</style>;
}
