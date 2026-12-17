import {
  machineStatus,
  elapsedMs,
  formatElapsed,
  machineSteps,
  powerRequest,
  isSettling,
  machinePhase,
  reasonText,
  toCatalog,
  toCatalogOffering,
  toMachineDetail,
  toMachine,
  type RawMachine,
  type RawMachineProfile,
} from './types';
import { FIXTURE_MACHINES, FIXTURE_CLASSES, FIXTURE_PROFILES } from './lib/fixtures';
import { describe, expect, it } from 'vitest';

describe('machinePhase', () => {
  it('treats absent conditions as Pending', () => {
    expect(machinePhase([]).phase).toBe('Pending');
  });

  it('reports Pending with the Bound reason while unbound', () => {
    expect(
      machinePhase([
        { type: 'Accepted', status: 'True' },
        { type: 'Bound', status: 'False', reason: 'InsufficientCapacity' },
      ])
    ).toEqual({ phase: 'Pending', reason: 'InsufficientCapacity' });
  });

  it('reports Bound until Ready is True', () => {
    expect(
      machinePhase([
        { type: 'Bound', status: 'True' },
        { type: 'Ready', status: 'Unknown', reason: 'DependenciesPending' },
      ])
    ).toEqual({ phase: 'Bound', reason: 'DependenciesPending' });
  });

  it('reports Rejected when Accepted is False', () => {
    expect(
      machinePhase([{ type: 'Accepted', status: 'False', reason: 'AuthorizationUnavailable' }])
    ).toEqual({ phase: 'Rejected', reason: 'AuthorizationUnavailable' });
  });

  it('lets a pending deletion win over Ready', () => {
    expect(machinePhase([{ type: 'Ready', status: 'True' }], true).phase).toBe('Releasing');
  });
});

describe('toMachine', () => {
  it('maps the fixtures to Ready, Pending, Releasing and Bound', () => {
    expect(FIXTURE_MACHINES.map(toMachine).map((c) => c.phase)).toEqual([
      'Ready',
      'Pending',
      'Releasing',
      'Bound',
      'Bound',
    ]);
  });

  it('gives every fixture a creation time', () => {
    expect(FIXTURE_MACHINES.map(toMachine).every((m) => !!m.createdAt)).toBe(true);
  });

  it('lists every interface address in order', () => {
    expect(toMachine(FIXTURE_MACHINES[3]).addresses).toEqual(['192.0.2.10', '2001:db8::10']);
    expect(toMachine(FIXTURE_MACHINES[0]).addresses).toEqual([]);
  });

  it('leaves power intent and an unresolved request absent', () => {
    const spec = FIXTURE_MACHINES[1].spec;
    const { requestedHardware: __, ...status } = FIXTURE_MACHINES[1].status ?? {};
    const machine = toMachine({ ...FIXTURE_MACHINES[1], spec, status });
    expect(machine.powerIntent).toBeUndefined();
    expect(machine.powerObserved).toBeUndefined();
    expect(machine.cpu).toBeUndefined();
    expect(machine.memory).toBeUndefined();
  });

  it('summarizes requested CPU and memory, including before allocation', () => {
    for (const raw of FIXTURE_MACHINES.slice(0, 2)) {
      const machine = toMachine(raw);
      expect(machine.cpu).toBe('24 cores · amd64');
      expect(machine.memory).toBe('128Gi');
    }
  });

  it('does not take requested values from allocated hardware', () => {
    const { requestedHardware: _, ...status } = FIXTURE_MACHINES[0].status ?? {};
    const machine = toMachine({ ...FIXTURE_MACHINES[0], status });
    expect(machine.cpu).toBeUndefined();
    expect(machine.memory).toBeUndefined();
  });
});

