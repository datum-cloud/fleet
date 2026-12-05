import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiError } from './api';
import {
  addProfilesPatch,
  ensureReservedOffering,
  fittingProfiles,
  reservationFix,
  reservedOfferingName,
  reservedOfferingStep,
  shortHash,
  stepOffering,
  stepWrites,
  toReservedOffering,
} from './reserved-offering';
import type { MachineCapacity, MachineOffering, MachineProfile, OfferingAssignment } from '../types';

const POOL_LABEL = 'fleet.datumapis.com/capacity-pool';
const HARDWARE = { cpu: { architecture: 'amd64', cores: 24 }, memory: { capacity: '128Gi' } };
const profile = (name: string, cores: number, memory: string): Pick<MachineProfile, 'name' | 'spec'> => ({ name, spec: { cpu: { architecture: 'amd64', cores }, memory: { capacity: memory } } });
const PROFILES = [profile('gp-24c-128g', 24, '128Gi'), profile('large-64c-512g', 64, '512Gi')];

const server = (over: Partial<MachineCapacity> = {}): MachineCapacity => ({
  name: 'srv-1', namespace: 'ns', pool: 'pool-a', labels: { [POOL_LABEL]: 'pool-a' }, allocationPolicy: 'Enabled', hardware: HARDWARE,
  prepared: { state: 'True' }, healthy: { state: 'True' }, available: { state: 'True' }, ...over,
});

const offering = (over: Partial<MachineOffering> = {}): MachineOffering => ({
  name: 'pool-a-reserved', label: 'pool-a-reserved', resourceVersion: '4', allowedProfiles: ['gp-24c-128g'], customProfiles: false, consoleModes: [], powerControl: true,
  capacityNamespace: 'ns', capacityPool: 'pool-a', selector: { matchLabels: { [POOL_LABEL]: 'pool-a' } }, reservedOnly: true, ...over,
});

const assignment = (over: Partial<OfferingAssignment> = {}): OfferingAssignment => ({
  name: 'a', offering: 'standard', audience: { kind: 'all' }, profiles: { mode: 'AllSupported' }, state: 'Active',
  accepted: { state: 'True' }, revoked: { state: 'False' }, published: { state: 'True' }, ...over,
});

describe('reservedOfferingName', () => {
  it('names the offering after its pool', () => {
    expect(reservedOfferingName('edge-metal', 'ns')).toBe('edge-metal-reserved');
  });

  it('makes a pool label that is not a valid name into one', () => {
    expect(reservedOfferingName('Edge_Metal.EU', 'ns')).toBe('edge-metal-eu-reserved');
    expect(reservedOfferingName('--a--b--', 'ns')).toBe('a-b-reserved');
  });

  it('keeps a long pool within 63 characters with a stable tag', () => {
    const pool = `pool-${'x'.repeat(70)}`;
    const name = reservedOfferingName(pool, 'ns');
    expect(name.length).toBeLessThanOrEqual(63);
    expect(name).toMatch(/^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/);
    expect(name).toBe(`${`pool-${'x'.repeat(70)}`.slice(0, 45)}-${shortHash(`ns/${pool}`)}-reserved`);
    expect(reservedOfferingName(pool, 'ns')).toBe(name);
    expect(reservedOfferingName(pool, 'other')).not.toBe(name);
  });

  it('falls back to a tag when the pool label is absent or has no usable character', () => {
    expect(reservedOfferingName(undefined, 'ns')).toBe(`reserved-${shortHash('ns/')}`);
    expect(reservedOfferingName('___', 'ns')).toMatch(/^reserved-[0-9a-f]{8}$/);
  });

  it('adds the tag when another offering already has the name', () => {
    expect(reservedOfferingName('edge-metal', 'ns', (name) => name === 'edge-metal-reserved')).toBe(`edge-metal-${shortHash('ns/edge-metal')}-reserved`);
  });

  it('hashes to eight hex digits, the same every time', () => {
    expect(shortHash('ns/edge-metal')).toMatch(/^[0-9a-f]{8}$/);
    expect(shortHash('ns/edge-metal')).toBe(shortHash('ns/edge-metal'));
    expect(shortHash('')).toBe('811c9dc5');
  });
});

describe('toReservedOffering', () => {
  it('writes a reserved-only offering with the Create dialog defaults', () => {
    expect(toReservedOffering('edge-metal-reserved', 'ns', 'edge-metal', ['gp-24c-128g'])).toEqual({
      metadata: { name: 'edge-metal-reserved' },
      spec: {
        profilePolicy: { allowedProfiles: [{ name: 'gp-24c-128g' }], customProfiles: { enabled: false } },
        access: { consoleModes: [], powerControl: true },
        capacity: { machineCapacities: { namespace: 'ns', selector: { matchLabels: { [POOL_LABEL]: 'edge-metal' } } }, reservedOnly: true },
      },
    });
  });
});

