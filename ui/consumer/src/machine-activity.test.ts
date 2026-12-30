import { foldMachineActivity, machineActivityFilter, type ActivityEntry } from '../../shared/machine-activity';
import { describe, expect, it } from 'vitest';

const MACHINE = { apiGroup: 'metal.datumapis.com', kind: 'Machine', name: 'web-1', uid: 'uid-web-1' };
const install = (name: string) => ({ apiGroup: 'metal.datumapis.com', kind: 'Installation', name, uid: `uid-${name}` });
const ALICE = { type: 'user', name: 'alice@example.com', uid: 'user-alice' };
const DATUM = { type: 'controller', name: 'metal.datumapis.com/platform' };
const aliceLink = { marker: 'alice@example.com', resource: { apiGroup: 'iam.miloapis.com', kind: 'User', name: 'user-alice' } };

let n = 0;
function entry(minute: number, summary: string, spec: Partial<ActivityEntry['spec']>): ActivityEntry {
  n += 1;
  return {
    metadata: { name: `act-${n}`, creationTimestamp: new Date(Date.UTC(2026, 11, 24, 12, minute)).toISOString() },
    spec: { summary, changeSource: 'human', actor: ALICE, resource: MACHINE, origin: { type: 'audit', id: `a${n}` }, ...spec },
  };
}

// An install's request names the Installation without its UID; the image label links it with one.
const request = (minute: number, name: string, label = 'Debian 12') =>
  entry(minute, `alice@example.com started ${/^[AEIOU]/.test(label) ? 'an' : 'a'} ${label} install on web-1`, {
    resource: { ...install(name), uid: undefined },
    links: [aliceLink, { marker: label, resource: install(name) }, { marker: 'web-1', resource: { ...MACHINE, uid: undefined } }],
    interface: { type: 'cli', client: 'datumctl' },
  });
const result = (minute: number, name: string, summary: string) =>
  entry(minute, summary, {
    changeSource: 'system',
    actor: DATUM,
    resource: MACHINE,
    related: [install(name)],
    links: [aliceLink, { marker: 'Debian 12', resource: install(name) }, { marker: 'web-1', resource: MACHINE }],
    origin: { type: 'event', id: `e${n}` },
  });
const system = (minute: number, summary: string) => entry(minute, summary, { changeSource: 'system', actor: DATUM, origin: { type: 'event', id: `e${minute}` } });

const newestFirst = (entries: ActivityEntry[]) => [...entries].sort((a, b) => Date.parse(b.metadata.creationTimestamp!) - Date.parse(a.metadata.creationTimestamp!));
const summaries = (entries: ActivityEntry[]) => entries.map((e) => e.spec.summary);

describe('machineActivityFilter', () => {
  it("names the Machine's UID and each install's, once and in a stable order, then the Machine by name", () => {
    expect(machineActivityFilter({ name: 'web-1', uid: 'uid-web-1' }, ['uid-b', 'uid-a', 'uid-b', ''])).toBe(
      "'uid-web-1' in spec.relatedUIDs || 'uid-a' in spec.relatedUIDs || 'uid-b' in spec.relatedUIDs" +
        " || (spec.resource.kind == 'Machine' && spec.resource.name == 'web-1')"
    );
  });

  it('quotes a UID and a name so neither can end the string', () => {
    expect(machineActivityFilter({ name: "w'1", uid: "a'b" })).toBe(
      "'a\\'b' in spec.relatedUIDs || (spec.resource.kind == 'Machine' && spec.resource.name == 'w\\'1')"
    );
  });
});

describe('foldMachineActivity', () => {
  it("folds an install's request into its result, with the request's actor and time", () => {
    const req = request(0, 'web-1-a1');
    const res = result(20, 'web-1-a1', 'alice@example.com installed Debian 12 on web-1');
    const [row, ...rest] = foldMachineActivity(newestFirst([req, res]));
    expect(rest).toEqual([]);
    expect(row.spec.summary).toBe('alice@example.com installed Debian 12 on web-1');
    expect(row.metadata.name).toBe(res.metadata.name);
    expect(row.metadata.creationTimestamp).toBe(req.metadata.creationTimestamp);
    expect(row.spec.actor).toEqual(ALICE);
    expect(row.spec.changeSource).toBe('human');
    expect(row.spec.interface).toEqual({ type: 'cli', client: 'datumctl' });
  });

  it('keeps a failed attempt\'s outcome and leaves an attempt still running as its request', () => {
    const rows = foldMachineActivity(
      newestFirst([
        request(0, 'web-1-a1'),
        result(20, 'web-1-a1', 'alice@example.com started a Debian 12 install on web-1 · Install failed'),
        request(30, 'web-1-a2', 'Ubuntu 24.04'),
      ])
    );
    expect(summaries(rows)).toEqual([
      'alice@example.com started an Ubuntu 24.04 install on web-1',
      'alice@example.com started a Debian 12 install on web-1 · Install failed',
    ]);
  });

  it("shows an install's newest result only, such as Replaced after it succeeded", () => {
    const rows = foldMachineActivity(
      newestFirst([
        request(0, 'web-1-a1'),
        result(20, 'web-1-a1', 'alice@example.com installed Debian 12 on web-1'),
        result(90, 'web-1-a1', 'alice@example.com installed Debian 12 on web-1 · Replaced'),
      ])
    );
    expect(summaries(rows)).toEqual(['alice@example.com installed Debian 12 on web-1 · Replaced']);
  });

  it('shows a result whose request is outside the window as written', () => {
    const res = result(20, 'web-1-a1', 'alice@example.com installed Debian 12 on web-1');
    expect(foldMachineActivity([res])).toEqual([res]);
  });

  it("reads a release with the requester's name in place of Datum, and keeps the erase its own row", () => {
    const release = entry(0, 'alice@example.com started a release of web-1', { links: [aliceLink, { marker: 'web-1', resource: MACHINE }] });
    const erased = system(10, 'Datum erased the disks of web-1');
    const released = system(30, 'Datum released web-1');
    const rows = foldMachineActivity(newestFirst([release, erased, released]));
    expect(summaries(rows)).toEqual(['Datum erased the disks of web-1', 'alice@example.com released web-1']);
    expect(rows[1].spec.links?.[0]).toEqual(aliceLink);
    expect(rows[1].spec.actor).toEqual(ALICE);
  });

  it("pairs a release request named without the Machine's UID, and not another Machine's", () => {
    const named = { ...MACHINE, uid: undefined };
    const other = entry(0, 'alice@example.com started a release of web-2', { resource: { ...named, name: 'web-2' }, links: [aliceLink] });
    const release = entry(1, 'alice@example.com started a release of web-1', { resource: named, links: [aliceLink, { marker: 'web-1', resource: named }] });
    const released = system(30, 'Datum released web-1');
    expect(summaries(foldMachineActivity(newestFirst([other, release, released])))).toEqual([
      'alice@example.com released web-1',
      'alice@example.com started a release of web-2',
    ]);
  });

  it('leaves every other entry as written', () => {
    const entries = newestFirst([entry(0, 'alice@example.com requested web-1', {}), entry(5, 'alice@example.com set the power of web-1 to Off', {})]);
    expect(foldMachineActivity(entries)).toEqual(entries);
  });
});