describe('toCatalogOffering', () => {
  const profile: RawMachineProfile = {
    metadata: { name: 'general-purpose-24c-128g' },
    spec: { cpu: { architecture: 'amd64', cores: 24 }, memory: { capacity: '128Gi' } },
  };

  it('reads a published class from its resolved status', () => {
    const [offering] = toCatalog(FIXTURE_CLASSES.slice(0, 1), FIXTURE_PROFILES);
    expect(offering).toMatchObject({
      className: 'standard-metal',
      available: true,
      powerControl: true,
    });
    expect(offering.profiles.map((p) => [p.name, p.gpus])).toEqual([
      ['general-purpose-24c-128g', undefined],
      ['accelerated-32c-256g', '4 × nvidia'],
    ]);
  });

  it('keeps an unresolved published class pending, ignoring its spec', () => {
    const offering = toCatalogOffering(FIXTURE_CLASSES[1], FIXTURE_PROFILES);
    expect(offering).toMatchObject({ available: false, failed: false });
    expect(offering.profiles).toEqual([]);
  });

  it('ignores anything but the resolved status', () => {
    const offering = toCatalogOffering(
      {
        metadata: { name: 'standard-metal' },
        spec: { profilePolicy: { allowedProfiles: [{ name: profile.metadata.name }] } } as never,
      },
      [profile]
    );
    expect(offering).toMatchObject({ available: false, failed: false, profiles: [] });
  });

  it('marks an allowed profile that is missing from the project', () => {
    const offering = toCatalogOffering(
      { metadata: { name: 'c' }, status: { resolvedClass: { profilePolicy: { allowedProfiles: [{ name: 'gone' }] } } } },
      []
    );
    expect(offering.profiles[0]).toMatchObject({ name: 'gone', published: false });
  });

  it('reports a failed resolution without its message', () => {
    const offering = toCatalogOffering(
      {
        metadata: { name: 'c' },
        spec: { source: { publisherRef: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: 'example-provider' }, machineOfferingRef: { name: 'c' } } },
        status: {
          conditions: [{ type: 'SourceResolved', status: 'False', reason: 'NotFound', message: 'No such class.' }],
        },
      },
      []
    );
    expect(offering).toMatchObject({ available: false, failed: true });
    expect(JSON.stringify(offering)).not.toContain('No such class.');
  });
});

describe('toMachineDetail', () => {
  it('lists allocated hardware and the four lifecycle conditions in order', () => {
    const detail = toMachineDetail(FIXTURE_MACHINES[0]);
    expect(detail.placement).toBe('us-central-1');
    expect(detail.acceptedProfile).toBe('general-purpose-24c-128g');
    expect(detail.hardware).toEqual([
      { label: 'CPU', value: '2 sockets / 24 cores / 48 threads · amd64' },
      { label: 'Memory', value: '128Gi' },
    ]);
    expect(detail.conditions.map((c) => [c.type, c.status])).toEqual([
      ['Accepted', 'True'],
      ['Bound', 'True'],
      ['NetworkReady', 'True'],
      ['Ready', 'True'],
    ]);
  });

  it('fills absent conditions as Unknown and leaves hardware absent before binding', () => {
    const detail = toMachineDetail({ ...FIXTURE_MACHINES[1], status: undefined });
    expect(detail.hardware).toBeUndefined();
    expect(detail.conditions.every((c) => c.status === 'Unknown')).toBe(true);
  });

  it('drops conditions beyond the known four', () => {
    const detail = toMachineDetail({
      ...FIXTURE_MACHINES[1],
      status: { conditions: [{ type: 'PowerReady', status: 'False', reason: 'Waiting' }] },
    });
    expect(detail.conditions.map((c) => c.type)).toEqual(['Accepted', 'Bound', 'NetworkReady', 'Ready']);
  });

  it('drops every condition message', () => {
    const detail = toMachineDetail(FIXTURE_MACHINES[1]);
    expect(detail.conditions.every((c) => !('message' in c))).toBe(true);
    expect(JSON.stringify(detail)).not.toContain('another consumer');
  });

  it('summarizes network interfaces', () => {
    const detail = toMachineDetail({
      ...FIXTURE_MACHINES[0],
      status: {
        network: {
          interfaces: [
            {
              name: 'primary',
              network: { apiGroup: 'networking.datumapis.com', kind: 'Network', namespace: 'default', name: 'production' },
              addresses: [{ address: '2001:db8::10', family: 'IPv6', primary: true }],
              conditions: [{ type: 'Ready', status: 'True' }],
            },
          ],
        },
      },
    });
    expect(detail.interfaces).toEqual([
      { name: 'primary', network: 'production', addresses: ['2001:db8::10'], ready: 'True' },
    ]);
  });
});

describe('isSettling', () => {
  it('keeps moving words settling, and settles Ready, allocation-only, taken back and rejected', () => {
    expect(['pending', 'waiting', 'preparing', 'releasing', 'release-unproven'].every((w) => isSettling(w as never))).toBe(true);
    expect(['ready', 'allocated', 'reclaimed', 'rejected'].some((w) => isSettling(w as never))).toBe(false);
  });
});

