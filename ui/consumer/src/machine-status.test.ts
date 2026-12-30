// The shared readers of ui/shared/machine-status.ts and ui/shared/time.ts.
// Vitest runs only test files inside a plugin, so they are tested here.

import {
  buildWords,
  currentPower,
  driveSize,
  ERASE_CUSTOMER_STEP,
  INSTALL_CUSTOMER_STEP,
  osInstalling,
  POWER_PENDING_SLOW_AFTER_MS,
  POWER_READING_STALE_AFTER_MS,
  powerSource,
  readDeviceOperationOutcome,
  readDeviceOperationSteps,
  readDrive,
  readErase,
  readImage,
  readInstallationOutcome,
  readInstallationSteps,
  readInstallationWaiting,
  readOsStatus,
  portSpeed,
  readPorts,
  readPower,
  STEP_STALLED_AFTER_MS,
  type PowerSource,
} from '../../shared/machine-status';
import { formatDuration, RELATIVE_LIMIT_MS, shownForm } from '../../shared/time';
import type { Installation } from '../../shared/installation-api';
import { CAUSES, fixtureInstall, fixtureProgress, STATUS, WAITING_MESSAGES } from './lib/install-fixtures';
import { describe, expect, it } from 'vitest';

const NOW = Date.parse('2026-12-21T12:00:00Z');
const ago = (minutes: number) => new Date(NOW - minutes * 60_000).toISOString();
const MIN = 60_000;
const IMAGE = { name: 'debian-12', displayName: 'Debian 12', buildDate: '2026-12-15' };
const ref = (name: string) => ({ installationRef: { name }, image: IMAGE });
const install = (status: NonNullable<Installation['status']>) => fixtureInstall('m', 'a', ago(60), status);

describe('images', () => {
  it('reads the catalog label and the build date as written', () => {
    expect(readImage(IMAGE)).toEqual({ name: 'debian-12', label: 'Debian 12', build: '15 Dec build', buildDate: '2026-12-15' });
    expect(readImage({ name: 'custom' })).toEqual({ name: 'custom', label: 'custom', build: undefined, buildDate: undefined });
    expect(readImage(undefined)).toBeUndefined();
  });

  it.each([['2026-01-02', '2 Jan build'], ['2026-13-01', undefined], ['15 Dec', undefined], [undefined, undefined]])('words %s as %s', (date, words) => {
    expect(buildWords(date)).toBe(words);
  });
});

describe('the OS status', () => {
  it.each([
    ['NotInstalled', 'settled'],
    ['ExistingSystem', 'settled'],
    ['Installed', 'settled'],
    ['Waiting', 'waiting'],
    ['Installing', 'working'],
    ['Reinstalling', 'working'],
    ['Erasing', 'working'],
    ['Unknown', 'attention'],
    ['SomethingNew', 'attention'],
  ])('reads %s with the tone %s', (state, tone) => {
    expect(readOsStatus({ state })?.tone).toBe(tone);
  });

  it('reads a state it does not know as Unknown, and nothing without a status', () => {
    expect(readOsStatus({ state: 'SomethingNew' })).toMatchObject({ state: 'Unknown', label: 'OS unknown' });
    expect(readOsStatus(undefined)).toBeUndefined();
  });

  it("names the attempt's image while one runs, else the current one's", () => {
    const other = { installationRef: { name: 'b' }, image: { name: 'ubuntu-24-04', displayName: 'Ubuntu 24.04' } };
    const reinstalling = readOsStatus({ state: 'Reinstalling', current: { ...ref('a'), installedAt: ago(90) }, attempt: other });
    expect(reinstalling?.image?.label).toBe('Ubuntu 24.04');
    expect(reinstalling?.current).toMatchObject({ installation: 'a', installedAt: ago(90) });
    expect(readOsStatus({ state: 'Installed', current: ref('a') })?.image?.label).toBe('Debian 12');
    expect(osInstalling(reinstalling)).toBe(true);
    expect(osInstalling(readOsStatus({ state: 'Waiting', attempt: other }))).toBe(false);
  });

  it('keeps the last failure as a marker, in the reader’s words, never as the state', () => {
    const os = readOsStatus({ state: 'Installed', current: ref('a'), lastFailure: { ...ref('b'), outcome: 'NotAccepted', endedAt: ago(5) } });
    expect(os?.state).toBe('Installed');
    expect(os?.lastFailure).toMatchObject({ installation: 'b', result: 'NotAccepted', resultLabel: 'Install not accepted', endedAt: ago(5) });
    expect(readOsStatus({ state: 'Installed', lastFailure: { ...ref('b'), outcome: 'NotAccepted' } }, 'staff')?.lastFailure?.resultLabel).toBe('Install refused');
  });
});