describe('fittingProfiles', () => {
  it('lists the profiles the hardware fits, and none without hardware or a profile spec', () => {
    expect(fittingProfiles(PROFILES, HARDWARE)).toEqual(['gp-24c-128g']);
    expect(fittingProfiles(PROFILES, undefined)).toEqual([]);
    expect(fittingProfiles([{ name: 'p' } as never], HARDWARE)).toEqual([]);
  });
});

describe('reservedOfferingStep', () => {
  it('waits for offerings and profiles', () => {
    expect(reservedOfferingStep(server(), undefined, PROFILES)).toEqual({ kind: 'unknown' });
    expect(reservedOfferingStep(server(), [], undefined)).toEqual({ kind: 'unknown' });
  });

  it('is ready when a reserved-only offering selects the server with a profile it fits', () => {
    const ready = offering();
    expect(reservedOfferingStep(server(), [ready], PROFILES)).toEqual({ kind: 'ready', offering: ready });
    // One taking custom profiles may serve any hardware.
    const custom = offering({ allowedProfiles: [], customProfiles: true });
    expect(reservedOfferingStep(server(), [custom], PROFILES)).toEqual({ kind: 'ready', offering: custom });
  });

  it('creates one for the pool when none selects the server, ignoring ordinary offerings and other pools', () => {
    const others = [offering({ reservedOnly: undefined, name: 'pool-a-standard' }), offering({ name: 'b-reserved', capacityPool: 'pool-b', selector: { matchLabels: { [POOL_LABEL]: 'pool-b' } } })];
    const step = reservedOfferingStep(server(), others, PROFILES);
    expect(step).toMatchObject({ kind: 'create', name: 'pool-a-reserved', profiles: ['gp-24c-128g'] });
    expect(stepOffering(step)).toBe('pool-a-reserved');
    expect(stepWrites(step)).toBe('Adds offering pool-a-reserved with gp-24c-128g.');
  });

  it('picks another name when an offering that does not select the server has the plain one', () => {
    const taken = offering({ capacityPool: 'pool-b', selector: { matchLabels: { [POOL_LABEL]: 'pool-b' } } });
    expect(reservedOfferingStep(server(), [taken], PROFILES)).toMatchObject({ kind: 'create', name: `pool-a-${shortHash('ns/pool-a')}-reserved` });
  });

  it('adds the fitting profiles to a reserved-only offering that lacks them', () => {
    const lacking = offering({ allowedProfiles: ['large-64c-512g'] });
    const step = reservedOfferingStep(server(), [lacking], PROFILES);
    expect(step).toEqual({ kind: 'add-profiles', offering: lacking, profiles: ['gp-24c-128g'] });
    expect(stepWrites(step)).toBe('Adds gp-24c-128g to pool-a-reserved.');
    expect(addProfilesPatch(lacking, ['gp-24c-128g'])).toEqual({ metadata: { resourceVersion: '4' }, spec: { profilePolicy: { allowedProfiles: [{ name: 'large-64c-512g' }, { name: 'gp-24c-128g' }] } } });
  });

  it('blocks a server that fits no profile, has no pool, or has no hardware read', () => {
    expect(reservedOfferingStep(server({ hardware: { ...HARDWARE, cpu: { architecture: 'arm64', cores: 8 } } }), [], PROFILES)).toEqual({ kind: 'blocked', reason: 'The server fits no profile, so no Machine could use it.', profiles: true });
    expect(reservedOfferingStep(server({ pool: undefined, labels: {} }), [], PROFILES)).toEqual({ kind: 'blocked', reason: 'The server has no capacity pool, so no offering can sell it.' });
    expect(reservedOfferingStep(server({ hardware: undefined }), [], PROFILES)).toMatchObject({ kind: 'blocked', reason: "Fleet has not read this server's hardware, so no profile can be matched to it." });
  });
});

