import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { LABEL_DEVICE_UID } from '../../../shared/fleet-api';
import { INSTALL_SETTINGS_WORDS as I } from '../../../shared/wording';
import { chooseValue } from '../test/field-select';
import { InstallSettingsDialog } from './install-settings-dialog';
import { CHANGED } from './reserve-capacity-dialog';

const TARGET = { bootInterface: 'eth0', targetDiskSerial: 'SYNTH-D1' };
const drive = (serialNumber: string) => ({ id: serialNumber, serialNumber, model: 'Example NVMe', protocol: 'NVMe', capacityBytes: 960_197_124_096 });
const allocation = (over: object = {}, phase = 'Active') => ({
  metadata: { name: 'alloc', namespace: 'default', labels: {} },
  spec: { machineCapacityRef: { name: 'srv-1-install', namespace: 'default' }, deviceRef: { name: 'srv-1' }, machineRef: { name: 'web-01', namespace: 'default' }, consumerRef: { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: 'project-a' }, ...over },
  status: { phase },
});

const REFUSAL = 'admission webhook "creator.example.test" denied the request: the server is not Active';

interface Api { target?: typeof TARGET; adopted?: boolean; device?: object | null; custody?: object; custodyStatus?: number; allocations?: object[]; patchStatus?: number; planned?: boolean; others?: object[]; devicePatch?: number; error?: string; allocationsStatus?: number }

function stub(api: Api = {}) {
  let version = 7;
  const answer = (data: unknown, status = 200) => Response.json(status < 400 ? { data } : { error: api.error ?? 'Failed' }, { status });
  const fetch = vi.fn(async (url: string, init: RequestInit = {}) => {
    if (url.includes('/machinecapacities/') && init.method === 'PATCH') { version++; return answer({}, api.patchStatus); }
    if (url.includes('/machinecapacities/')) return answer({
      metadata: { name: 'srv-1-install', namespace: 'default', resourceVersion: String(version) },
      spec: { deviceClaimRef: { name: 'srv-1-install' }, ...(!api.planned && { deviceRef: { name: 'srv-1' } }), allocationPolicy: 'Enabled', cleaningPolicyRef: { name: 'p' }, reclaimPolicy: 'Retain', ...(api.target && { httpsInstall: api.target }), ...(api.adopted && { adoption: { hardware: {} } }) },
    });
    if (url.includes('selfsubjectaccessreviews')) return answer({ status: { allowed: true } });
    if (url.includes('/devices/') && init.method === 'PATCH') {
      if (api.devicePatch) return answer({}, api.devicePatch);
      const record = api.device as { metadata: { resourceVersion: string }; spec: { interfaces?: object[] } };
      const [, { value: guard }, { value }] = JSON.parse(String(init.body));
      if (guard !== record.metadata.resourceVersion) return answer({}, 422);
      const saved = { ...record, metadata: { ...record.metadata, resourceVersion: `${guard}1` }, spec: { ...record.spec, interfaces: [...(record.spec.interfaces ?? []), ...[value].flat()] } };
      // Discovery then writes the Device's status, which changes the version again.
      api.device = { ...saved, metadata: { ...saved.metadata, resourceVersion: `${guard}2` } };
      return answer(saved);
    }
    if (/\/devices(\?|$)/.test(url)) return answer({ items: api.others ?? [] });
    if (url.includes('/devices/')) return api.device === null ? answer({}, 403) : answer({
      metadata: { name: 'srv-1', namespace: 'default', uid: 'uid-1' },
      spec: { identity: {}, interfaces: [{ name: 'eth0', macAddress: '00:00:5e:00:53:01' }, { name: 'eth1', macAddress: '00:00:5e:00:53:02' }] },
      status: { discovery: { inventory: { systems: [{ id: 's', storage: { drives: [drive('SYNTH-D1'), drive('SYNTH-D2')] } }] } } },
      ...api.device,
    });
    if (url.includes('/devicecustodies/')) return answer({ metadata: { name: 'srv-1', labels: { [LABEL_DEVICE_UID]: 'uid-1' } }, spec: { deviceRef: { name: 'srv-1' }, holder: { type: 'None' }, fence: 3, lastResult: { kind: 'DeviceWipe', name: 'w', phase: 'Succeeded', fence: 3, finishedAt: '' }, ...api.custody } }, api.custodyStatus);
    if (url.includes('/machineallocations')) return answer({ items: api.allocations ?? [] }, api.allocationsStatus);
    return answer({ items: [] });
  });
  vi.stubGlobal('fetch', fetch);
  return () => fetch.mock.calls.filter(([, init]) => init?.method === 'PATCH').map(([url, init]) => ({ url: String(url), type: new Headers(init!.headers).get('content-type'), body: JSON.parse(String(init!.body)) }));
}