describe('outcomes', () => {
  it('reads an install that ended, with the API’s cause sentence and the disk', () => {
    const outcome = readInstallationOutcome(install(STATUS.failed(ago(10), 2, { cause: CAUSES.installerNotStarted })));
    expect(outcome).toMatchObject({
      result: 'Failed',
      label: 'Install failed',
      tone: 'danger',
      stoppedAt: 'StartingInstaller',
      stoppedAtLabel: 'Starting the installer',
      cause: CAUSES.installerNotStarted.message,
      causeReason: 'InstallerNotStarted',
      side: 'ProviderSide',
      disk: { effect: 'NothingSent' },
      retry: { safe: true, safety: 'Safe' },
      endedAt: ago(10),
    });
  });

  // Only Failed is red, whatever the phase says.
  it.each([
    ['Installed', 'success'],
    ['Failed', 'danger'],
    ['Interrupted', 'muted'],
    ['NotConfirmed', 'muted'],
    ['NotAccepted', 'muted'],
    ['Cancelled', 'muted'],
  ])('colours %s as %s', (result, tone) => {
    const status = { ...STATUS.failed(ago(10), 2, { cause: CAUSES.interrupted }), outcome: { result, diskEffect: 'NothingSent', retry: { safety: 'Safe' }, next: 'None' } };
    expect(readInstallationOutcome(install(status))?.tone).toBe(tone);
  });

  it('reads the phase Replaced as its own muted ending, and nothing before an outcome', () => {
    const replaced = readInstallationOutcome(install({ ...STATUS.installed(ago(100)), phase: 'Replaced', replacedAt: ago(10) }));
    expect(replaced).toMatchObject({ result: 'Replaced', label: 'Replaced', tone: 'muted', replacedAt: ago(10) });
    expect(readInstallationOutcome(install(STATUS.installing(ago(5))))).toBeUndefined();
  });

  it('offers a retry only when the API says it is safe', () => {
    const unsafe = STATUS.failed(ago(10), 3, { cause: CAUSES.interrupted, retry: { safety: 'Unsafe', reason: 'The disk may have changed.' } });
    expect(readInstallationOutcome(install(unsafe))?.retry).toEqual({ safe: false, safety: 'Unsafe', reason: 'The disk may have changed.' });
    const afterFix = STATUS.refused(ago(10), CAUSES.imageUnavailable, { safety: 'AfterFix' }, 'ChooseImage');
    expect(readInstallationOutcome(install(afterFix))?.retry?.safe).toBe(false);
  });

  it("reads a device operation's outcome in staff words, with the API's next sentence", () => {
    const outcome = readDeviceOperationOutcome(
      {
        finishedAt: ago(3),
        outcome: { result: 'Refused', stoppedAt: 'ArmingBoot', cause: { reason: 'BootUnsupported', side: 'Server', message: 'The server refused the boot device.' }, next: 'Fix', nextMessage: 'Check the boot settings, then retry.' },
      },
      (step) => `step ${step}`,
    );
    expect(outcome).toMatchObject({
      result: 'Refused',
      tone: 'muted',
      stoppedAtLabel: 'step ArmingBoot',
      cause: 'The server refused the boot device.',
      side: 'Server',
      nextMessage: 'Check the boot settings, then retry.',
      endedAt: ago(3),
    });
    expect(readDeviceOperationOutcome({ phase: 'Running' })).toBeUndefined();
  });
});

