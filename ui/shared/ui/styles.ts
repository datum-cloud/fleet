// The styles of the shared components that a host's Tailwind build may not
// include. A plugin injects them once (ui/consumer FleetStyles). Colours come
// from the host theme's variables, so dark mode follows.

export const FLEET_SHARED_CSS = `
/* Badges whose text reads at 4.5:1. datum-ui's light badges draw a pale colour on a tint of itself. */
.fleet-chip { --tone: var(--muted-foreground); background: color-mix(in srgb, var(--tone) 12%, var(--background)); color: color-mix(in srgb, var(--tone) 60%, var(--foreground)); }
.fleet-chip[data-tone="quiet"] { color: color-mix(in srgb, var(--tone) 80%, var(--foreground)); }
.fleet-chip[data-tone="running"], .fleet-chip[data-tone="success"] { --tone: var(--success); }
.fleet-chip[data-tone="next"], .fleet-chip[data-tone="working"] { --tone: var(--primary); }
.fleet-chip[data-tone="warning"], .fleet-chip[data-tone="attention"] { --tone: var(--warning); }
.fleet-chip[data-tone="danger"] { --tone: var(--destructive); }
/* Amber and red mixed with the text colour: the plain ones are too pale to read on a light card. */
.fleet-warn { color: color-mix(in srgb, var(--warning) 60%, var(--foreground)); }
.fleet-bad { color: color-mix(in srgb, var(--destructive) 80%, var(--foreground)); }
.fleet-tip-time { color: var(--muted-foreground); }
/* The step checklist. */
.fleet-steps { display: flex; flex-direction: column; margin: 0; padding: 0; list-style: none; }
.fleet-step { display: grid; grid-template-columns: 1.25rem minmax(0, 1fr) auto; align-items: center; gap: 0.5rem; min-height: 2rem; padding: 0.25rem 0.5rem; border-radius: 0.375rem; font-size: 0.875rem; }
.fleet-step[data-state="Pending"], .fleet-step[data-state="Skipped"] { color: var(--muted-foreground); }
.fleet-step[data-state="Running"] .fleet-step-name, .fleet-step[data-state="Stalled"] .fleet-step-name, .fleet-step[data-state="Failed"] .fleet-step-name { font-weight: 600; }
.fleet-step[data-state="Stalled"] { background: color-mix(in srgb, var(--warning) 12%, transparent); }
.fleet-step[data-state="Stalled"] .fleet-step-mark, .fleet-step[data-state="Stalled"] .fleet-step-note { color: color-mix(in srgb, var(--warning) 60%, var(--foreground)); }
.fleet-step[data-state="Failed"] .fleet-step-mark, .fleet-step[data-state="Failed"] .fleet-step-note { color: color-mix(in srgb, var(--destructive) 80%, var(--foreground)); }
.fleet-step[data-state="Done"] .fleet-step-mark { color: var(--success); }
.fleet-step-mark { display: inline-flex; justify-content: center; }
.fleet-step-name { display: flex; flex-wrap: wrap; gap: 0 0.5rem; min-width: 0; }
.fleet-step-note { color: var(--muted-foreground); font-weight: 400; }
.fleet-step-time { color: var(--muted-foreground); font-size: 0.75rem; font-variant-numeric: tabular-nums; white-space: nowrap; }
.fleet-step-meta { display: flex; flex-wrap: wrap; gap: 0.25rem 1rem; font-size: 0.75rem; color: var(--muted-foreground); }
.fleet-step-meta > * { display: inline-flex; align-items: center; gap: 0.375rem; }
/* The command block. */
.fleet-command { display: flex; min-width: 0; align-items: center; justify-content: space-between; gap: 0.75rem; border-radius: 0.375rem; padding: 0.5rem 0.75rem; background: var(--background); }
/* A drive row. */
.fleet-drive { display: grid; grid-template-columns: minmax(0, 1fr) auto; align-items: center; gap: 0.25rem 0.75rem; min-height: 2.75rem; font-size: 0.875rem; }
.fleet-drive-erase { display: inline-flex; align-items: center; gap: 0.375rem; white-space: nowrap; }
.fleet-drive-erase[data-state="Failed"] { color: color-mix(in srgb, var(--destructive) 80%, var(--foreground)); }
.fleet-drive-erase[data-state="Erased"] svg { color: var(--success); }
.fleet-drive > details { grid-column: 1 / -1; }
`;
