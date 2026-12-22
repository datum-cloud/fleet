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
.fleet-warn { color: var(--warning); }
.fleet-profile-grid { display: grid; gap: 0.75rem; grid-template-columns: repeat(auto-fill, minmax(17rem, 1fr)); }
/* A tinted card for the one step the page asks for. */
.fleet-next { background: color-mix(in srgb, var(--btn-primary) 10%, var(--card)); border-color: color-mix(in srgb, var(--btn-primary) 35%, var(--border)); }
/* Rows and figures divided by lines: the host ships no such dividers. */
.fleet-rows > * + * { border-top: 1px solid var(--border); }
.fleet-figures { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 1.25rem 0; }
.fleet-figures > * { padding: 0 1.25rem; }
.fleet-figures > :nth-child(even) { border-left: 1px solid var(--border); }
.fleet-chart { height: 11rem; width: 100%; aspect-ratio: auto; }
/* The drawing of the server's front. Dark in both themes, as metal is. */
.fleet-server-band { background: var(--sidebar); container-type: inline-size; }
.fleet-server { --front: color-mix(in srgb, var(--midnight-fjord) 88%, black); --line: color-mix(in srgb, var(--glacier-mist-700) 22%, var(--front)); --unlit: color-mix(in srgb, var(--glacier-mist-700) 35%, var(--front)); display: flex; align-items: stretch; gap: 10px; padding: 10px; min-height: 76px; border-radius: 8px; border: 1px solid var(--line); background: var(--front); color: var(--glacier-mist-700); }
.fleet-server[data-ghost] { opacity: 0.45; }
.fleet-server-lights { display: flex; flex-direction: column; justify-content: center; gap: 8px; }
.fleet-light { width: 6px; height: 6px; flex-shrink: 0; border-radius: 9999px; background: var(--unlit); }
.fleet-server[data-lit] .fleet-light { background: var(--success); }
.fleet-bays { display: grid; flex: 0 1 auto; gap: 5px; grid-template-columns: repeat(var(--bays), minmax(0, 5.5rem)); width: calc(var(--bays) * 5.5rem); min-width: 0; }
.fleet-bay { display: flex; flex-direction: column; justify-content: space-between; gap: 6px; min-width: 0; min-height: 26px; padding: 5px; overflow: hidden; border-radius: 4px; border: 1px solid var(--line); }
.fleet-bay-size { font-family: var(--font-mono); font-size: 10px; line-height: 1; white-space: nowrap; }
.fleet-bays[data-many] .fleet-bay { flex-direction: row; align-items: center; }
.fleet-vent { flex: 1 1 2rem; min-width: 1rem; border-radius: 4px; background: repeating-linear-gradient(to bottom, var(--line) 0 2px, transparent 2px 8px); }
@container (max-width: 64rem) {
  .fleet-bays[data-many] .fleet-bay-size { display: none; }
}
@container (max-width: 40rem) {
  .fleet-bays { grid-template-columns: repeat(var(--bays-narrow), minmax(0, 1fr)); flex: 1 1 0; }
  .fleet-bays + .fleet-vent { display: none; }
}
@media (min-width: 64rem) {
  .fleet-figures { grid-template-columns: repeat(4, minmax(0, 1fr)); }
  .fleet-figures > * + * { border-left: 1px solid var(--border); }
}`;

export function FleetStyles() {
  return <style>{FLEET_CSS}</style>;
}