describe('steps', () => {
  it('reads the five customer steps with their durations, the running one to now', () => {
    const view = readInstallationSteps(fixtureProgress(ago(10), 3, 'Running', { lastReportAt: ago(1) }), NOW);
    expect(view?.steps.map((s) => [s.label, s.state])).toEqual([
      ['Waiting for the site', 'Done'],
      ['Preparing the server', 'Done'],
      ['Starting the installer', 'Done'],
      ['Writing the disk', 'Running'],
      ['First boot', 'Pending'],
    ]);
    expect(view?.current).toBe(3);
    expect(view?.steps[0].durationMs).toBe(0.5 * MIN);
    expect(view?.steps[3].durationMs).toBe(NOW - Date.parse(view?.steps[3].startedAt ?? ''));
    expect(view?.steps[4].durationMs).toBeUndefined();
    expect(view?.stalled).toBe(false);
  });

  it('marks a step stalled only when it expects a report and had none for ten minutes', () => {
    const progress = (lastReportAt: string, reportExpected: boolean) => ({ ...fixtureProgress(ago(60), 3), lastReportAt, reportExpected });
    const stalled = readInstallationSteps(progress(ago(STEP_STALLED_AFTER_MS / MIN + 1), true), NOW);
    expect(stalled?.stalled).toBe(true);
    expect(stalled?.steps[3].state).toBe('Stalled');
    expect(readInstallationSteps(progress(ago(STEP_STALLED_AFTER_MS / MIN - 1), true), NOW)?.stalled).toBe(false);
    expect(readInstallationSteps(progress(ago(30), false), NOW)?.stalled).toBe(false);
  });

  it('says a deadline passed', () => {
    const late = { ...fixtureProgress(ago(60), 3), deadline: ago(1) };
    expect(readInstallationSteps(late, NOW)?.overdue).toBe(true);
    expect(readInstallationSteps({ ...late, deadline: ago(-5) }, NOW)?.overdue).toBe(false);
    expect(readInstallationSteps(undefined, NOW)).toBeUndefined();
  });

  it("reads a device operation's kept steps, its open step and the API's sentences", () => {
    const view = readDeviceOperationSteps(
      {
        deadline: ago(-30),
        steps: [{ step: 'PoweringOff', startedAt: ago(20), endedAt: ago(19), state: 'Done' }],
        omittedSteps: 2,
        progress: { step: 'ArmingBoot', stepStartedAt: ago(19), reportExpected: true, lastReportAt: ago(15), stalledMessage: 'The BMC has not answered.', overdueMessage: 'Past its deadline.' },
      },
      NOW,
    );
    expect(view?.steps.map((s) => [s.name, s.state])).toEqual([['PoweringOff', 'Done'], ['ArmingBoot', 'Stalled']]);
    expect(view).toMatchObject({ current: 1, omitted: 2, stalled: true, overdue: false, stalledMessage: 'The BMC has not answered.', overdueMessage: 'Past its deadline.' });
  });

  it('maps each staff install step to the customer step Fleet puts it in', () => {
    expect(new Set(Object.values(INSTALL_CUSTOMER_STEP))).toEqual(new Set(['PreparingServer', 'StartingInstaller', 'WritingDisk', 'FirstBoot']));
    expect(INSTALL_CUSTOMER_STEP.WritingImage).toBe('WritingDisk');
  });
});

describe('waiting installs', () => {
  it("reads the API's sentence for a waiting reason, and nothing for another reason", () => {
    expect(readInstallationWaiting(install(STATUS.waiting('AddressUnavailable', ago(5))))).toEqual({
      reason: 'AddressUnavailable',
      message: WAITING_MESSAGES.AddressUnavailable,
      since: ago(5),
    });
    expect(readInstallationWaiting(install(STATUS.waiting('SomeNewReason', ago(5))))).toBeUndefined();
    expect(readInstallationWaiting(install(STATUS.installed(ago(5))))).toBeUndefined();
    expect(readInstallationWaiting(undefined)).toBeUndefined();
  });
});

describe('power', () => {
  const source = (power: NonNullable<NonNullable<PowerSource['status']>['power']> | undefined, setting?: 'On' | 'Off', message?: string): PowerSource => ({
    spec: { powerState: setting },
    status: { power, conditions: message ? [{ type: 'PowerRequestFulfilled', status: 'False', reason: 'Retrying', message }] : [] },
  });

  it('reads a fresh reading as current, and a stale one as Unknown for decisions', () => {
    const fresh = readPower(source({ state: 'On', observedAt: ago(1) }), NOW);
    expect(fresh).toMatchObject({ state: 'On', stale: false, ageMs: MIN });
    expect(currentPower(fresh)).toBe('On');
    const stale = readPower(source({ state: 'On', observedAt: ago(POWER_READING_STALE_AFTER_MS / MIN + 1) }), NOW);
    expect(stale).toMatchObject({ state: 'On', stale: true });
    expect(currentPower(stale)).toBe('Unknown');
    // A reading without a time is not current either.
    expect(currentPower(readPower(source({ state: 'Off' }), NOW))).toBe('Unknown');
    expect(readPower(source(undefined), NOW)).toBeUndefined();
    // A state this reader does not know reads Unknown.
    expect(readPower(source({ state: 'Sleeping' as never, observedAt: ago(1) }), NOW)?.state).toBe('Unknown');
  });

  it("says a setting waits only from Fleet's pendingSince, slow after ten minutes", () => {
    expect(readPower(source({ state: 'Off', observedAt: ago(1) }, 'On'), NOW)?.pending).toBeUndefined();
    expect(readPower(source({ state: 'Off', observedAt: ago(1), pendingSince: ago(2) }, 'On'), NOW)?.pending).toEqual({ target: 'On', since: ago(2), slow: false });
    const slow = readPower(source({ state: 'Off', observedAt: ago(1), pendingSince: ago(POWER_PENDING_SLOW_AFTER_MS / MIN + 1) }, 'On', 'The server did not turn on in time. Datum tries again.'), NOW);
    expect(slow?.pending?.slow).toBe(true);
    expect(slow?.request).toEqual({ reason: 'Retrying', status: 'False', message: 'The server did not turn on in time. Datum tries again.' });
  });

  it('keeps only the power fields of a Machine', () => {
    const machine = { metadata: { name: 'm' }, spec: { machineClassRef: { name: 'c' }, machineProfileRef: { name: 'p' }, locationRef: { name: 'l' }, powerState: 'On' as const }, status: { power: { state: 'On' as const }, conditions: [{ type: 'Ready', status: 'True' as const }, { type: 'PowerRequestFulfilled', status: 'True' as const }] } };
    expect(powerSource(machine)).toEqual({ spec: { powerState: 'On' }, status: { power: { state: 'On' }, conditions: [{ type: 'PowerRequestFulfilled', status: 'True' }] } });
  });
});