describe('machineStatus', () => {
  it('names a pending machine that Fleet accepted as waiting for capacity', () => {
    expect(machineStatus(toMachine(FIXTURE_MACHINES[1]))).toEqual({ tone: 'warning', label: 'Waiting for capacity' });
    expect(machineStatus({ word: 'pending' })).toEqual({ tone: 'muted', label: 'Pending' });
    expect(machineStatus(toMachine(FIXTURE_MACHINES[0]))).toEqual({ tone: 'ok', label: 'Ready' });
  });
});

describe('machineSteps', () => {
  it('marks the first condition that is not True as current and the rest as upcoming', () => {
    const steps = machineSteps(toMachineDetail(FIXTURE_MACHINES[1]));
    expect(steps.map((s) => s.state)).toEqual(['done', 'current', 'upcoming', 'upcoming']);
    expect(steps.map((s) => s.label)).toEqual(['Accepted', 'Server assigned', 'Network', 'Ready']);
    expect(steps[1].detail).toBe('Waiting for capacity');
    expect(steps[2].detail).toBeUndefined();
  });

  it('shows customer words for known reasons on done steps', () => {
    // Accepted's reason word repeats its label, so it shows no second line.
    expect(machineSteps(toMachineDetail(FIXTURE_MACHINES[0])).map((s) => s.detail)).toEqual([
      undefined,
      'Dedicated to you',
      'No network requested',
      'Handed over',
    ]);
  });

  it('shows a rejected request as a failed first step', () => {
    const steps = machineSteps({ conditions: [{ type: 'Accepted', status: 'False', reason: 'ProfileNotAllowed' }] });
    expect(steps[0]).toMatchObject({ state: 'failed', detail: 'Hardware profile not offered' });
  });

  it('gives an unmapped reason a generic word and keeps the reason for the tooltip', () => {
    const steps = machineSteps({
      conditions: [
        { type: 'Accepted', status: 'True', reason: 'SomeNewReason' },
        { type: 'Bound', status: 'False', reason: 'AnotherNewReason' },
      ],
    });
    expect(steps[0]).toMatchObject({ detail: 'Done', detailTooltip: 'SomeNewReason' });
    expect(steps[1]).toMatchObject({ detail: 'In progress', detailTooltip: 'AnotherNewReason' });
  });

  it('treats a missing condition as still to come, not unknown', () => {
    expect(machineSteps({ conditions: [] }).map((s) => s.state)).toEqual(['current', 'upcoming', 'upcoming', 'upcoming']);
  });

  it('adds Installing OS before Ready for a machine that installs an OS', () => {
    const bound = [
      { type: 'Accepted', status: 'True' as const },
      { type: 'Bound', status: 'True' as const, reason: 'ExclusiveBinding' },
      { type: 'NetworkReady', status: 'True' as const, reason: 'NoAttachmentsRequired' },
    ];
    const installing = machineSteps({
      installation: 'ubuntu-24-04',
      conditions: [...bound, { type: 'Ready', status: 'Unknown', reason: 'Installing', lastTransitionTime: '2026-12-08T09:14:00Z' }],
    });
    expect(installing.map((s) => s.label)).toEqual(['Accepted', 'Server assigned', 'Network', 'Installing OS', 'Ready']);
    expect(installing.map((s) => s.state)).toEqual(['done', 'done', 'done', 'current', 'upcoming']);
    // The reason word repeats the label, so the step shows no second line.
    expect(installing[3]).toMatchObject({ detail: undefined, at: '2026-12-08T09:14:00Z' });

    const ready = machineSteps({ installation: 'ubuntu-24-04', conditions: [...bound, { type: 'Ready', status: 'True', reason: 'SyntheticHandoffReady' }] });
    expect(ready.map((s) => s.state)).toEqual(['done', 'done', 'done', 'done', 'done']);
  });

  it('shows the Installing OS step from the Ready reason alone', () => {
    const steps = machineSteps({ conditions: [{ type: 'Ready', status: 'Unknown', reason: 'Installing' }] });
    expect(steps.map((s) => s.type)).toContain('Installed');
  });

  it('leaves the install step out for an allocation-only machine', () => {
    const steps = machineSteps(toMachineDetail(FIXTURE_MACHINES[0]));
    expect(steps.map((s) => s.type)).not.toContain('Installed');
  });
});