async function show(api: Api = {}) {
  const patches = stub(api);
  const onDone = vi.fn(); const onClose = vi.fn();
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><InstallSettingsDialog server={{ name: 'srv-1-install', namespace: 'default', label: 'srv-1' }} onClose={onClose} onDone={onDone} /></QueryClientProvider>);
  await waitFor(() => expect(save()).not.toHaveTextContent(I.reading));
  return { patches, onDone, onClose };
}
const save = () => screen.getByTestId('fleet-plugin-install-save');
const form = () => screen.getByTestId('fleet-plugin-install-settings');
async function choose(disk = 'SYNTH-D1', port = 'eth0') {
  await chooseValue(within(form()).getByRole('combobox', { name: I.disk }), disk);
  await chooseValue(within(form()).getByRole('combobox', { name: I.port }), port);
}

afterEach(() => { vi.unstubAllGlobals(); });

describe('Install settings', () => {
  it('writes the chosen disk and port to the sale record, under the version read', async () => {
    const { patches, onDone, onClose } = await show();
    expect(screen.getByTestId('fleet-plugin-install-current')).toHaveTextContent(I.notSetUp);
    expect(screen.queryByTestId('fleet-plugin-install-clear')).toBeNull();
    expect(save()).toBeDisabled();
    await choose('SYNTH-D2', 'eth1');
    expect(screen.queryByTestId('fleet-plugin-install-wipe')).toBeNull();
    fireEvent.click(save());
    await waitFor(() => expect(onDone).toHaveBeenCalledWith(I.saved('srv-1')));
    expect(onClose).toHaveBeenCalled();
    expect(patches()).toHaveLength(1);
    expect(patches()[0].url).toContain('/namespaces/default/machinecapacities/srv-1-install');
    expect(patches()[0].body).toEqual({ metadata: { resourceVersion: '7' }, spec: { httpsInstall: { bootInterface: 'eth1', targetDiskSerial: 'SYNTH-D2' } } });
  });

  it('starts from the current values, with nothing to save until one changes', async () => {
    await show({ target: TARGET });
    expect(screen.getByTestId('fleet-plugin-install-current')).toHaveTextContent(I.target('SYNTH-D1', 'eth0'));
    expect(save()).toBeDisabled();
    await chooseValue(within(form()).getByRole('combobox', { name: I.disk }), 'SYNTH-D2');
    expect(save()).toBeEnabled();
  });

  it('clears both after saying what that means', async () => {
    const { patches, onDone } = await show({ target: TARGET });
    fireEvent.click(screen.getByTestId('fleet-plugin-install-clear'));
    expect(screen.getByTestId('fleet-plugin-install-clear-effect')).toHaveTextContent(`${I.clearEffect} ${I.warningUnreserved}`);
    // Nobody had this server, so there is no earlier data to warn about.
    expect(screen.queryByTestId('fleet-plugin-install-clear-unwiped')).toBeNull();
    expect(patches()).toHaveLength(0);
    fireEvent.click(save());
    await waitFor(() => expect(onDone).toHaveBeenCalledWith(I.cleared('srv-1')));
    expect(patches()[0].body).toEqual({ metadata: { resourceVersion: '7' }, spec: { httpsInstall: null } });
  });

  it.each([
    ['a customer had it', { held: { allocation: 'earlier' } }, 200, I.clearUnwiped],
    ['that cannot be read', {}, 403, I.clearUnread],
  ])('warns that a cleared server goes on offer unwiped when %s, and needs a confirm', async (_, custody, custodyStatus, text) => {
    const { patches } = await show({ target: TARGET, custody, custodyStatus });
    fireEvent.click(screen.getByTestId('fleet-plugin-install-clear'));
    expect(screen.getByTestId('fleet-plugin-install-clear-unwiped')).toHaveTextContent(text);
    expect(save()).toBeDisabled();
    fireEvent.click(screen.getByTestId('fleet-plugin-install-clear-confirm'));
    expect(save()).toBeEnabled();
    // Going back drops the confirm.
    fireEvent.click(screen.getByRole('button', { name: I.back }));
    fireEvent.click(screen.getByTestId('fleet-plugin-install-clear'));
    expect(save()).toBeDisabled();
    fireEvent.click(screen.getByTestId('fleet-plugin-install-clear-confirm'));
    fireEvent.click(save());
    await waitFor(() => expect(patches()).toHaveLength(1));
    expect(patches()[0].body.spec).toEqual({ httpsInstall: null });
  });

  it('says what clearing means for an adopted server', async () => {
    await show({ target: TARGET, adopted: true });
    fireEvent.click(screen.getByTestId('fleet-plugin-install-clear'));
    expect(screen.getByTestId('fleet-plugin-install-clear-effect')).toHaveTextContent(I.clearAdopted);
  });

  it('does not say it of an adopted server its machine already holds', async () => {
    await show({ target: TARGET, adopted: true, allocations: [allocation()] });
    fireEvent.click(screen.getByTestId('fleet-plugin-install-clear'));
    expect(screen.getByTestId('fleet-plugin-install-clear-effect')).toHaveTextContent(I.clearEffect);
  });

  it('does not say that a machine being released still uses the server', async () => {
    await show({ target: TARGET, allocations: [allocation({}, 'Releasing')] });
    expect(screen.getByTestId('fleet-plugin-install-in-use')).toHaveTextContent(I.releasing('web-01', 'project-a'));
  });

  it('says a change does not reach the machine on the server', async () => {
    await show({ target: TARGET, allocations: [allocation()] });
    expect(screen.getByTestId('fleet-plugin-install-in-use')).toHaveTextContent(I.inUse('web-01', 'project-a'));
    expect(screen.queryByTestId('fleet-plugin-install-wipe')).toBeNull();
  });

  it('needs a confirm when the machine’s release will not wipe the server', async () => {
    await show({ allocations: [allocation({ allocationOnly: true })] });
    expect(screen.getByTestId('fleet-plugin-install-wipe')).toHaveTextContent(I.wipeAfterRelease);
    await choose();
    expect(save()).toBeDisabled();
    fireEvent.click(screen.getByTestId('fleet-plugin-install-confirm'));
    // It also runs that machine's workload.
    expect(save()).toBeDisabled();
    fireEvent.click(screen.getByTestId('fleet-plugin-install-erase-confirm'));
    expect(save()).toBeEnabled();
  });

  it('needs a confirm on a free server a customer used and nothing wiped', async () => {
    await show({ custody: { held: { allocation: 'earlier' }, lastResult: undefined } });
    expect(screen.getByTestId('fleet-plugin-install-wipe')).toHaveTextContent(I.wipeNow);
    await choose();
    expect(save()).toBeDisabled();
  });

  it('needs a confirm on a new server no wipe was recorded for', async () => {
    await show({ custody: { lastResult: undefined } });
    expect(screen.getByTestId('fleet-plugin-install-wipe')).toHaveTextContent(I.wipeNew);
    await choose();
    expect(save()).toBeDisabled();
    fireEvent.click(screen.getByTestId('fleet-plugin-install-confirm'));
    expect(save()).toBeEnabled();
  });

  it('says when custody cannot be read, and still saves', async () => {
    await show({ custodyStatus: 403 });
    expect(screen.getByTestId('fleet-plugin-install-wipe')).toHaveTextContent(I.wipeUnread);
    await choose();
    fireEvent.click(screen.getByTestId('fleet-plugin-install-erase-confirm'));
    expect(save()).toBeEnabled();
  });

  it('reads the record again after a conflict and writes only on a new click', async () => {
    const { patches, onDone } = await show({ patchStatus: 409 });
    await choose();
    fireEvent.click(save());
    expect(await screen.findByTestId('fleet-plugin-install-changed')).toHaveTextContent(CHANGED);
    expect(onDone).not.toHaveBeenCalled();
    expect(patches()).toHaveLength(1);
    await waitFor(() => expect(within(form()).getByRole('combobox', { name: I.disk })).toBeEnabled());
    await choose();
    fireEvent.click(save());
    await waitFor(() => expect(patches()).toHaveLength(2));
    expect(patches()[1].body.metadata.resourceVersion).toBe('8');
  });

  it.each([['Fleet refuses', REFUSAL, 'Fleet refused it: the server is not Active'], ['the user may not', undefined, 'Permission denied (403)']])('says why nothing was saved when %s', async (_, error, text) => {
    const { onDone } = await show({ patchStatus: 403, error });
    await choose();
    fireEvent.click(save());
    expect(await screen.findByText(text, { exact: false })).toBeInTheDocument();
    expect(onDone).not.toHaveBeenCalled();
  });

  it('asks for another disk when the current one is gone', async () => {
    await show({ target: { ...TARGET, targetDiskSerial: 'SYNTH-OLD' } });
    expect(screen.getByTestId('fleet-plugin-install-hardware')).toHaveTextContent(I.diskGone('SYNTH-OLD'));
    expect(save()).toBeDisabled();
  });

  it('says what is missing when Fleet has read no hardware', async () => {
    await show({ device: { spec: { identity: {} }, status: {} } });
    expect(screen.getAllByTestId('fleet-plugin-install-hardware').map((item) => item.textContent)).toEqual([I.noDisks, I.noPorts]);
    expect(save()).toBeDisabled();
  });

  it('can still clear when the Device cannot be read', async () => {
    const { patches } = await show({ target: TARGET, device: null });
    expect(screen.getByTestId('fleet-plugin-install-blocked')).toHaveTextContent('Permission denied (403)');
    fireEvent.click(screen.getByTestId('fleet-plugin-install-clear'));
    fireEvent.click(screen.getByTestId('fleet-plugin-install-clear-confirm'));
    fireEvent.click(save());
    await waitFor(() => expect(patches()).toHaveLength(1));
  });

  describe('on a server that runs a workload', () => {
    const accept = () => screen.getByTestId('fleet-plugin-install-erase-confirm');
    it.each([
      ['it was adopted', { adopted: true }, I.eraseDisk],
      ['a machine has it', { allocations: [allocation()] }, I.eraseDiskNext],
      ['an adopted server has a machine', { adopted: true, allocations: [allocation()] }, I.eraseDiskNext],
      ['a machine is giving it back', { allocations: [allocation({}, 'Releasing')] }, I.eraseDiskNext],
      ['a bare hardware machine has it', { allocations: [allocation({ allocationOnly: true })] }, I.eraseDiskBare],
      ['it is being assigned', { allocations: [allocation({}, 'Pending')] }, I.eraseDiskPending],
      ['an adopted server is being assigned', { adopted: true, allocations: [allocation({}, 'Pending')] }, I.eraseDisk],
      ['its assignment is in an unknown phase', { allocations: [allocation({}, 'Odd')] }, I.eraseDiskUnread],
      ['allocations cannot be read', { allocationsStatus: 403 }, I.eraseDiskUnread],
      ['custody cannot be read', { custodyStatus: 403 }, I.eraseDiskUnread],
    ] as [string, Api, (disk: string) => string][])('names the disk an install erases and needs a confirm when %s', async (_, api, words) => {
      const { patches } = await show({ target: TARGET, ...api });
      // The current disk is not a change.
      expect(screen.queryByTestId('fleet-plugin-install-erase')).toBeNull();
      await chooseValue(within(form()).getByRole('combobox', { name: I.disk }), 'SYNTH-D2');
      expect(screen.getByTestId('fleet-plugin-install-erase')).toHaveTextContent(words('SYNTH-D2'));
      expect(save()).toBeDisabled();
      fireEvent.click(accept());
      fireEvent.click(save());
      await waitFor(() => expect(patches()).toHaveLength(1));
      expect(patches()[0].body.spec.httpsInstall.targetDiskSerial).toBe('SYNTH-D2');
    });
    it('asks again when another disk is chosen', async () => {
      await show({ adopted: true });
      await choose('SYNTH-D1');
      fireEvent.click(accept());
      expect(save()).toBeEnabled();
      await chooseValue(within(form()).getByRole('combobox', { name: I.disk }), 'SYNTH-D2');
      expect(save()).toBeDisabled();
    });
    it('does not ask when only the port changes, or on a free server', async () => {
      await show({ target: TARGET, adopted: true });
      await chooseValue(within(form()).getByRole('combobox', { name: I.port }), 'eth1');
      expect(screen.queryByTestId('fleet-plugin-install-erase')).toBeNull();
      expect(save()).toBeEnabled();
    });
  });

  describe('reads the server again before it saves', () => {
    const spec = { identity: {}, interfaces: [{ name: 'eth0', macAddress: '00:00:5e:00:53:01' }] };
    const inventory = (...serials: string[]) => ({ discovery: { inventory: { systems: [{ id: 's', storage: { drives: serials.map(drive) } }] } } });
    it.each([
      ['the disk is gone', { device: { status: inventory('SYNTH-D2') } }, I.choiceGone(I.diskNamed('SYNTH-D1'))],
      ['the port is gone', { device: { spec } }, I.choiceGone(I.portNamed('eth1'))],
      ['the server cannot be read', { device: null }, I.recheckFailed('Permission denied (403)')],
      ['a machine took it', { allocations: [allocation()] }, I.nowRuns],
      ['who has it can no longer be read', { allocationsStatus: 403 }, I.nowRuns],
    ] as [string, Api, string][])('and writes nothing when %s', async (_, change, text) => {
      const api: Api = {};
      const { patches, onDone } = await show(api);
      await choose('SYNTH-D1', 'eth1');
      Object.assign(api, change);
      fireEvent.click(save());
      expect(await screen.findByText(text, { exact: false })).toBeInTheDocument();
      expect(patches()).toHaveLength(0);
      expect(onDone).not.toHaveBeenCalled();
      await waitFor(() => expect(save()).toBeDisabled());
    });
  });

  it('offers nothing for a planned server', async () => {
    await show({ planned: true });
    expect(screen.getByTestId('fleet-plugin-install-blocked')).toHaveTextContent(I.noDevice);
    expect(within(form()).queryByRole('combobox')).toBeNull();
  });

  describe('Add to record, on a server whose record has no ports', () => {
    const MAC = '00:00:5e:00:53:07';
    const bare = (labels = {}, nics = [{ id: 'NIC.1', macAddress: MAC }]) => ({
      metadata: { name: 'srv-1', namespace: 'default', uid: 'uid-1', resourceVersion: '3', labels },
      spec: { identity: {}, bmc: { endpoint: 'https://192.0.2.30:443' } },
      status: {
        conditions: [{ type: 'IdentityMatched', status: 'True' }],
        discovery: { inventory: { endpoint: 'https://192.0.2.30:443', observedAt: new Date().toISOString(), systems: [{ id: 's', storage: { drives: [drive('SYNTH-D1')] }, networkInterfaces: nics }] } },
      },
    });
    const add = async (port = 'NIC.1') => {
      const button = await screen.findByRole('button', { name: I.addPort.actionFor(port) });
      await waitFor(() => expect(button).toBeEnabled());
      fireEvent.click(button);
      await waitFor(() => expect(screen.getByTestId('fleet-plugin-record-port')).toHaveAttribute('aria-busy', 'false'));
    };
    const confirm = () => screen.getByTestId('fleet-plugin-record-port-send');

    it('shows what it writes, writes on the confirm, and then saves settings with that port', async () => {
      const { patches } = await show({ device: bare() });
      expect(save()).toBeDisabled();
      await chooseValue(within(form()).getByRole('combobox', { name: I.disk }), 'SYNTH-D1');
      await add();
      expect(screen.getByTestId('fleet-plugin-record-port')).toHaveTextContent('NIC.1');
      expect(screen.getByTestId('fleet-plugin-record-port')).toHaveTextContent(MAC);
      expect(screen.queryByTestId('fleet-plugin-record-port-netbox')).toBeNull();
      expect(patches()).toHaveLength(0);
      fireEvent.click(confirm());
      expect(await screen.findByTestId('fleet-plugin-install-port-added')).toHaveTextContent(I.addPort.added('NIC.1'));
      expect(patches()[0].body[2]).toEqual({ op: 'add', path: '/spec/interfaces', value: [{ name: 'NIC.1', macAddress: MAC }] });
      expect(screen.queryByTestId('fleet-plugin-install-unrecorded')).toBeNull();
      // The disk chosen before is kept, and the new port is chosen.
      expect(save()).toBeEnabled();
      fireEvent.click(save());
      await waitFor(() => expect(patches()).toHaveLength(2));
      expect(patches()[1].body.spec).toEqual({ httpsInstall: { bootInterface: 'NIC.1', targetDiskSerial: 'SYNTH-D1' } });
    });

    it('adds a second port after discovery has changed the record', async () => {
      const { patches } = await show({ device: bare({}, [{ id: 'NIC.1', macAddress: MAC }, { id: 'NIC.2', macAddress: '00:00:5e:00:53:08' }]) });
      for (const port of ['NIC.1', 'NIC.2']) {
        await add(port);
        fireEvent.click(confirm());
        await waitFor(() => expect(screen.getByTestId('fleet-plugin-install-port-added')).toHaveTextContent(I.addPort.added(port)));
      }
      expect(patches().map((patch) => patch.body[1].value)).toEqual(['3', '32']);
    });

    it('warns about NetBox only on an imported server', async () => {
      await show({ device: bare({ 'netbox.miloapis.com/source': 'example' }) });
      await add();
      expect(screen.getByTestId('fleet-plugin-record-port-netbox')).toHaveTextContent(I.addPort.netbox);
    });

    it('offers no confirm when another server has the MAC address', async () => {
      const { patches } = await show({ device: bare(), others: [{ metadata: { name: 'srv-2', namespace: 'default', uid: 'uid-2' }, spec: { identity: {}, interfaces: [{ name: 'x', macAddress: MAC }] } }] });
      await add();
      expect(screen.getByTestId('fleet-plugin-record-port-problem')).toHaveTextContent(I.addPort.taken('srv-2'));
      expect(confirm()).toBeDisabled();
      expect(patches()).toHaveLength(0);
    });

    it.each([[403, REFUSAL, 'Fleet refused it: the server is not Active. Nothing was written.'], [422, REFUSAL, 'Fleet refused it: the server is not Active. Nothing was written.'], [403, undefined, I.addPort.outcome.denied], [422, undefined, I.addPort.outcome.changed]])('says why nothing was written on %i with %s', async (devicePatch, error, text) => {
      await show({ device: bare(), devicePatch, error });
      await add();
      fireEvent.click(confirm());
      expect(await screen.findByTestId('fleet-plugin-record-port-problem')).toHaveTextContent(text);
    });

    it('says when the answer never came, and does not send twice', async () => {
      const { patches } = await show({ device: bare(), devicePatch: 503 });
      await add();
      fireEvent.click(confirm());
      expect(await screen.findByTestId('fleet-plugin-record-port-problem')).toHaveTextContent(I.addPort.outcome.unknown);
      expect(confirm()).toBeDisabled();
      expect(patches()).toHaveLength(1);
    });
  });
});