describe('drives', () => {
  it.each([
    [960e9, '960 GB'],
    [3.84e12, '3.84 TB'],
    [999.6e9, '1 TB'],
    [0, undefined],
    [undefined, undefined],
  ])('sizes %s bytes as %s', (bytes, size) => {
    expect(driveSize(bytes)).toBe(size);
  });

  it("reads a drive's erase, with its percent only while it erases", () => {
    expect(readDrive({ name: 'disk-0', sizeBytes: 960e9, type: 'NVMe', boot: true, erase: { state: 'Erasing', percent: 40, startedAt: ago(5) } })).toEqual({
      name: 'disk-0',
      size: '960 GB',
      type: 'NVMe',
      boot: true,
      erase: { state: 'Erasing', label: 'Erasing', percent: 40, startedAt: ago(5), erasedAt: undefined },
    });
    expect(readDrive({ name: 'disk-1', erase: { state: 'Erased', percent: 100, erasedAt: ago(1) } }).erase).toMatchObject({ label: 'Erased', percent: undefined });
    expect(readDrive({ name: 'disk-2' })).toMatchObject({ boot: false, erase: undefined });
  });

  it("lays the release erase out as its four steps, done up to the reported one", () => {
    const erase = readErase({ status: { release: { erase: { step: 'Erasing' } }, storage: { drives: [{ name: 'disk-0', erase: { state: 'Erased' } }, { name: 'disk-1', erase: { state: 'Erasing', percent: 42 } }] } } });
    expect(erase?.steps.steps.map((step) => [step.label, step.state])).toEqual([
      ['Preparing the server', 'Done'],
      ['Starting the eraser', 'Done'],
      ['Erasing disks', 'Running'],
      ['Verifying', 'Pending'],
    ]);
    expect(erase?.proven).toBe(false);
  });

  it('proves the erase only once its step is gone and every drive reads Erased', () => {
    const erased = { state: 'Erased' as const, erasedAt: '2026-12-28T15:00:00Z' };
    // Every drive done is progress while the wipe still reports a step.
    expect(readErase({ status: { release: { erase: { step: 'Verifying' } }, storage: { drives: [{ name: 'disk-0', erase: erased }] } } })?.proven).toBe(false);
    const proven = readErase({ status: { storage: { drives: [{ name: 'disk-0', erase: erased }, { name: 'disk-1', erase: erased }] } } });
    expect(proven?.proven).toBe(true);
    expect(proven?.steps.steps.every((step) => step.state === 'Done')).toBe(true);
    // A failed or refused wipe removes the entries: nothing is said.
    expect(readErase({ status: { storage: { drives: [{ name: 'disk-0' }, { name: 'disk-1', erase: erased }] } } })).toBeUndefined();
    expect(readErase({ status: {} })).toBeUndefined();
  });
});