describe('elapsedMs and formatElapsed', () => {
  const created = '2026-12-08T09:00:00Z';
  const now = Date.parse('2026-12-08T09:09:30Z');

  it('counts to now while the machine is on its way, and shows nothing once Ready', () => {
    expect(elapsedMs({ createdAt: created, conditions: [] }, now)).toBe(570_000);
    const ready = [{ type: 'Ready', status: 'True' as const, lastTransitionTime: '2026-12-08T09:04:00Z' }];
    expect(elapsedMs({ createdAt: created, conditions: ready }, now)).toBeUndefined();
    expect(elapsedMs({ conditions: [] }, now)).toBeUndefined();
    expect(elapsedMs({ createdAt: created, conditions: [{ type: 'Ready', status: 'True' }] }, now)).toBeUndefined();
  });

  it('formats seconds, minutes, hours and days', () => {
    expect(formatElapsed(45_000)).toBe('45 s');
    expect(formatElapsed(570_000)).toBe('9 min');
    expect(formatElapsed(2 * 3_600_000)).toBe('2 h');
    expect(formatElapsed(2 * 3_600_000 + 5 * 60_000)).toBe('2 h 5 min');
    expect(formatElapsed(3 * 86_400_000 + 4 * 3_600_000)).toBe('3 d 4 h');
  });
});

describe('reasonText', () => {
  it('maps a known reason to its word with no tooltip', () => {
    expect(reasonText('InsufficientCapacity', 'In progress')).toEqual({ word: 'Waiting for capacity' });
  });

  it('keeps an unmapped token reason for the tooltip only', () => {
    expect(reasonText('BrandNewReason', 'Done')).toEqual({ word: 'Done', tooltip: 'BrandNewReason' });
  });

  it('never passes on a reason that reads like message text', () => {
    for (const reason of ['Allocated to another consumer.', 'tenant-b holds it', 'Busy: srv1']) {
      expect(reasonText(reason, 'In progress')).toEqual({ word: 'In progress', tooltip: undefined });
    }
  });

  it('falls back with no tooltip when there is no reason', () => {
    expect(reasonText(undefined, 'In progress')).toEqual({ word: 'In progress', tooltip: undefined });
  });
});

describe('powerRequest', () => {
  it('reads an unreported request as pending, Unknown as unknown, and only a reported failure as failed', () => {
    expect(powerRequest({ powerIntent: 'On', powerObserved: 'Off' })).toBe('pending');
    expect(powerRequest({ powerIntent: 'Off', powerObserved: 'On' })).toBe('pending');
    expect(powerRequest({ powerIntent: 'On', powerObserved: 'Unknown' })).toBe('unknown');
    expect(powerRequest({ powerObserved: 'Unknown' })).toBe('unknown');
    expect(powerRequest({ powerIntent: 'On', powerObserved: 'Off', powerFailed: true })).toBe('failed');
    expect(powerRequest({ powerIntent: 'On', powerObserved: 'On' })).toBeUndefined();
    expect(powerRequest({ powerObserved: 'Off' })).toBeUndefined();
    expect(powerRequest({ powerIntent: 'On' })).toBeUndefined();
  });

  it('never reads a failure from the wire: the Machine carries no failure signal yet', () => {
    expect(toMachine(FIXTURE_MACHINES[3]).powerFailed).toBeUndefined();
  });
});

describe('a Machine awaiting delivery', () => {
  const raw = {
    metadata: { name: 'gpu-01', namespace: 'default', creationTimestamp: '2026-12-01T00:00:00Z' },
    spec: { machineClassRef: { name: 'example-reserved' }, machineProfileRef: { name: 'example-gpu' }, locationRef: { name: 'example-location' } },
    status: {
      conditions: [
        { type: 'Accepted', status: 'True' as const, reason: 'SyntheticFixtureAccepted' },
        { type: 'Bound', status: 'False' as const, reason: 'AwaitingDelivery', message: 'the reserved server for this project is planned; expected 2027-03-01' },
      ],
    },
  };

  it('reads Awaiting delivery: never ready, never an error, and never a date', () => {
    const machine = toMachine(raw);
    expect(machine.word).toBe('awaiting-delivery');
    expect(machineStatus(machine)).toEqual({ tone: 'muted', label: 'Awaiting delivery' });
    expect(isSettling(machine.word)).toBe(false);
    expect(machine.phase).toBe('Pending');
    // The reason's customer word only; the condition message, which could carry a date, is never shown.
    expect(reasonText(machine.phaseReason, 'Pending')).toEqual({ word: 'Awaiting delivery' });
    expect(JSON.stringify(machineStatus(machine))).not.toContain('2027');
  });
});

