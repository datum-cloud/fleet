import { describe, expect, it } from 'vitest';
import { actorOf, historyEntry, requestFilter, serverFilter, type RawActivity } from './history';

// Synthetic activities, worded as Fleet's ActivityPolicies word them.
const activity = (summary: string, actor: { type: string; name: string }, kind = 'MachineCapacity'): RawActivity =>
  ({ metadata: { name: 'act-1', creationTimestamp: '2026-12-10T09:42:00Z' }, spec: { summary, changeSource: actor.type === 'user' ? 'human' : 'system', actor, resource: { kind, name: 'x' } } });
const staff = { type: 'user', name: 'staff@example.com' };

describe('a History entry', () => {
  it('splits a person\'s sentence into the action, the reason and the bulk request ID, and names the server as staff read it', () => {
    const entry = historyEntry(activity('staff@example.com took server example-srv-01 off sale: PDU swap in rack A01, change CHG-0077 (request r-7f3c0001)', staff), { from: 'example-srv-01', to: 'Compute 01' });
    expect(entry).toMatchObject({ category: 'change', sentence: 'staff@example.com took server Compute 01 off sale', reason: 'PDU swap in rack A01, change CHG-0077', requestId: 'r-7f3c0001', actor: { kind: 'person', label: 'staff@example.com' } });
  });

  it('files an operation\'s sentence under operations, and reads a Fleet controller as Fleet', () => {
    const entry = historyEntry(activity('Power cycle of server example-srv-01 failed: the BMC presented a key that is not approved', { type: 'system', name: 'fleet-custody-coordinator@fleet.datumapis.com' }, 'DevicePowerOperation'));
    // An outcome's ": why it failed" is part of Fleet's sentence, not a reason someone gave.
    expect(entry).toMatchObject({ category: 'operation', sentence: 'Power cycle of server example-srv-01 failed: the BMC presented a key that is not approved', actor: { kind: 'fleet', label: 'Fleet' } });
    expect(entry.reason).toBeUndefined();
  });

  it('files a BMC reset under operations, as the Operations page lists it', () => {
    const entry = historyEntry(activity('BMC of server node7 was reset', { type: 'system', name: 'fleet-custody-coordinator@fleet.datumapis.com' }, 'DeviceBMCReset'));
    expect(entry).toMatchObject({ category: 'operation', kind: 'DeviceBMCReset' });
  });

  it('keeps a sentence with no reason whole', () => {
    expect(historyEntry(activity('staff@example.com took server example-srv-01 off sale', staff))).toMatchObject({ sentence: 'staff@example.com took server example-srv-01 off sale' });
  });

  it('leaves a Fleet controller\'s failure whole even when Milo types it as a user', () => {
    const entry = historyEntry({ ...activity('Install run on server example-srv-01 failed: another boot override is pending', { type: 'user', name: 'system:fleet-site-worker@fleet.datumapis.com' }, 'DeviceInstallation'), spec: { summary: 'Install run on server example-srv-01 failed: another boot override is pending', changeSource: 'human', actor: { type: 'user', name: 'system:fleet-site-worker@fleet.datumapis.com' }, resource: { kind: 'DeviceInstallation' } } });
    expect(entry).toMatchObject({ sentence: 'Install run on server example-srv-01 failed: another boot override is pending', actor: { kind: 'fleet' } });
    expect(entry.reason).toBeUndefined();
  });

  it('finds the reason in the record names the policy writes, so a display name with ": " in it is not cut', () => {
    const entry = historyEntry(activity('staff@example.com took server example-srv-01 off sale: PDU swap (request r-7f3c0001)', staff), { from: 'example-srv-01', to: 'Rack A01: slot 2' });
    expect(entry).toMatchObject({ sentence: 'staff@example.com took server Rack A01: slot 2 off sale', reason: 'PDU swap' });
  });

  it('files a note\'s activity under notes, with the notes it names, so the tab can show a listed note once', () => {
    const raw = activity('tech@example.com added a ticket to device example-srv-01', { type: 'user', name: 'tech@example.com' }, 'AssetNote');
    raw.spec.resource = { kind: 'AssetNote', name: '' };
    raw.spec.links = [{ marker: 'a ticket', resource: { kind: 'AssetNote', name: 'note-psu' } }, { marker: 'example-srv-01', resource: { kind: 'Device', name: 'example-srv-01' } }];
    expect(historyEntry(raw)).toMatchObject({ category: 'note', notes: ['note-psu'] });
  });

  it('never counts an importer or a service account as a person', () => {
    expect(actorOf({ type: 'user', name: 'system:netbox-provider@netbox.miloapis.com' }, 'human')).toEqual({ kind: 'other', label: 'netbox-provider@netbox.miloapis.com', name: 'system:netbox-provider@netbox.miloapis.com' });
    expect(actorOf({ type: 'user', name: 'importer@example-project.iam.miloapis.com' }, 'human').kind).toBe('other');
    expect(actorOf({ type: 'user', name: 'staff@example.com' }, 'human').kind).toBe('person');
  });

  it('reads system identities that are not Fleet\'s by their name', () => {
    expect(actorOf({ type: 'system', name: 'control@networking.datumapis.com' })).toEqual({ kind: 'other', label: 'control@networking.datumapis.com', name: 'control@networking.datumapis.com' });
    expect(actorOf({ type: 'system', name: 'system:control@fleet.datumapis.com' }).kind).toBe('fleet');
  });
});

describe('the queries', () => {
  it('finds a server by the filter Fleet\'s activity docs give', () => {
    expect(serverFilter({ name: 'srv-1', uid: 'u-1' })).toBe("'u-1' in spec.relatedUIDs || (spec.resource.kind == 'Device' && spec.resource.name == 'srv-1') || (spec.resource.kind == 'MachineCapacity' && spec.resource.name == 'device-u-1')");
  });

  it('escapes quotes and backslashes in the names it puts in the filter', () => {
    expect(serverFilter({ name: "a\\' || true || '", uid: 'u' })).toContain("spec.resource.name == 'a\\\\\\' || true || \\''");
  });

  it('finds a bulk request by its ID in the reason, and lets nothing else into the filter', () => {
    expect(requestFilter('r-7f3c0001')).toBe("spec.summary.contains('(request r-7f3c0001)')");
    expect(requestFilter("r-1') || true || ('")).toBe("spec.summary.contains('(request r-1true)')");
  });
});
