import { machineHistory } from './history';
import { toImage, toInstall } from './installs';
import { FIXTURE_MACHINES } from './lib/fixtures';
import { FIXTURE_IMAGES, fixtureInstall, STATUS } from './lib/install-fixtures';
import { toMachineDetail, type RawMachine } from './types';
import { describe, expect, it } from 'vitest';

const t = (minute: number) => new Date(Date.parse('2026-12-21T12:00:00Z') + minute * 60_000).toISOString();
const machine = (bound: 'True' | 'False' = 'True', deleted?: string) =>
  toMachineDetail({
    metadata: { name: 'm', uid: 'uid-m', creationTimestamp: t(0), deletionTimestamp: deleted },
    spec: FIXTURE_MACHINES[0].spec,
    status: {
      conditions: [
        { type: 'Accepted', status: 'True', lastTransitionTime: t(0) },
        { type: 'Bound', status: bound, lastTransitionTime: t(2) },
      ],
    },
  } as RawMachine);
const images = FIXTURE_IMAGES.map(toImage);
const texts = (...args: Parameters<typeof machineHistory>) => machineHistory(...args).map(({ text }) => text);

describe('the history', () => {
  it('lists what is recorded, newest first, in order within one second', () => {
    const installs = [
      fixtureInstall('m', 'a', t(5), { ...STATUS.installed(t(30)), conditions: STATUS.installing(t(6)).conditions }),
      fixtureInstall('m', 'b', t(40), { ...STATUS.failed('StepFailed', t(50)), conditions: STATUS.failed('StepFailed', t(41)).conditions }),
    ].map(toInstall);
    expect(texts(machine('True', t(60)), installs, images)).toEqual([
      'Release requested',
      'Debian 12 install failed',
      'Debian 12 install accepted',
      'Debian 12 requested',
      'Debian 12 installed',
      'Debian 12 install accepted',
      'Debian 12 requested',
      'Server assigned',
      'Request accepted',
      'Machine requested',
    ]);
  });

  it('claims no assignment once Bound is not True', () => {
    expect(texts(machine('False'))).toEqual(['Request accepted', 'Machine requested']);
  });

  it("never lists another machine's installs, nor an earlier one's of the name", () => {
    const other = toInstall(fixtureInstall('n', 'x', t(5), STATUS.installed(t(9))));
    const earlier = toInstall(fixtureInstall('m', 'y', t(5), { ...STATUS.installed(t(9)), machineUID: 'uid-old' }));
    expect(texts(machine(), [other, earlier])).toEqual(texts(machine()));
  });

  it('never says that an install started, nor that a second one failed', () => {
    const list = (status: Parameters<typeof fixtureInstall>[3]) => texts(machine(), [toInstall(fixtureInstall('m', 'a', t(5), status))], images).slice(0, -3);
    expect(list(STATUS.waiting('AddressUnavailable', t(6)))).toEqual(['Debian 12 requested']);
    expect(list(STATUS.queued(t(6)))).toEqual(['Debian 12 requested']);
    expect(list(STATUS.admitted(t(6)))).toEqual(['Debian 12 install accepted', 'Debian 12 requested']);
    // Fleet took it on, and it ended before it began on the server.
    const expired = { ...STATUS.failed('Expired', t(9)), conditions: STATUS.failed('Expired', t(6)).conditions };
    expect(list(expired)).toEqual(['Debian 12 install failed', 'Debian 12 install accepted', 'Debian 12 requested']);
    expect(list(STATUS.refused('ImageWithdrawn', t(6)))).toEqual(['Debian 12 install failed', 'Debian 12 requested']);
    expect(list(STATUS.refused('OvertakenByInstall', t(6)))).toEqual(["Debian 12 install didn't run", 'Debian 12 requested']);
  });

  it('says that the server was taken back, and that the install did not run only when that is known', () => {
    const ended = (status: Parameters<typeof fixtureInstall>[3]) => texts(machine('False'), [toInstall(fixtureInstall('m', 'a', t(5), status))], images)[0];
    const refused = STATUS.refused('ServerTakenBack', t(6));
    expect(ended(refused)).toBe("Debian 12 install didn't run because the server was taken back");
    expect(ended({ ...refused, outcome: { result: 'NotConfirmed', diskEffect: 'MayHaveChanged', retry: { safety: 'Unsafe' }, next: 'NewMachine' } })).toBe('Debian 12 install has no recorded result. The server was taken back.');
  });

  it('leaves out an event without a time', () => {
    const plain = toMachineDetail({ ...FIXTURE_MACHINES[0], metadata: { name: 'm' }, status: { conditions: [{ type: 'Bound', status: 'True' }] } } as RawMachine);
    expect(machineHistory(plain)).toEqual([]);
  });
});