describe('a Machine whose status is partly written', () => {
  const full = FIXTURE_MACHINES[3];
  // The wire type promises more than an open CRD field or a half-written status holds.
  const withStatus = (status: object | undefined) => ({ ...full, status }) as RawMachine;
  const read = (status: object | undefined) => toMachineDetail(withStatus(status));

  it('reads Pending with no status at all, and with an empty one', () => {
    for (const status of [undefined, {}]) {
      const machine = read(status);
      expect(machine).toMatchObject({ name: 'web-1', word: 'pending', addresses: [], interfaces: [] });
      expect(machine.conditions.every((c) => c.status === 'Unknown')).toBe(true);
    }
  });

  it('reads Pending with no conditions', () => {
    expect(read({ ...full.status, conditions: undefined }).word).toBe('pending');
  });

  it('shows only the requested hardware that is there', () => {
    const requested = (requestedHardware: object) => read({ ...full.status, requestedHardware });
    expect(requested({})).toMatchObject({ cpu: undefined, memory: undefined });
    expect(requested({ memory: { capacity: '128Gi' } })).toMatchObject({ cpu: undefined, memory: '128Gi' });
    expect(requested({ cpu: { cores: 24 } })).toMatchObject({ cpu: '24 cores', memory: undefined });
    expect(requested({ cpu: { architecture: 'amd64', cores: 24 } }).cpu).toBe('24 cores · amd64');
  });

  it('has no hardware until a part is reported, but knows it has a server', () => {
    for (const allocatedHardware of [{}, { hardware: {} }, { hardware: { memory: {} } }]) {
      expect(read({ ...full.status, allocatedHardware })).toMatchObject({ assigned: true, hardware: undefined });
    }
    expect(read({ ...full.status, allocatedHardware: undefined })).toMatchObject({ assigned: false, hardware: undefined });
  });

  it('leaves out null CPU counts and the names of unnamed parts', () => {
    const hardware = {
      cpu: { sockets: null, cores: 24, threads: null },
      gpus: [{ model: 'example' }],
      disks: [{ capacity: '1Ti' }, { name: 'data' }],
      interfaces: [{ speed: '25G' }],
    };
    expect(read({ ...full.status, allocatedHardware: { hardware } }).hardware).toEqual([
      { label: 'CPU', value: '24 cores' },
      { label: 'GPU', value: 'example' },
      { label: 'Disk', value: '1Ti' },
      { label: 'Disk data', value: '—' },
      { label: 'NIC', value: '25G' },
    ]);
  });

  it('has no placement until it names a location', () => {
    expect(read({ ...full.status, placement: {} }).placement).toBeUndefined();
  });

  it('has no observed power until its state is there', () => {
    expect(read({ ...full.status, power: {} }).powerObserved).toBeUndefined();
    expect(read({ ...full.status, power: undefined }).powerObserved).toBeUndefined();
  });

  it('has no interfaces when the network has none', () => {
    expect(read({ ...full.status, network: {} }).interfaces).toEqual([]);
    expect(read({ ...full.status, network: undefined }).addresses).toEqual([]);
  });

  it('keeps an interface that has no network, addresses or conditions yet', () => {
    const machine = read({ ...full.status, network: { interfaces: [{ name: 'primary' }, { name: 'storage', addresses: [{ family: 'IPv4' }] }] } });
    expect(machine.interfaces).toEqual([
      { name: 'primary', network: undefined, addresses: [], ready: undefined },
      { name: 'storage', network: undefined, addresses: [], ready: undefined },
    ]);
    expect(machine.addresses).toEqual([]);
  });

  it('reads the same with a condition the portal does not know', () => {
    const extra = { type: 'PowerRequestFulfilled', status: 'False', reason: 'Waiting', message: 'never shown' };
    expect(read({ ...full.status, conditions: [extra, ...(full.status?.conditions ?? [])] })).toEqual(toMachineDetail(full));
    expect(read({ conditions: [extra] }).word).toBe('pending');
  });
});