describe('reservationFix', () => {
  const reserved = server({ reservedFor: 'proj-a' });

  it('wants nothing of a server not reserved for the project, or while a read is missing', () => {
    expect(reservationFix(server(), 'proj-a', [], [], PROFILES)).toBeUndefined();
    expect(reservationFix(reserved, 'proj-a', undefined, [], PROFILES)).toBeUndefined();
    expect(reservationFix(reserved, 'proj-a', [], undefined, PROFILES)).toBeUndefined();
    expect(reservationFix(reserved, 'proj-a', [], [], undefined)).toBeUndefined();
  });

  it('wants nothing when an Active assignment of an ordinary offering sells the server to the project', () => {
    const standard = offering({ name: 'standard', reservedOnly: undefined });
    expect(reservationFix(reserved, 'proj-a', [standard], [assignment()], PROFILES)).toBeUndefined();
    // Suspended, or for another project, does not serve it.
    expect(reservationFix(reserved, 'proj-a', [standard], [assignment({ state: 'Suspended' })], PROFILES)).toMatchObject({ kind: 'create' });
    expect(reservationFix(reserved, 'proj-a', [standard], [assignment({ audience: { kind: 'project', project: 'proj-b' } })], PROFILES)).toMatchObject({ kind: 'create' });
  });

  it('wants nothing when a reserved-only offering with a fitting profile covers it, else the step that would', () => {
    expect(reservationFix(reserved, 'proj-a', [offering()], [], PROFILES)).toBeUndefined();
    expect(reservationFix(reserved, 'proj-a', [offering({ allowedProfiles: ['large-64c-512g'] })], [], PROFILES)).toMatchObject({ kind: 'add-profiles' });
    expect(reservationFix(reserved, 'proj-a', [], [], [PROFILES[1]])).toMatchObject({ kind: 'blocked', profiles: true });
  });
});

describe('ensureReservedOffering', () => {
  const fetcher = vi.fn<typeof fetch>();
  beforeEach(() => {
    fetcher.mockReset();
    vi.stubGlobal('fetch', fetcher);
  });
  afterEach(() => vi.unstubAllGlobals());

  const create = reservedOfferingStep(server(), [], PROFILES);

  it('creates the offering', async () => {
    fetcher.mockResolvedValue(Response.json({ data: {} }));
    expect(await ensureReservedOffering(create, server())).toEqual({ name: 'pool-a-reserved', created: true });
    const [url, init] = fetcher.mock.calls[0];
    expect(String(url)).toMatch(/\/machineofferings$/);
    expect(init?.method).toBe('POST');
  });

  it('counts "already exists" as created when that offering is reserved-only and selects the server', async () => {
    fetcher.mockImplementation(async (_input, init) =>
      init?.method === 'POST'
        ? Response.json({ error: 'already exists' }, { status: 409 })
        : Response.json({ data: { metadata: { name: 'pool-a-reserved' }, spec: { profilePolicy: { allowedProfiles: [] }, capacity: { machineCapacities: { namespace: 'ns', selector: { matchLabels: { [POOL_LABEL]: 'pool-a' } } }, reservedOnly: true } } } })
    );
    expect(await ensureReservedOffering(create, server())).toEqual({ name: 'pool-a-reserved', created: true });
  });

  it('refuses an offering of that name that is not reserved-only for the server', async () => {
    fetcher.mockImplementation(async (_input, init) =>
      init?.method === 'POST'
        ? Response.json({ error: 'already exists' }, { status: 409 })
        : Response.json({ data: { metadata: { name: 'pool-a-reserved' }, spec: { profilePolicy: { allowedProfiles: [] }, capacity: { machineCapacities: { namespace: 'ns', selector: { matchLabels: { [POOL_LABEL]: 'pool-a' } } } } } } })
    );
    await expect(ensureReservedOffering(create, server())).rejects.toMatchObject({ status: 409, message: 'An offering named pool-a-reserved already exists and does not sell this server to reserved projects only.' });
  });

  it('passes any other failure through', async () => {
    fetcher.mockResolvedValue(Response.json({ error: 'forbidden' }, { status: 403 }));
    await expect(ensureReservedOffering(create, server())).rejects.toBeInstanceOf(ApiError);
  });

  it('adds profiles by a guarded merge patch, and writes nothing when ready', async () => {
    fetcher.mockResolvedValue(Response.json({ data: {} }));
    const lacking = offering({ allowedProfiles: ['large-64c-512g'] });
    expect(await ensureReservedOffering({ kind: 'add-profiles', offering: lacking, profiles: ['gp-24c-128g'] }, server())).toEqual({ name: 'pool-a-reserved', added: ['gp-24c-128g'] });
    const [url, init] = fetcher.mock.calls[0];
    expect(String(url)).toMatch(/\/machineofferings\/pool-a-reserved$/);
    expect(init?.method).toBe('PATCH');
    fetcher.mockClear();
    expect(await ensureReservedOffering({ kind: 'ready', offering: offering() }, server())).toEqual({ name: 'pool-a-reserved' });
    expect(fetcher).not.toHaveBeenCalled();
  });
});
