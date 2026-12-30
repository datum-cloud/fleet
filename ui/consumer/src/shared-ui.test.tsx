// The shared Machine components of ui/shared/ui, each in its states. Vitest
// runs only test files inside a plugin, so they are tested here.

import { readOsStatus, readPower, readDrive, readPorts, type OutcomeView, type PowerView } from '../../shared/machine-status';
import { installCommand, retryName } from '../../shared/metal-commands';
import { CommandSnippet, CopyButton, DriveRow, LastInstall, OperationOutcome, OperationSteps, OsStatus, OutcomeFacts, PortRow, PowerReading, When, type OperationStep } from '../../shared/ui';
import { DRIVE_WORDS, LAST_INSTALL_WORDS, NETWORK_WORDS, POWER_READING_WORDS, STEP_WORDS } from '../../shared/wording';
import { act, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const NOW = Date.parse('2026-12-21T12:00:00Z');
const MIN = 60_000;
const ago = (minutes: number) => new Date(NOW - minutes * MIN).toISOString();
const IMAGE = { name: 'debian-12', displayName: 'Debian 12', buildDate: '2026-12-15' };
const os = (state: string, extra = {}) => readOsStatus({ state, ...extra })!;

// DateTime reads the clock itself, so the clock is NOW too.
beforeEach(() => vi.useFakeTimers({ now: NOW, toFake: ['Date'] }));
afterEach(() => vi.useRealTimers());

describe('OsStatus', () => {
  it.each([
    ['Installed', { current: { installationRef: { name: 'a' }, image: IMAGE } }, 'Debian 12'],
    ['NotInstalled', {}, 'Not installed'],
    ['ExistingSystem', {}, 'Existing system'],
  ])('shows %s as muted text, never a chip', (state, extra, text) => {
    render(<OsStatus os={os(state, extra)} />);
    const shown = screen.getByTestId('fleet-os-status');
    expect(shown).toHaveTextContent(new RegExp(`^${text}$`));
    expect(shown).toHaveClass('text-muted-foreground');
    expect(shown).not.toHaveClass('fleet-chip');
  });

  it.each([
    ['Waiting', 'waiting', 'Debian 12 · Waiting'],
    ['Installing', 'working', 'Debian 12 · Installing'],
    ['Reinstalling', 'working', 'Debian 12 · Reinstalling'],
    ['Erasing', 'quiet', 'Erasing'],
    ['Unknown', 'attention', 'OS unknown'],
  ])('shows %s as a chip (%s)', (state, tone, text) => {
    render(<OsStatus os={os(state, { attempt: { installationRef: { name: 'b' }, image: IMAGE } })} />);
    const shown = screen.getByTestId('fleet-os-status');
    expect(shown).toHaveClass('fleet-chip');
    expect(shown).toHaveAttribute('data-tone', tone);
    expect(shown).toHaveTextContent(text);
    expect(shown.querySelector('svg')).not.toBeNull();
  });

  it('leaves the image out when asked', () => {
    render(<OsStatus os={os('Installing', { attempt: { installationRef: { name: 'b' }, image: IMAGE } })} withImage={false} />);
    expect(screen.getByTestId('fleet-os-status')).toHaveTextContent(/^Installing$/);
  });
});

describe('LastInstall', () => {
  it.each([
    ['Failed', 'Last install failed', true],
    ['Interrupted', 'Last install interrupted', false],
    ['NotConfirmed', 'Last install not confirmed', false],
    ['NotAccepted', 'Last install not accepted', false],
  ])('marks %s as "%s", red only for Failed', (result, words, red) => {
    render(<LastInstall result={result} />);
    const marker = screen.getByTestId('fleet-last-install');
    expect(marker).toHaveTextContent(new RegExp(`^${words}$`));
    expect(marker.classList.contains('fleet-bad')).toBe(red);
    expect(marker.classList.contains('text-muted-foreground')).toBe(!red);
    expect(!!marker.querySelector('svg')).toBe(red);
  });

  it('marks nothing for a cancelled attempt or a result it does not know, and has staff words', () => {
    const { container } = render(
      <>
        <LastInstall result="Cancelled" />
        <LastInstall result="SomethingNew" />
      </>
    );
    expect(container).toBeEmptyDOMElement();
    render(<LastInstall result="NotAccepted" audience="staff" />);
    expect(screen.getByTestId('fleet-last-install')).toHaveTextContent(LAST_INSTALL_WORDS.NotAccepted.staff);
  });
});

describe('OperationOutcome', () => {
  it.each([
    ['Installed', 'success', ''],
    ['Failed', 'danger', 'fleet-bad'],
    ['NotConfirmed', 'muted', 'text-muted-foreground'],
    ['Interrupted', 'muted', 'text-muted-foreground'],
  ] as const)('shows %s as text, coloured %s', (result, tone, className) => {
    render(<OperationOutcome outcome={{ result, label: result, tone }} />);
    const shown = screen.getByTestId('fleet-outcome');
    expect(shown).toHaveAttribute('data-tone', tone);
    if (className) expect(shown).toHaveClass(className);
    expect(shown).not.toHaveClass('fleet-chip');
  });

  it('shows a pill only when asked, red only for Failed', () => {
    render(
      <>
        <OperationOutcome outcome={{ result: 'Failed', label: 'Failed', tone: 'danger' }} variant="pill" icon />
        <OperationOutcome outcome={{ result: 'Interrupted', label: 'Interrupted', tone: 'muted' }} variant="pill" icon />
      </>
    );
    const [failed, interrupted] = screen.getAllByTestId('fleet-outcome');
    expect(failed).toHaveClass('fleet-chip');
    expect(failed).toHaveAttribute('data-tone', 'danger');
    expect(interrupted).toHaveAttribute('data-tone', 'quiet');
    expect(failed.querySelector('svg')).not.toBeNull();
    // A muted ending has no mark that could read as "retry".
    expect(interrupted.querySelector('svg')).toBeNull();
  });
});

describe('OperationSteps', () => {
  const step = (label: string, state: OperationStep['state'], start?: number, end?: number): OperationStep => ({
    label,
    state,
    startedAt: start === undefined ? undefined : ago(start),
    endedAt: end === undefined ? undefined : ago(end),
  });
  const FIVE = [step('One', 'Done', 20, 19), step('Two', 'Done', 19, 17), step('Three', 'Running', 17), step('Four', 'Pending'), step('Five', 'Pending')];
  const rows = () => screen.getAllByTestId('fleet-step').map((row) => row.textContent);

  it('folds the leading done steps into one row, with their time', () => {
    render(<OperationSteps steps={FIVE} now={NOW} />);
    expect(rows()[0]).toBe(`${STEP_WORDS.folded(2)}: Done3m 00s`);
    expect(rows()).toHaveLength(4);
    expect(rows()[1]).toMatch(/^Three: In progress17m 00s so far$/);
  });

  it('shows every step when folding is off, and cuts the tail to "n more" when asked', () => {
    const { unmount } = render(<OperationSteps steps={FIVE} now={NOW} fold={false} />);
    expect(rows()).toHaveLength(5);
    unmount();
    render(<OperationSteps steps={FIVE} now={NOW} fold={false} tail={0} />);
    expect(rows()).toHaveLength(3);
    expect(screen.getByText(STEP_WORDS.more(2))).toBeInTheDocument();
  });

  it('marks a stalled step, with the API’s sentence in its tooltip, and the last report in amber', () => {
    const stalled = [step('One', 'Done', 30, 29), step('Two', 'Stalled', 29)];
    render(<OperationSteps steps={stalled} now={NOW} lastReportAt={ago(15)} reportExpected stalled stalledMessage="The server has not reported." />);
    const row = screen.getAllByTestId('fleet-step')[1];
    expect(row).toHaveAttribute('data-state', 'Stalled');
    expect(within(row).getByText(STEP_WORDS.states.Stalled)).toBeInTheDocument();
    const meta = screen.getByTestId('fleet-steps-meta');
    expect(meta).toHaveTextContent(STEP_WORDS.lastReport);
    expect(meta.firstElementChild).toHaveClass('fleet-warn');
  });

  it('says when no report came yet, the deadlines, and the overdue sentence, only while a step runs', () => {
    const { unmount } = render(
      <OperationSteps steps={FIVE} now={NOW} reportExpected deadline={ago(-10)} stepDeadline={ago(1)} overdue overdueMessage="The install is past its deadline." />
    );
    const meta = screen.getByTestId('fleet-steps-meta');
    expect(meta).toHaveTextContent(STEP_WORDS.noReport);
    expect(meta).toHaveTextContent(STEP_WORDS.stepDeadline);
    expect(meta).toHaveTextContent(STEP_WORDS.deadline);
    expect(meta).toHaveTextContent('The install is past its deadline.');
    unmount();
    render(<OperationSteps steps={[step('One', 'Done', 3, 2), step('Two', 'Failed', 2, 1)]} now={NOW} reportExpected deadline={ago(-10)} />);
    expect(screen.queryByTestId('fleet-steps-meta')).toBeNull();
  });

  it('shows a step’s detail beside its label', () => {
    render(<OperationSteps steps={[{ ...step('One', 'Done', 3, 2), detail: 'Installer fetched' }]} now={NOW} />);
    expect(screen.getByTestId('fleet-step')).toHaveTextContent('Installer fetched');
  });
});

describe('PowerReading', () => {
  const power = (state: 'On' | 'Off' | 'Unknown', readAgo?: number, extra: Partial<PowerView> = {}): PowerView => ({
    ...readPower({ spec: {}, status: { power: { state, observedAt: readAgo === undefined ? undefined : ago(readAgo) } } }, NOW)!,
    ...extra,
  });

  it('shows a fresh reading with its age, or only the value in a table', () => {
    const { unmount } = render(<PowerReading power={power('On', 2)} now={NOW} />);
    expect(screen.getByTestId('fleet-power')).toHaveTextContent(/^On· 2 minutes ago$/);
    unmount();
    render(<PowerReading power={power('On', 2)} now={NOW} variant="value" />);
    expect(screen.getByTestId('fleet-power')).toHaveTextContent(/^On$/);
  });

  it('keeps a stale reading’s value, muted with a clock mark', () => {
    render(<PowerReading power={power('Off', 30)} now={NOW} variant="value" />);
    const shown = screen.getByTestId('fleet-power');
    expect(shown).toHaveAttribute('data-stale', 'true');
    expect(shown).toHaveTextContent(/^Off$/);
    expect(within(shown).getByLabelText(POWER_READING_WORDS.staleTitle)).toBeInTheDocument();
  });

  it('shows a reading without a time as its value only', () => {
    render(<PowerReading power={power('Unknown')} now={NOW} />);
    expect(screen.getByTestId('fleet-power')).toHaveTextContent(/^Unknown$/);
  });

  it('says Powering on with a spinner, and amber once slow', () => {
    const { unmount } = render(<PowerReading power={power('Off', 1, { pending: { target: 'On', since: ago(2), slow: false } })} now={NOW} />);
    let shown = screen.getByTestId('fleet-power');
    expect(shown).toHaveAttribute('data-state', 'pending');
    expect(shown).toHaveTextContent(POWER_READING_WORDS.pending.On);
    expect(shown).not.toHaveClass('fleet-warn');
    unmount();
    render(<PowerReading power={power('On', 1, { pending: { target: 'Off', since: ago(14), slow: true } })} now={NOW} />);
    shown = screen.getByTestId('fleet-power');
    expect(shown).toHaveTextContent(POWER_READING_WORDS.pending.Off);
    expect(shown).toHaveClass('fleet-warn');
    expect(shown).toHaveAttribute('data-slow', 'true');
  });
});

describe('DriveRow', () => {
  it('shows the size and type, and Boot disk for the boot drive', () => {
    render(<DriveRow drive={readDrive({ name: 'disk-0', sizeBytes: 960e9, type: 'NVMe', boot: true })} now={NOW} />);
    const row = screen.getByTestId('fleet-drive');
    expect(row).toHaveTextContent('960 GB NVMe');
    expect(row).toHaveTextContent(DRIVE_WORDS.boot);
    expect(row).not.toHaveTextContent('disk-0');
  });

  it.each([
    ['Pending', 'Waiting to erase'],
    ['Erasing', 'Erasing40%'],
    ['Erased', 'Erased'],
    ['Failed', 'Erase failed'],
  ] as const)('shows the erase %s in place of the boot mark', (state, text) => {
    render(<DriveRow drive={readDrive({ name: 'disk-0', boot: true, erase: { state, percent: 40 } })} now={NOW} />);
    expect(screen.getByTestId('fleet-drive-erase')).toHaveTextContent(text);
    expect(screen.getByTestId('fleet-drive')).toHaveTextContent(DRIVE_WORDS.sizeUnknown);
    expect(screen.getByTestId('fleet-drive')).not.toHaveTextContent(DRIVE_WORDS.boot);
  });

  it('opens staff extras under the row, with the drive name when asked', () => {
    render(
      <DriveRow drive={readDrive({ name: 'disk-1', sizeBytes: 3.84e12 })} now={NOW} name lead="Bay 2">
        <span>Serial SN-EXAMPLE-1</span>
      </DriveRow>
    );
    const row = screen.getByTestId('fleet-drive');
    expect(row).toHaveTextContent('Bay 2');
    expect(row.querySelector('details')).toHaveTextContent('Serial SN-EXAMPLE-1');
    // The name shows once; the summary is a chevron with a label for screen readers.
    expect(within(row).getAllByText('disk-1')).toHaveLength(1);
    expect(row.querySelector('summary svg')).not.toBeNull();
    expect(row.querySelector('summary')).toHaveTextContent(DRIVE_WORDS.details('disk-1'));
  });
});

describe('CommandSnippet', () => {
  it('copies the exact command and says so', async () => {
    const writeText = vi.fn(async () => {});
    vi.stubGlobal('navigator', Object.assign(Object.create(navigator), { clipboard: { writeText } }));
    try {
      render(<CommandSnippet command="datumctl metal install web-1 --image debian-12" label="Run" note="Needs datumctl." />);
      const snippet = screen.getByTestId('fleet-command');
      expect(snippet).toHaveTextContent('Run');
      expect(snippet).toHaveTextContent('Needs datumctl.');
      await act(async () => void fireEvent.click(screen.getByRole('button', { name: 'Copy datumctl metal install web-1 --image debian-12' })));
      expect(writeText).toHaveBeenCalledWith('datumctl metal install web-1 --image debian-12');
      expect(await screen.findByRole('button', { name: 'Copied' })).toBeInTheDocument();
    } finally {
      vi.unstubAllGlobals();
    }
  });
});

describe('When', () => {
  it('drops the date of an absolute time on the same day, and keeps it on another', () => {
    const { unmount } = render(<When at="2026-12-21T09:10:00Z" form="absolute" now={NOW} timezone="UTC" />);
    expect(screen.getByTestId('fleet-when')).toHaveTextContent(/^09:10$/);
    unmount();
    render(<When at="2026-12-20T09:10:00Z" form="absolute" now={NOW} timezone="UTC" />);
    expect(screen.getByTestId('fleet-when')).toHaveTextContent(/^20 Dec, 09:10$/);
  });

  it('reads the day in the zone it shows', () => {
    // 23:30 UTC on the 20th is the 21st in Tokyo, the same day as NOW there.
    render(<When at="2026-12-20T23:30:00Z" form="absolute" now={NOW} timezone="Asia/Tokyo" />);
    expect(screen.getByTestId('fleet-when')).toHaveTextContent(/^08:30$/);
  });

  it.each([
    [ago(5), 'relative', 'relative'],
    [ago(2 * 24 * 60), 'relative', 'date'],
    [ago(5), 'absolute', 'absolute'],
  ] as const)('shows %s asked as %s in the form %s', (at, form, shown) => {
    render(<When at={at} form={form} now={NOW} />);
    expect(screen.getByTestId('fleet-when')).toHaveAttribute('data-form', shown);
  });

  it('shows nothing for a missing or unreadable time', () => {
    const { container } = render(
      <>
        <When at={undefined} form="relative" />
        <When at="not a time" form="absolute" />
      </>
    );
    expect(container).toBeEmptyDOMElement();
  });
});

describe('PortRow', () => {
  const network = { apiGroup: 'networking.datumapis.com', kind: 'Network', namespace: 'default', name: 'production' };
  const port = (conditions: { type: string; status: 'True' | 'False' | 'Unknown'; lastTransitionTime?: string }[], extra = {}) =>
    readPorts({
      status: {
        allocatedHardware: { hardware: { interfaces: [{ name: 'port-1', speed: '25G' }, { name: 'port-2' }] } },
        network: {
          interfaces: [
            {
              name: 'port-1',
              network,
              macAddress: '02:00:00:00:00:01',
              mtu: 9000,
              addresses: [{ address: '198.51.100.24', family: 'IPv4', gateway: '198.51.100.1' }],
              externalAddresses: [{ address: '203.0.113.24', family: 'IPv4', classRef: { name: 'public' } }],
              routes: [{ destination: '0.0.0.0/0', gateway: '198.51.100.1' }],
              dns: { servers: ['198.51.100.53'] },
              conditions,
              ...extra,
            },
          ],
        },
      },
    });
  const ready = ['Allocated', 'Prepared', 'Programmed'].map((type) => ({ type, status: 'True' as const }));

  it('shows name, speed, network and each address with Copy, the public one marked, and no mark when attached', () => {
    render(<PortRow port={port(ready)[0]} now={NOW} />);
    const row = screen.getByTestId('fleet-port');
    expect(row).toHaveTextContent(/^port-125 Gb\/sproduction203\.0\.113\.24PublicCopy198\.51\.100\.24Copy/);
    expect(screen.queryByTestId('fleet-port-mark')).toBeNull();
    expect(screen.getAllByTestId('fleet-port-address').map((a) => a.hasAttribute('data-public'))).toEqual([true, false]);
    expect(screen.getByRole('button', { name: 'Copy 203.0.113.24' })).toBeInTheDocument();
  });

  it('opens the MAC, MTU, gateway, routes and DNS from the row', () => {
    render(<PortRow port={port(ready)[0]} now={NOW} />);
    const toggle = screen.getByRole('button', { name: NETWORK_WORDS.details('port-1') });
    expect(toggle).toHaveAttribute('aria-expanded', 'false');
    expect(screen.getByText('02:00:00:00:00:01').closest('dl')).not.toBeVisible();
    fireEvent.click(toggle);
    expect(toggle).toHaveAttribute('aria-expanded', 'true');
    const facts = screen.getByText('02:00:00:00:00:01').closest('dl') as HTMLElement;
    expect(facts).toHaveTextContent('MAC02:00:00:00:00:01MTU9000Gateway198.51.100.1RoutesDefault via 198.51.100.1DNS198.51.100.53');
  });

  it('reads Not connected with nothing to open on a port with nothing attached', () => {
    render(<PortRow port={port(ready)[1]} now={NOW} />);
    expect(screen.getByTestId('fleet-port')).toHaveTextContent(/^port-2Not connected$/);
    expect(screen.queryByRole('button')).toBeNull();
    expect(screen.queryByTestId('fleet-port-mark')).toBeNull();
  });

  it.each([
    ['waiting', [{ type: 'Allocated', status: 'Unknown' as const, lastTransitionTime: ago(2) }], NETWORK_WORDS.waiting, NETWORK_WORDS.waitingTitle, "The network hasn't given this port its addresses yet."],
    ['failing', [...ready.slice(0, 2), { type: 'Programmed', status: 'False' as const, lastTransitionTime: ago(2) }], NETWORK_WORDS.failing, NETWORK_WORDS.failingTitle, "The switch port couldn't be set up."],
  ])('marks a %s port once, with why in its tooltip', async (state, conditions, label, title, why) => {
    render(<PortRow port={port(conditions)[0]} now={NOW} />);
    const mark = screen.getByTestId('fleet-port-mark');
    expect(mark).toHaveAttribute('data-state', state);
    expect(mark).toHaveTextContent(label);
    fireEvent.focus(mark.parentElement as HTMLElement);
    expect((await screen.findAllByText(title)).length).toBeGreaterThan(0);
    expect(screen.getAllByText(why).length).toBeGreaterThan(0);
  });
});

describe('OutcomeFacts', () => {
  const outcome: OutcomeView = {
    result: 'Failed',
    label: 'Install failed',
    tone: 'danger',
    cause: "The server didn't start the installer.",
    sideLabel: "On Datum's side",
    disk: { effect: 'Unchanged', label: 'Unchanged', sentence: "The disk wasn't changed." },
    endedAt: ago(40),
  };

  it('says the ending once, then the cause, the disk and what is next', () => {
    render(<OutcomeFacts outcome={outcome} now={NOW} subject="Debian 12" next={<span>do this</span>} label="Last install" />);
    const panel = screen.getByRole('group', { name: 'Last install' });
    expect(panel).toHaveAttribute('data-tone', 'danger');
    expect(within(panel).getAllByText('Install failed')).toHaveLength(1);
    expect(panel).toHaveTextContent('Install failedDebian 1240 minutes ago');
    // The cause sentence says whose side it is on, so the side label isn't repeated.
    expect(panel).toHaveTextContent("CauseThe server didn't start the installer.DiskUnchangedNextdo this");
  });

  it('shows whose side only when asked for', () => {
    render(<OutcomeFacts outcome={outcome} now={NOW} side label="Last install" />);
    expect(screen.getByRole('group', { name: 'Last install' })).toHaveTextContent("CauseThe server didn't start the installer.On Datum's side");
  });

  it('leaves out the rows it has nothing for', () => {
    render(<OutcomeFacts outcome={{ result: 'Interrupted', label: 'Install interrupted', tone: 'muted' }} now={NOW} />);
    expect(screen.getByTestId('fleet-outcome-facts').querySelector('dl')).toBeNull();
  });
});

describe('CopyButton', () => {
  it('copies its value and says so', async () => {
    const writeText = vi.fn(async () => {});
    vi.stubGlobal('navigator', Object.assign(Object.create(navigator), { clipboard: { writeText } }));
    render(<CopyButton value="198.51.100.24" />);
    await act(async () => void fireEvent.click(screen.getByRole('button', { name: 'Copy 198.51.100.24' })));
    expect(writeText).toHaveBeenCalledWith('198.51.100.24');
    expect(screen.getByRole('button')).toHaveTextContent('Copied');
    vi.unstubAllGlobals();
  });
});

describe('the datumctl metal commands', () => {
  it('writes install and reinstall with the flags the command line takes', () => {
    expect(installCommand({ verb: 'install', machine: 'web-1', image: 'debian-12-20261215', keys: true, project: 'project-a' })).toBe(
      'datumctl metal install web-1 --image debian-12-20261215 --ssh-key <your-key.pub> --project project-a'
    );
    expect(installCommand({ verb: 'reinstall', machine: 'db-2', image: 'talos-1-14-8', keys: false, replaces: 'db-2-7c41e0b2', project: 'project-a' })).toBe(
      'datumctl metal reinstall db-2 --image talos-1-14-8 --replaces db-2-7c41e0b2 --project project-a'
    );
    // install takes no --replaces.
    expect(installCommand({ verb: 'install', machine: 'web-1', keys: false, replaces: 'x', name: 'web-1-a-2' })).toBe('datumctl metal install web-1 --image <image> --name web-1-a-2');
  });

  it('names a retry as the command line does, within the name limit', () => {
    expect(retryName('db-2-a81d55f0', ['db-2-a81d55f0'])).toBe('db-2-a81d55f0-2');
    expect(retryName('db-2-a81d55f0', ['db-2-a81d55f0', 'db-2-a81d55f0-2'])).toBe('db-2-a81d55f0-3');
    // A retry that failed again counts on from its base.
    expect(retryName('db-2-a81d55f0-2', ['db-2-a81d55f0', 'db-2-a81d55f0-2'])).toBe('db-2-a81d55f0-3');
    const long = 'a'.repeat(63);
    expect(retryName(long, [long])).toHaveLength(63);
  });
});