describe('readPorts', () => {
  const hardware = { interfaces: [{ name: 'port-1', speed: '25G' }, { name: 'port-2', speed: '25G' }] };
  const attached = (conditions: { type: string; status: 'True' | 'False' | 'Unknown'; lastTransitionTime?: string }[]) => ({
    name: 'port-1',
    network: { apiGroup: 'networking.datumapis.com', kind: 'Network', namespace: 'internal', name: 'production' },
    macAddress: '02:00:00:00:00:01',
    mtu: 9000,
    addresses: [{ address: '198.51.100.24', family: 'IPv4', gateway: '198.51.100.1', primary: true }, { address: '2001:db8::24', family: 'IPv6', gateway: '2001:db8::1' }],
    externalAddresses: [{ address: '203.0.113.24', family: 'IPv4', classRef: { name: 'public' } }],
    routes: [{ destination: '0.0.0.0/0', gateway: '198.51.100.1' }],
    dns: { servers: ['198.51.100.53'] },
    conditions,
  });
  const ready = ['Allocated', 'Prepared', 'Programmed'].map((type) => ({ type, status: 'True' as const }));

  it('joins each reported port to the network attached by its name, public address first', () => {
    const [one, two] = readPorts({ status: { allocatedHardware: { hardware }, network: { interfaces: [attached(ready)] } } });
    expect(one).toMatchObject({ name: 'port-1', speed: '25 Gb/s', network: 'production', state: 'connected', mac: '02:00:00:00:00:01', mtu: 9000, gateways: ['198.51.100.1', '2001:db8::1'], dns: ['198.51.100.53'] });
    expect(one.addresses.map((a) => [a.address, a.public])).toEqual([
      ['203.0.113.24', true],
      ['198.51.100.24', false],
      ['2001:db8::24', false],
    ]);
    expect(two).toMatchObject({ name: 'port-2', state: 'none', addresses: [] });
    expect(two.network).toBeUndefined();
  });

  it('marks a port waiting at its first attach step not done, and failing on one that failed', () => {
    const since = '2026-12-26T11:58:00Z';
    const waiting = readPorts({ status: { allocatedHardware: { hardware }, network: { interfaces: [attached([{ type: 'Allocated', status: 'True' }, { type: 'Prepared', status: 'Unknown', lastTransitionTime: since }])] } } })[0];
    expect(waiting).toMatchObject({ state: 'waiting', step: { type: 'Prepared', since } });
    const failing = readPorts({ status: { allocatedHardware: { hardware }, network: { interfaces: [attached([...ready.slice(0, 2), { type: 'Programmed', status: 'False' }])] } } })[0];
    expect(failing).toMatchObject({ state: 'failing', step: { type: 'Programmed' } });
  });

  it('keeps an attachment on a port the hardware did not report, and reads a partial status', () => {
    expect(readPorts({ status: { network: { interfaces: [attached(ready)] } } }).map((p) => p.name)).toEqual(['port-1']);
    expect(readPorts({ status: { allocatedHardware: {} as never, network: { interfaces: [{} as never] } } })).toEqual([]);
  });
});

describe('the time rule', () => {
  it('shows a relative time older than a day as its date, and an absolute time as itself', () => {
    expect(shownForm(NOW - 5 * MIN, 'relative', NOW)).toBe('relative');
    expect(shownForm(NOW - RELATIVE_LIMIT_MS - 1, 'relative', NOW)).toBe('date');
    expect(shownForm(NOW - 5 * MIN, 'absolute', NOW)).toBe('absolute');
  });

  it.each([
    [45_000, '45s'],
    [9 * MIN + 32_000, '9m 32s'],
    [125 * MIN, '2h 5m'],
    [(3 * 24 + 4) * 60 * MIN, '3d 4h'],
    [-1, '0s'],
  ])('formats %i ms as %s', (ms, words) => {
    expect(formatDuration(ms)).toBe(words);
  });
});

describe('word tables beside the readers', () => {
  it("labels a cause's side for NeedsYou and ProviderSide only", () => {
    const failed = (side: string) => readInstallationOutcome(install(STATUS.failed(ago(10), 2, { cause: { ...CAUSES.installerNotStarted, side } })));
    expect(failed('ProviderSide')?.sideLabel).toBe("On Datum's side");
    expect(failed('NeedsYou')?.sideLabel).toBe('Needs your action');
    expect(failed('Elsewhere')?.sideLabel).toBeUndefined();
  });

  it('maps each staff wipe step to the customer erase step Fleet puts it in', () => {
    expect(ERASE_CUSTOMER_STEP.BMCErasing).toBe('Erasing');
    expect(new Set(Object.values(ERASE_CUSTOMER_STEP))).toEqual(new Set(['Preparing', 'StartingEraser', 'Erasing', 'Verifying']));
  });
});

describe('a port speed', () => {
  it.each([
    ['25G', '25 Gb/s'],
    ['100M', '100 Mb/s'],
    ['10Gbps', '10 Gb/s'],
    ['400 GbE', '400 Gb/s'],
    ['fast', 'fast'],
    ['', undefined],
    [undefined, undefined],
  ] as const)('reads %s as %s', (speed, words) => {
    expect(portSpeed(speed)).toBe(words);
  });
});
