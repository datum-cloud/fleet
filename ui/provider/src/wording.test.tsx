// The one shared wording test (asset-clarity slice 8): every machine word in
// ui/shared/wording.ts is walked through the customer plugin's status and the
// staff plugin's state, and both must show the word the shared table agrees
// on. It lives in ui/provider because it imports both plugins' view models by
// path, the staff one needs this plugin's packages, and vitest runs only
// test files inside the plugin. Each plugin's page test renders the same
// fixtures (ui/shared/wording-fixtures.ts).

import { render, screen } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router';
import { describe, expect, it } from 'vitest';
import {
  HEALTH_WORDS,
  MACHINE_PAGE_WORDS,
  MACHINE_STEP_WORDS,
  MACHINE_WORDS,
  INSTALL_RESULT_WORDS,
  INSTALL_STEP_WORDS,
  OS_STATE_WORDS,
  POWER_WORDS,
  REASON_WORDS,
  STAGES,
  STEP_STATE_WORDS,
  machineWordKey,
  type MachineWordKey,
} from '../../shared/wording';
import { MACHINE_WORD_FIXTURES, fixtureMachine } from '../../shared/wording-fixtures';
import { machineStatus, reasonText, toMachine, toMachineDetail } from '../../consumer/src/types';
import { machineChip } from '../../consumer/src/machine-chip';
import { MachineStatus } from '../../consumer/src/components/machine-status';
import { MachineStateText } from './components/machine-table';
import { MACHINE_REASON, machineState } from './lib/machine-state';

const KEYS = Object.keys(MACHINE_WORDS) as MachineWordKey[];

function renderState(key: MachineWordKey) {
  const state = machineState({ machine: fixtureMachine(key), project: 'p1' });
  render(
    <MemoryRouter initialEntries={['/plugins/fleet']}>
      <Routes>
        <Route path="/plugins/:slug" element={<MachineStateText state={state} />} />
      </Routes>
    </MemoryRouter>
  );
  return screen.getByTestId('fleet-plugin-machine-state');
}

describe('the shared wording table', () => {
  it('has the nine stages in lifecycle order, which customers never see', () => {
    expect(STAGES.map((s) => s.staff)).toEqual(['Planned', 'Received', 'Racked', 'Reachable', 'Qualified', 'Offered', 'In use', 'Releasing', 'Retired']);
    expect(STAGES.every((s) => s.customer === null)).toBe(true);
    expect(Object.values(HEALTH_WORDS).map((h) => h.staff)).toEqual(['OK', 'Needs action', 'Unknown']);
  });

  it('has a fixture for every machine word, and each fixture reads as its own word', () => {
    expect(Object.keys(MACHINE_WORD_FIXTURES).sort()).toEqual([...KEYS].sort());
    for (const key of KEYS) {
      const { conditions, deleting } = MACHINE_WORD_FIXTURES[key];
      expect(machineWordKey(conditions, deleting), key).toBe(key);
    }
  });

  it('gives customers words with no digits, so no count reaches them', () => {
    const customer = [
      ...[MACHINE_WORDS, POWER_WORDS, OS_STATE_WORDS, INSTALL_RESULT_WORDS, INSTALL_STEP_WORDS, MACHINE_STEP_WORDS, STEP_STATE_WORDS].flatMap((table) =>
        Object.values(table).map((w) => w.customer)
      ),
      ...Object.values(REASON_WORDS).flatMap((w) => (w.customer ? [w.customer] : [])),
    ];
    for (const word of customer) expect(word).not.toMatch(/\d/);
  });
});

describe.each(KEYS)('machine word %s', (key) => {
  const words = MACHINE_WORDS[key];

  // A Machine that holds its server reads as on its own page instead (here,
  // with no OS reported, Assigned); every other word is the customer word.
  it("shows on the customer's Machines page as the customer word", () => {
    const chip = machineChip(toMachineDetail(fixtureMachine(key)), [], true, true);
    render(<MachineStatus chip={chip} />);
    const bound = key === 'ready' || key === 'allocated';
    expect(screen.getByTestId('fleet-plugin-machine-status')).toHaveTextContent(bound ? MACHINE_PAGE_WORDS.assigned.Unknown : words.customer);
  });

  it('reads as the customer word on customer pages', () => {
    expect(machineStatus(toMachine(fixtureMachine(key))).label).toBe(words.customer);
  });

  it("reads as the staff word on staff pages, with the customer's word beside it", () => {
    const state = machineState({ machine: fixtureMachine(key), project: 'p1' });
    expect(state.word).toBe(key);
    // The staff word, then any staff detail: "Rejected · Quota denied".
    expect(state.short === words.staff || state.short.startsWith(`${words.staff} · `), state.short).toBe(true);
    expect(state.customer).toBe(words.customer);
  });

  it("shows on the staff Machines page as the staff word, and the customer's word when it differs", () => {
    const shown = renderState(key);
    expect(shown).toHaveAttribute('data-customer', words.customer);
    const beside = words.customer === words.staff ? '' : ` (customer sees ${words.customer})`;
    expect(shown.textContent).toMatch(new RegExp(`^${words.staff}( · [^(]+)?${beside.replace(/[()]/g, '\\$&')}$`));
  });
});

describe('reason words', () => {
  it('give the same customer word on customer pages as the table', () => {
    for (const [reason, words] of Object.entries(REASON_WORDS)) {
      if (words.customer) expect(reasonText(reason, 'fallback').word, reason).toBe(words.customer);
    }
  });

  it('give the same staff label on staff pages as the table', () => {
    for (const [reason, words] of Object.entries(REASON_WORDS)) {
      if (words.staff) expect(MACHINE_REASON[reason], reason).toEqual({ label: words.staff.label, reason: words.staff.sentence });
    }
  });
});
