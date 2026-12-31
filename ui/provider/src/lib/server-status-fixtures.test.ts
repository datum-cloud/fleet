// The preview's server summaries come from Fleet's own projector, not from
// UI code: this test writes the preview's records (fixtures.ts,
// inventory-fixtures.ts, machine-fixtures.ts, and the boot disk custody
// records below) to
// server-status-fixtures/inputs.json, and internal/serverstatus's
// TestUIFixtures derives server-status-fixtures/summaries.json from it with
// the projector. Both files are checked in; each side fails when its file is
// out of date. After changing a fixture, run:
//   UPDATE_SERVER_STATUS_FIXTURES=1 pnpm vitest run src/lib/server-status-fixtures.test.ts
//   go test ./internal/serverstatus -run TestUIFixtures -update

import { readFileSync, writeFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { afterAll, beforeAll, describe, expect, it, vi } from 'vitest';
import type { Device } from '../../../shared/fleet-api';
import type { RawMachineCapacity } from '../types';
import { FIXTURE_NOW } from './server-status-fixtures';
import inputs from './server-status-fixtures/inputs.json';
import summaries from './server-status-fixtures/summaries.json';

// jsdom gives import.meta.url no file scheme; the test file's own path has one.
const INPUTS = join(dirname(fileURLToPath(new URL(import.meta.url, 'file:///'))), 'server-status-fixtures', 'inputs.json');

// A sale record in the preview whose Device the preview inventory does not
// hold (the fleet-provider pool) stands for a server synthetic staging does
// record. Its Device is written here, for the projector only: identified,
// Active, with an approved BMC key read just now, so the summary says what
// the sale record's own conditions say. A record whose Healthy condition says
// discovery is not current gets a read three days old, which is why.
function deviceFor(capacity: RawMachineCapacity, now: string): Device {
  const name = capacity.spec.deviceRef!.name;
  const endpoint = `https://${name}.bmc.example.invalid`;
  const stale = capacity.status?.conditions?.some((c) => c.type === 'Healthy' && c.reason === 'DiscoveryNotCurrent');
  const read = stale ? new Date(Date.parse(now) - 3 * 86_400_000).toISOString().replace(/\.\d{3}Z$/, 'Z') : now;
  const condition = (type: string, reason: string) => ({ type, status: 'True' as const, reason, message: '', lastTransitionTime: read, observedGeneration: 1 });
  return {
    apiVersion: 'fleet.datumapis.com/v1alpha1',
    kind: 'Device',
    metadata: { name, namespace: capacity.metadata.namespace, generation: 1 },
    spec: { lifecycle: 'Active', function: 'server', identity: { serial: `${name}-serial`, systemUUID: `${name}-uuid` }, bmc: { endpoint } },
    status: {
      observedGeneration: 1,
      discovery: { lastAttemptAt: read, tls: { observedAt: read, endpoint, publicKeySHA256: '0'.repeat(64) }, inventory: { observedAt: read, endpoint } },
      conditions: [condition('Reachable', 'ServiceRootRead'), condition('Authenticated', 'CredentialAccepted'), condition('Discovered', 'InventoryRead'), condition('IdentityMatched', 'Matched')],
    },
  } as unknown as Device;
}

// The preview's custody records of a few servers' boot disks, so the
// summaries show each state: an installed image on the server in use, a
// proven wipe on a free one, an install that did not complete, and an
// adopted server's existing system. Every other server has no record and
// reads Not recorded. Each custody's holder is the one the records already
// imply, so the record changes no stage or health.
function bootDiskCustodies(now: string) {
  const at = (hours: number) => new Date(Date.parse(now) - hours * 3_600_000).toISOString().replace(/\.\d{3}Z$/, 'Z');
  const custody = (namespace: string, name: string, uid: string | undefined, holder: object, operatingSystem: object) => ({
    apiVersion: 'fleet.datumapis.com/v1alpha1',
    kind: 'DeviceCustody',
    metadata: { name, namespace, ...(uid && { labels: { 'fleet.datumapis.com/device-uid': uid } }) },
    spec: { deviceRef: { name }, holder, fence: 3, operatingSystem },
  });
  return [
    custody('default', 'example-srv-a01-01', 'synthetic-example-srv-a01-01', { type: 'Allocation', allocationRef: { name: 'allocation-web-01' } }, {
      state: 'Installed',
      image: { name: 'debian-12-20261215', displayName: 'Debian 12', buildDate: '2026-12-15' },
      installedAt: at(3),
      operation: { kind: 'DeviceInstallation', name: 'example-install-a01-01', fence: 2 },
      since: at(3),
      driveSerials: ['synth-a01-01-d1', 'synth-a01-01-d2'],
    }),
    custody('default', 'example-srv-a02-03', 'synthetic-example-srv-a02-03', { type: 'None' }, {
      state: 'NotInstalled',
      operation: { kind: 'DeviceWipe', name: 'example-wipe-a02-03', fence: 2 },
      since: at(26),
      driveSerials: ['synth-a02-03-d1'],
    }),
    custody('default', 'example-srv-a01-02', 'synthetic-example-srv-a01-02', { type: 'None' }, {
      state: 'Unknown',
      reason: 'InstallNotCompleted',
      operation: { kind: 'DeviceInstallation', name: 'example-install-a01-02', fence: 2 },
      since: at(5),
    }),
    custody('fleet-provider', 'synthetic-device-central-02', undefined, { type: 'Allocation', allocationRef: { name: 'allocation-app-01' } }, {
      state: 'ExistingSystem',
      since: at(48),
      drivesUnread: true,
      adoption: { allocation: 'allocation-app-01' },
    }),
  ];
}

async function exportInputs() {
  // inventory-fixtures.ts dates its discovery from the time it loads.
  vi.resetModules();
  const [{ FIXTURE_CAPACITIES, FIXTURE_INVENTORY_CAPACITIES }, { inventoryFixture }, { FIXTURE_ALLOCATIONS }] = await Promise.all([import('./fixtures'), import('./inventory-fixtures'), import('./machine-fixtures')]);
  const capacities = [...FIXTURE_CAPACITIES, ...FIXTURE_INVENTORY_CAPACITIES];
  const devices = [...inventoryFixture.devices];
  for (const capacity of capacities) {
    const exists = devices.some((d) => d.metadata.name === capacity.spec.deviceRef?.name && d.metadata.namespace === capacity.metadata.namespace);
    // A planned capacity has no Device: no server to summarise.
    if (capacity.spec.deviceRef && !exists) devices.push(deviceFor(capacity, FIXTURE_NOW));
  }
  const namespaces = [...new Set(capacities.map((c) => c.metadata.namespace!))].sort();
  return {
    now: FIXTURE_NOW,
    namespaces: namespaces.map((namespace) => ({
      namespace,
      devices: devices.filter((d) => d.metadata.namespace === namespace),
      // The hardware models say which Devices are servers (IsServer).
      deviceTypes: inventoryFixture.physical.filter((p) => p.kind === 'DeviceType' && p.metadata.namespace === namespace),
      capacities: capacities.filter((c) => c.metadata.namespace === namespace),
      // An allocation lives with the sale record it names.
      allocations: FIXTURE_ALLOCATIONS.filter((a) => a.spec.machineCapacityRef.namespace === namespace).map((a) => ({ ...a, metadata: { ...a.metadata, namespace } })),
      custodies: bootDiskCustodies(FIXTURE_NOW).filter((c) => c.metadata.namespace === namespace),
    })),
  };
}

describe('server status fixtures', () => {
  beforeAll(() => { vi.useFakeTimers({ now: Date.parse(FIXTURE_NOW), toFake: ['Date'] }); });
  afterAll(() => { vi.useRealTimers(); });

  it('hands the projector the preview records as they are', async () => {
    const current = JSON.parse(JSON.stringify(await exportInputs()));
    if (process.env.UPDATE_SERVER_STATUS_FIXTURES) writeFileSync(INPUTS, `${JSON.stringify(current, null, 1)}\n`);
    else expect(current, 'run with UPDATE_SERVER_STATUS_FIXTURES=1, then the Go test with -update').toEqual(JSON.parse(readFileSync(INPUTS, 'utf8')));
  });

  it('has a summary for every sale record in the preview', () => {
    const named = new Set(summaries.items.map((s) => `${s.metadata.namespace}/${s.status.machineCapacityRef?.name ?? ''}`));
    const records = inputs.namespaces.flatMap((ns) => ns.capacities.filter((c) => c.spec.deviceRef).map((c) => `${ns.namespace}/${c.metadata.name}`));
    expect(records.filter((r) => !named.has(r))).toEqual([]);
  });
});
