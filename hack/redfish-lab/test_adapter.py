#!/usr/bin/env python3
"""Self-test of the unmodified upstream emulator plus the lab adapter.

Runs inside the built BMC image (it needs the pinned upstream emulator and its
Python dependencies) with fake_virsh.py in place of libvirt. The harness runs
it before creating any cluster; see docs/operations/redfish-lab.md.
"""
import base64
import json
import os
import pathlib
import sys
import tempfile
import threading
import time
import unittest
from xml.etree import ElementTree

HERE = pathlib.Path(__file__).resolve().parent
WORK = pathlib.Path(tempfile.mkdtemp())
(WORK / 'creds').mkdir()
(WORK / 'creds' / 'username').write_text('lab-operator\n')
(WORK / 'creds' / 'password').write_text('synthetic-test-password\n')
(WORK / 'accelerator').write_text('tcg\n')
os.environ.update(FLEET_VIRSH=str(HERE / 'fake_virsh.py'), FAKE_VIRSH_STATE=str(WORK / 'virsh.json'), FLEET_BMC_STATE=str(WORK / 'state'),
                  FLEET_LAB_ACCEL='tcg', FLEET_LAB_RUNTIME_ACCELERATOR=str(WORK / 'accelerator'), FLEET_BMC_MEDIA=str(WORK / 'media'),
                  FLEET_LAB_FIRMWARE='bios')
sys.path.insert(0, str(HERE))
import fleet_lab_adapter as adapter  # noqa: E402

AUTH = {'Authorization': 'Basic ' + base64.b64encode(b'lab-operator:synthetic-test-password').decode()}
BAD = {'Authorization': 'Basic ' + base64.b64encode(b'lab-operator:wrong').decode()}


def virsh_state():
    return json.loads((WORK / 'virsh.json').read_text())


class AdapterTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.app = adapter.create_app(adapter.load_targets(), str(WORK / 'state'), str(WORK / 'creds'), '10.96.0.80').test_client()

    def audit(self):
        return [json.loads(l) for l in (WORK / 'state' / 'audit.log').read_text().splitlines()]

    def media(self, dev):
        """System-1's stored state for one virtual media device."""
        return json.loads((WORK / 'state' / 'media.json').read_text())['System-1'][dev]

    def until(self, what, condition):
        for _ in range(250):
            if condition():
                return
            time.sleep(0.02)
        self.fail(what)

    def fetched(self, dev):
        """Wait until the device's fetch ended, then return its state."""
        self.until('the %s fetch never ended' % dev, lambda: not self.media(dev)['Inserted'] or self.media(dev).get('file') or self.media(dev).get('fetchError'))
        return self.media(dev)

    def test_1_service_root_is_upstream_and_unauthenticated(self):
        r = self.app.get('/redfish/v1/')
        self.assertEqual(r.status_code, 200)
        self.assertEqual(r.json['Systems'], {'@odata.id': '/redfish/v1/Systems'})
        self.assertEqual(r.json['UpdateService'], {'@odata.id': '/redfish/v1/UpdateService'})
        self.assertEqual(self.app.delete('/redfish/v1/reset/').status_code, 404)

    def test_2_authentication_is_enforced(self):
        self.assertEqual(self.app.get('/redfish/v1/Systems').status_code, 401)
        self.assertEqual(self.app.get('/redfish/v1/Systems', headers=BAD).status_code, 401)
        members = self.app.get('/redfish/v1/Systems', headers=AUTH).json['Members']
        self.assertEqual(sorted(m['@odata.id'] for m in members), ['/redfish/v1/Systems/System-1', '/redfish/v1/Systems/System-2'])

    def test_3_system_identity_and_capabilities(self):
        s = self.app.get('/redfish/v1/Systems/System-1', headers=AUTH).json
        self.assertEqual(s['UUID'], '7f3d0c2e-1a5b-4c6d-8e9f-0a1b2c3d4e0a')
        self.assertEqual(s['PowerState'], 'Off')
        # Commissioning reads the serial the Device records and the one
        # populated disk, never the upstream sample drives.
        self.assertEqual(s['SerialNumber'], 'serial-synthetic-device-central-01')
        storage = self.app.get(s['Storage']['@odata.id'], headers=AUTH).json['Members']
        drives = [d for c in storage for d in self.app.get(c['@odata.id'], headers=AUTH).json['Drives']]
        self.assertEqual([self.app.get(d['@odata.id'], headers=AUTH).json['SerialNumber'] for d in drives], ['FLEETLAB-DISK-A'])
        controllers = self.app.get(s['SimpleStorage']['@odata.id'], headers=AUTH).json['Members']
        devices = [d for c in controllers for d in self.app.get(c['@odata.id'], headers=AUTH).json['Devices']]
        self.assertEqual([d['CapacityBytes'] for d in devices], [2 * 1024 ** 3])
        self.assertEqual(s['Boot']['BootSourceOverrideTarget@Redfish.AllowableValues'], ['None', 'Pxe', 'Hdd', 'Cd'])
        # Commissioning checks firmware against the lab's inventory, behind
        # authentication and read-only.
        self.assertEqual(self.app.get('/redfish/v1/UpdateService/FirmwareInventory').status_code, 401)
        service = self.app.get(self.app.get('/redfish/v1/').json['UpdateService']['@odata.id'], headers=AUTH).json
        members = self.app.get(service['FirmwareInventory']['@odata.id'], headers=AUTH).json['Members']
        versions = {f['Id']: f['Version'] for f in (self.app.get(m['@odata.id'], headers=AUTH).json for m in members)}
        self.assertEqual(versions, {'BMC': '1.2.2-fleet-lab.1', 'BIOS': 'lab-bios-1.0.0'})
        self.assertEqual(self.app.patch(members[0]['@odata.id'], headers=AUTH, json={'Version': 'x'}).status_code, 405)
        self.assertEqual(s['VirtualMedia'], {'@odata.id': '/redfish/v1/Systems/System-1/VirtualMedia'})
        info = self.app.get(s['Actions']['#ComputerSystem.Reset']['@Redfish.ActionInfo'], headers=AUTH).json
        self.assertEqual(info['Parameters'][0]['AllowableValues'], ['On', 'ForceOff', 'ForceRestart'])

    def test_3a_lab_domain_has_one_emulated_nvme_drive(self):
        for t in adapter.load_targets().values():
            for boot in ('network', 'hd'):
                xml = adapter.domain_xml(t, boot)
                self.assertIn("xmlns:qemu='http://libvirt.org/schemas/domain/qemu/1.0'", xml)
                self.assertIn('nvme,serial=%s,drive=lab-disk,bootindex=2' % t['diskSerial'], xml)
                self.assertIn('file=%s,if=none,id=lab-disk,format=raw' % t['disk'], xml)
                self.assertNotIn('<disk', xml)
                self.assertIn("<boot dev='%s'/>" % boot, xml)
            self.assertLessEqual(len(t['diskSerial']), 20)

    def test_3a2_raw_devices_have_fixed_distinct_pci_addresses(self):
        for t in adapter.load_targets().values():
            for boot in ('network', 'hd'):
                raw_device_addresses(self, adapter.domain_xml(t, boot))

    def test_3b_storage_reports_the_lab_disk(self):
        s = self.app.get('/redfish/v1/Systems/System-2', headers=AUTH).json
        collection = self.app.get(s['Storage']['@odata.id'], headers=AUTH).json
        storage = self.app.get(collection['Members'][0]['@odata.id'], headers=AUTH).json
        drive = self.app.get(storage['Drives'][0]['@odata.id'], headers=AUTH).json
        self.assertEqual((drive['SerialNumber'], drive['CapacityBytes']), ('FLEETLAB-DISK-B', 2 << 30))
        self.assertEqual((drive['Protocol'], drive['MediaType']), ('NVMe', 'SSD'))
        self.assertEqual(self.app.get(storage['Drives'][0]['@odata.id']).status_code, 401)
        self.assertEqual(self.app.patch(storage['Drives'][0]['@odata.id'], json={}, headers=AUTH).status_code, 405)

    def test_4_boot_once_is_consumed_by_power_on(self):
        r = self.app.patch('/redfish/v1/Systems/System-1', headers=AUTH, json={'Boot': {'BootSourceOverrideTarget': 'Pxe', 'BootSourceOverrideEnabled': 'Once'}})
        self.assertEqual(r.status_code, 200)
        self.assertEqual(self.app.patch('/redfish/v1/Systems/System-1', headers=AUTH, json={'Boot': {'BootSourceOverrideTarget': 'Usb'}}).status_code, 400)
        r = self.app.post('/redfish/v1/Systems/System-1/Actions/ComputerSystem.Reset', headers=AUTH, json={'ResetType': 'On'})
        self.assertEqual(r.status_code, 204)
        d = virsh_state()['domains']
        self.assertEqual(d['fleet-lab-target-a']['starts'], ['network'])
        self.assertFalse(d['fleet-lab-target-b']['running'] if 'fleet-lab-target-b' in d else False)
        s = self.app.get('/redfish/v1/Systems/System-1', headers=AUTH).json
        self.assertEqual((s['PowerState'], s['Boot']['BootSourceOverrideEnabled']), ('On', 'Disabled'))
        # On while on is a no-op, never a second start.
        self.app.post('/redfish/v1/Systems/System-1/Actions/ComputerSystem.Reset', headers=AUTH, json={'ResetType': 'On'})
        self.assertEqual(virsh_state()['domains']['fleet-lab-target-a']['starts'], ['network'])
        self.app.post('/redfish/v1/Systems/System-1/Actions/ComputerSystem.Reset', headers=AUTH, json={'ResetType': 'ForceOff'})
        self.assertEqual(self.app.get('/redfish/v1/Systems/System-1', headers=AUTH).json['PowerState'], 'Off')
        self.assertEqual(self.app.post('/redfish/v1/Systems/System-1/Actions/ComputerSystem.Reset', headers=AUTH, json={'ResetType': 'Nmi'}).status_code, 400)

    def test_4b_audit_names_each_client(self):
        self.app.get('/redfish/v1/Systems', headers=dict(AUTH, **{'User-Agent': 'fleet-redfish-probe/0123abcd'}))
        self.app.get('/redfish/v1/Systems', headers=dict(AUTH, **{'User-Agent': 'another\treader'}))
        self.assertEqual([e['client'] for e in self.audit()[-2:]], ['fleet-redfish-probe/0123abcd', 'anotherreader'])
        # The HTTP stack refuses a newline in a header before the adapter sees
        # it; the audit form also drops other control characters and caps it.
        self.assertEqual(adapter.client('a\r\nb\x7fc' + 'z' * 200), ('abc' + 'z' * 200)[:128])

    def test_5_faults_are_bounded_and_audited(self):
        adapter.fault_cli(['reject-auth', '1'])
        self.assertEqual(self.app.get('/redfish/v1/Systems', headers=AUTH).status_code, 401)
        self.assertEqual(self.app.get('/redfish/v1/Systems', headers=AUTH).status_code, 200)
        adapter.fault_cli(['hide-reset', 'On'])
        info = self.app.get('/redfish/v1/Systems/System-1/ResetActionInfo', headers=AUTH).json
        self.assertNotIn('On', info['Parameters'][0]['AllowableValues'])
        self.assertEqual(self.app.post('/redfish/v1/Systems/System-1/Actions/ComputerSystem.Reset', headers=AUTH, json={'ResetType': 'On'}).status_code, 400)
        adapter.fault_cli(['clear'])
        # Skip one effective On, then withhold the response of the next one.
        adapter.fault_cli(['drop-response', 'System-1', 'On', '1', '1'])
        self.app.post('/redfish/v1/Systems/System-1/Actions/ComputerSystem.Reset', headers=AUTH, json={'ResetType': 'On'})
        self.assertNotIn('fault', self.audit()[-1])
        self.app.post('/redfish/v1/Systems/System-1/Actions/ComputerSystem.Reset', headers=AUTH, json={'ResetType': 'ForceOff'})
        self.app.post('/redfish/v1/Systems/System-1/Actions/ComputerSystem.Reset', headers=AUTH, json={'ResetType': 'On'})
        entries = self.audit()
        self.assertEqual(entries[-1]['fault'], 'drop-response-after-effect')
        self.assertEqual(entries[-1]['effect'], 'started:hd')
        self.assertEqual(adapter.FaultFile(str(WORK / 'state')).read().get('dropResponse'), [])
        text = (WORK / 'state' / 'audit.log').read_text()
        self.assertNotIn('synthetic-test-password', text)
        self.assertNotIn('Authorization', text)

    def test_5a_reset_time_from_the_first_read(self):
        # A fresh lab reports every System's reset time before any reset, so a
        # first restart has a baseline to prove itself against.
        fresh = pathlib.Path(tempfile.mkdtemp())
        lab = adapter.Lab(adapter.load_targets(), str(fresh), '10.96.0.80')
        self.assertEqual(sorted(lab.last_reset), sorted(adapter.load_targets()))
        self.assertEqual(json.loads((fresh / 'last-reset.json').read_text()), lab.last_reset)

    def test_5b_power_faults_and_reset_time(self):
        reset = '/redfish/v1/Systems/System-2/Actions/ComputerSystem.Reset'
        system = lambda: self.app.get('/redfish/v1/Systems/System-2', headers=AUTH).json
        self.app.post(reset, headers=AUTH, json={'ResetType': 'ForceOff'})
        self.app.post(reset, headers=AUTH, json={'ResetType': 'On'})
        first = system()['LastResetTime']
        # A restart moves the reset time forward; a ForceOff does not.
        self.app.post(reset, headers=AUTH, json={'ResetType': 'ForceRestart'})
        second = system()['LastResetTime']
        self.assertGreater(second, first)
        self.app.post(reset, headers=AUTH, json={'ResetType': 'ForceOff'})
        self.assertEqual(system()['LastResetTime'], second)
        adapter.fault_cli(['hide-reset-time', 'System-2'])
        self.assertNotIn('LastResetTime', system())
        adapter.fault_cli(['swap-identity', 'System-2', '00000000-0000-4000-8000-0000000000b2'])
        self.assertEqual(system()['UUID'], '00000000-0000-4000-8000-0000000000b2')
        adapter.fault_cli(['clear'])
        self.assertEqual(system()['UUID'], '7f3d0c2e-1a5b-4c6d-8e9f-0a1b2c3d4e0b')
        self.assertEqual(system()['LastResetTime'], second)
        # A withheld request is never applied, and is audited as received.
        adapter.fault_cli(['drop-request', 'System-2', 'On', '0'])
        self.assertEqual(self.app.post(reset, headers=AUTH, json={'ResetType': 'On'}).status_code, 503)
        self.assertEqual(system()['PowerState'], 'Off')
        entries = self.audit()
        posts = [e for e in entries if e['method'] == 'POST' and e['path'] == reset]
        self.assertEqual((posts[-1]['fault'], posts[-1]['effect']), ('drop-request', 'none'))
        # A withheld response follows any applied reset, such as a ForceOff.
        self.app.post(reset, headers=AUTH, json={'ResetType': 'On'})
        adapter.fault_cli(['drop-response', 'System-2', 'ForceOff', '0'])
        self.app.post(reset, headers=AUTH, json={'ResetType': 'ForceOff'})
        self.assertEqual(self.audit()[-1]['fault'], 'drop-response-after-effect')
        self.assertEqual(system()['PowerState'], 'Off')

    def test_8_virtual_media_insert_boot_eject(self):
        fetched = []

        def fake_fetch(url, path):
            fetched.append(url)
            pathlib.Path(path).write_bytes(b'medium')
            return 6
        adapter.fetch, real = fake_fetch, adapter.fetch
        os.makedirs(adapter.MEDIA_DIR, exist_ok=True)
        try:
            base = '/redfish/v1/Systems/System-1/VirtualMedia'
            members = self.app.get(base, headers=AUTH).json['Members']
            self.assertEqual([m['@odata.id'] for m in members], [base + '/CD1', base + '/CD2'])
            self.assertEqual(self.app.get(base, headers=BAD).status_code, 401)
            cd1 = self.app.get(base + '/CD1', headers=AUTH).json
            self.assertEqual((cd1['Inserted'], cd1['Image']), (False, None))
            insert = cd1['Actions']['#VirtualMedia.InsertMedia']['target']
            url = 'https://10.96.0.80:8443/media/k/boot/d/boot.iso'
            self.assertEqual(self.app.post(insert, headers=AUTH, json={'Image': url, 'TransferProtocolType': 'NFS'}).status_code, 400)
            self.assertEqual(self.app.post(insert, headers=AUTH, json={'Image': url, 'Inserted': True, 'WriteProtected': True, 'TransferProtocolType': 'HTTPS'}).status_code, 204)
            self.assertEqual(self.app.post(insert, headers=AUTH, json={'Image': url}).status_code, 400)
            self.fetched('CD1')
            self.assertEqual(fetched, [url])
            cd1 = self.app.get(base + '/CD1', headers=AUTH).json
            self.assertEqual((cd1['Inserted'], cd1['Image']), (True, url))
            self.assertNotIn(url, (WORK / 'state' / 'audit.log').read_text())
            # Boot once from CD attaches the inserted medium.
            self.app.post('/redfish/v1/Systems/System-1/Actions/ComputerSystem.Reset', headers=AUTH, json={'ResetType': 'ForceOff'})
            self.app.patch('/redfish/v1/Systems/System-1', headers=AUTH, json={'Boot': {'BootSourceOverrideTarget': 'Cd', 'BootSourceOverrideEnabled': 'Once'}})
            self.app.post('/redfish/v1/Systems/System-1/Actions/ComputerSystem.Reset', headers=AUTH, json={'ResetType': 'On'})
            self.assertEqual(virsh_state()['domains']['fleet-lab-target-a']['starts'][-1], 'cdrom')
            self.assertEqual(virsh_state()['domains']['fleet-lab-target-a']['media'], [self.media('CD1')['file']])
            self.app.post('/redfish/v1/Systems/System-1/Actions/ComputerSystem.Reset', headers=AUTH, json={'ResetType': 'ForceOff'})
            # A config medium, served under /config/, takes a lab fault chosen
            # with its insert and applied once it is fetched. A corrupted
            # config medium carries another report token.
            config = 'https://10.96.0.80:8443/media/k/config/c/config.img'
            def config_fetch(url, path):
                # Padded with zeros, as the media service renders it.
                pathlib.Path(path).write_bytes((b'FLEET-CONFIG-V1\ntoken=' + b'a' * 64 + b'\nend\n').ljust(8192, b'\0'))
                return 1
            adapter.fault_cli(['corrupt-config', 'System-1'])
            # A boot medium does not consume the fault.
            cd2 = self.app.get(base + '/CD2', headers=AUTH).json
            self.assertEqual(self.app.post(cd2['Actions']['#VirtualMedia.InsertMedia']['target'], headers=AUTH, json={'Image': url}).status_code, 204)
            self.assertNotIn('fault', self.audit()[-1])
            self.fetched('CD2')
            self.app.post(cd2['Actions']['#VirtualMedia.EjectMedia']['target'], headers=AUTH, json={})
            adapter.fetch = config_fetch
            self.assertEqual(self.app.post(cd2['Actions']['#VirtualMedia.InsertMedia']['target'], headers=AUTH, json={'Image': config}).status_code, 204)
            self.assertEqual(self.audit()[-1].get('fault'), 'corrupt-config-token')
            held = pathlib.Path(self.fetched('CD2')['file']).read_bytes()
            self.assertIn(b'token=', held)
            self.assertNotIn(b'a' * 64, held)
            self.app.post(cd2['Actions']['#VirtualMedia.EjectMedia']['target'], headers=AUTH, json={})
            # A config medium can gain a download the operation never pinned.
            adapter.fault_cli(['add-download', 'System-1'])
            self.assertEqual(self.app.post(cd2['Actions']['#VirtualMedia.InsertMedia']['target'], headers=AUTH, json={'Image': config}).status_code, 204)
            self.assertEqual(self.audit()[-1].get('fault'), 'add-config-download')
            held = pathlib.Path(self.fetched('CD2')['file']).read_bytes().rstrip(b'\0')
            self.assertIn(b'\ndownload=extension registry.example/extension@sha256:', held)
            self.assertTrue(held.endswith(b'\nend\n'))
            self.app.post(cd2['Actions']['#VirtualMedia.EjectMedia']['target'], headers=AUTH, json={})
            # A config medium can gain a stray report source.
            adapter.fault_cli(['stray-source', 'System-1', '192.168.77.250'])
            self.assertEqual(self.app.post(cd2['Actions']['#VirtualMedia.InsertMedia']['target'], headers=AUTH, json={'Image': config}).status_code, 204)
            self.assertEqual(self.audit()[-1].get('fault'), 'add-stray-source')
            held = pathlib.Path(self.fetched('CD2')['file']).read_bytes().rstrip(b'\0')
            self.assertTrue(held.endswith(b'\nstraysource=192.168.77.250\nend\n'))
            self.app.post(cd2['Actions']['#VirtualMedia.EjectMedia']['target'], headers=AUTH, json={})
            # A withheld eject response still ejects.
            adapter.fault_cli(['drop-eject', 'System-1', 'CD1', '0'])
            eject = cd1['Actions']['#VirtualMedia.EjectMedia']['target']
            self.assertEqual(self.app.post(eject, headers=AUTH, json={}).status_code, 204)
            self.assertEqual(self.audit()[-1].get('fault'), 'drop-response-after-effect')
            cd1 = self.app.get(base + '/CD1', headers=AUTH).json
            self.assertEqual((cd1['Inserted'], cd1['Image']), (False, None))
            self.assertEqual(self.app.post(eject, headers=AUTH, json={}).status_code, 204)
            self.assertEqual(self.audit()[-1]['effect'], 'none')
        finally:
            adapter.fetch = real

    def test_9_an_insert_answers_before_its_medium_is_fetched(self):
        """A BMC accepts the mount, then fetches the medium, so a slow fetch
        never outlasts the insert request. A power-on during the fetch answers
        at once and starts the target only once its medium is in."""
        release = threading.Event()

        def slow_fetch(url, path):
            if not release.wait(10):
                raise TimeoutError('the test never released the fetch')
            pathlib.Path(path).write_bytes(b'medium')
            return 6
        adapter.fetch, real = slow_fetch, adapter.fetch
        os.makedirs(adapter.MEDIA_DIR, exist_ok=True)
        system = '/redfish/v1/Systems/System-1'
        url = 'https://10.96.0.80:8443/media/k/boot/d/boot.iso'

        def post(path, body):
            return self.app.post(system + path, headers=AUTH, json=body).status_code

        def starts():
            return virsh_state()['domains']['fleet-lab-target-a']['starts']
        try:
            post('/Actions/ComputerSystem.Reset', {'ResetType': 'ForceOff'})
            began = time.monotonic()
            self.assertEqual(post('/VirtualMedia/CD1/Actions/VirtualMedia.InsertMedia', {'Image': url}), 204)
            self.assertLess(time.monotonic() - began, 5)
            self.assertEqual(self.audit()[-1]['effect'], 'inserted')
            cd1 = self.app.get(system + '/VirtualMedia/CD1', headers=AUTH).json
            self.assertEqual((cd1['Inserted'], cd1['Image']), (True, url))
            self.assertIsNone(self.media('CD1')['file'])
            # Boot once from CD while the fetch runs.
            self.app.patch(system, headers=AUTH, json={'Boot': {'BootSourceOverrideTarget': 'Cd', 'BootSourceOverrideEnabled': 'Once'}})
            before, reset = len(starts()), self.app.get(system, headers=AUTH).json['LastResetTime']
            time.sleep(1.1)
            self.assertEqual(post('/Actions/ComputerSystem.Reset', {'ResetType': 'On'}), 204)
            self.assertEqual(self.audit()[-1]['effect'], 'started:cdrom')
            self.assertEqual(self.app.get(system, headers=AUTH).json['PowerState'], 'On')
            self.assertEqual(len(starts()), before, 'the target started before its medium was fetched')
            # The reset time moves when the reset is accepted, not at the
            # later start.
            accepted = self.app.get(system, headers=AUTH).json['LastResetTime']
            self.assertGreater(accepted, reset)
            time.sleep(1.1)
            release.set()
            self.until('the target never started', lambda: len(starts()) == before + 1)
            self.assertEqual(self.app.get(system, headers=AUTH).json['LastResetTime'], accepted)
            domain = virsh_state()['domains']['fleet-lab-target-a']
            self.assertEqual((domain['starts'][-1], domain['media']), ('cdrom', [self.media('CD1')['file']]))
            self.assertEqual(self.app.get(system, headers=AUTH).json['Boot']['BootSourceOverrideEnabled'], 'Disabled')
            post('/Actions/ComputerSystem.Reset', {'ResetType': 'ForceOff'})
            post('/VirtualMedia/CD1/Actions/VirtualMedia.EjectMedia', {})

            # A ForceOff while a power-on waits for its media cancels it.
            release.clear()
            self.assertEqual(post('/VirtualMedia/CD1/Actions/VirtualMedia.InsertMedia', {'Image': url}), 204)
            before = len(starts())
            self.assertEqual(post('/Actions/ComputerSystem.Reset', {'ResetType': 'On'}), 204)
            self.assertEqual(post('/Actions/ComputerSystem.Reset', {'ResetType': 'ForceOff'}), 204)
            self.assertEqual(self.audit()[-1]['effect'], 'destroyed')
            self.assertEqual(self.app.get(system, headers=AUTH).json['PowerState'], 'Off')
            release.set()
            self.fetched('CD1')
            time.sleep(0.2)
            self.assertEqual(len(starts()), before, 'a cancelled power-on started the target')
            post('/VirtualMedia/CD1/Actions/VirtualMedia.EjectMedia', {})

            # A deferred start that fails leaves the target Off and its boot
            # override unconsumed.
            release.clear()
            self.assertEqual(post('/VirtualMedia/CD1/Actions/VirtualMedia.InsertMedia', {'Image': url}), 204)
            self.app.patch(system, headers=AUTH, json={'Boot': {'BootSourceOverrideTarget': 'Cd', 'BootSourceOverrideEnabled': 'Once'}})
            before = len(starts())
            self.assertEqual(post('/Actions/ComputerSystem.Reset', {'ResetType': 'On'}), 204)
            self.assertEqual(self.app.get(system, headers=AUTH).json['PowerState'], 'On')
            os.environ['FAKE_VIRSH_FAIL_START'] = '1'
            try:
                release.set()
                self.until('the failed start still reports On', lambda: self.app.get(system, headers=AUTH).json['PowerState'] == 'Off')
            finally:
                del os.environ['FAKE_VIRSH_FAIL_START']
            self.assertEqual(len(starts()), before)
            boot = self.app.get(system, headers=AUTH).json['Boot']
            self.assertEqual((boot['BootSourceOverrideEnabled'], boot['BootSourceOverrideTarget']), ('Once', 'Cd'))
            self.app.patch(system, headers=AUTH, json={'Boot': {'BootSourceOverrideEnabled': 'Disabled'}})
            post('/VirtualMedia/CD1/Actions/VirtualMedia.EjectMedia', {})

            # A ForceRestart while a power-on waits replaces it: one start,
            # once the media are in.
            release.clear()
            self.assertEqual(post('/VirtualMedia/CD1/Actions/VirtualMedia.InsertMedia', {'Image': url}), 204)
            before = len(starts())
            self.assertEqual(post('/Actions/ComputerSystem.Reset', {'ResetType': 'On'}), 204)
            self.assertEqual(post('/Actions/ComputerSystem.Reset', {'ResetType': 'ForceRestart'}), 204)
            self.assertEqual(self.app.get(system, headers=AUTH).json['PowerState'], 'On')
            self.assertEqual(len(starts()), before)
            release.set()
            self.until('the restarted target never started', lambda: len(starts()) == before + 1)
            time.sleep(0.2)
            self.assertEqual(len(starts()), before + 1, 'the replaced power-on also started the target')
            post('/Actions/ComputerSystem.Reset', {'ResetType': 'ForceOff'})
            post('/VirtualMedia/CD1/Actions/VirtualMedia.EjectMedia', {})

            # An eject during the fetch keeps nothing of it.
            release.clear()
            self.assertEqual(post('/VirtualMedia/CD1/Actions/VirtualMedia.InsertMedia', {'Image': url}), 204)
            self.assertEqual(post('/VirtualMedia/CD1/Actions/VirtualMedia.EjectMedia', {}), 204)
            release.set()
            time.sleep(0.2)
            self.assertEqual(self.media('CD1'), {'Inserted': False, 'Image': None, 'file': None})
            self.assertEqual([f for f in os.listdir(adapter.MEDIA_DIR) if '-CD1-' in f], [])

            # A medium that cannot be fetched stays inserted, as the BMC
            # accepted it, but is never attached.
            def failing_fetch(url, path):
                raise OSError('the media service is unreachable')
            adapter.fetch = failing_fetch
            self.assertEqual(post('/VirtualMedia/CD1/Actions/VirtualMedia.InsertMedia', {'Image': url}), 204)
            state = self.fetched('CD1')
            self.assertEqual((state['Inserted'], state['file'], state['fetchError']), (True, None, 'OSError'))
            self.assertEqual(post('/Actions/ComputerSystem.Reset', {'ResetType': 'On'}), 204)
            self.assertEqual(virsh_state()['domains']['fleet-lab-target-a']['media'], [])
            post('/Actions/ComputerSystem.Reset', {'ResetType': 'ForceOff'})
            post('/VirtualMedia/CD1/Actions/VirtualMedia.EjectMedia', {})
        finally:
            adapter.fetch = real
            release.set()

    def test_7_synced_dhcp_network_has_no_dhcp_server(self):
        targets = {'System-1': {'mac': '52:54:00:77:01:0a', 'ip': '192.168.77.10'}}
        static = adapter.network_xml(targets, '10.96.0.80', 'static')
        synced = adapter.network_xml(targets, '10.96.0.80', 'synced')
        self.assertIn('<dhcp>', static)
        self.assertNotIn('dhcp', synced)
        self.assertNotIn('52:54:00:77:01:0a', synced)
        self.assertIn("<bridge name='fleetpxe0'", synced)
        with self.assertRaises(ValueError):
            adapter.network_xml(targets, '10.96.0.80', 'other')

    def test_6_lost_libvirt_definitions_are_redefined_with_the_same_identity(self):
        s = virsh_state()
        s['domains'].pop('fleet-lab-target-a')
        s['networks'].clear()
        (WORK / 'virsh.json').write_text(json.dumps(s))
        self.assertEqual(self.app.get('/redfish/v1/Systems/System-1', headers=AUTH).status_code, 200)
        self.assertEqual(virsh_state()['domains']['fleet-lab-target-a']['uuid'], '7f3d0c2e-1a5b-4c6d-8e9f-0a1b2c3d4e0a')
        os.environ['FAKE_VIRSH_DOWN'] = '1'
        try:
            self.assertEqual(self.app.get('/redfish/v1/Systems/System-1', headers=AUTH).status_code, 503)
        finally:
            del os.environ['FAKE_VIRSH_DOWN']

    def test_7_targets_run_only_under_the_runtime_accelerator(self):
        target = adapter.load_targets()['System-1']
        self.assertEqual(ElementTree.fromstring(adapter.domain_xml(target, 'hd')).get('type'), 'qemu')
        adapter.ACCEL = 'kvm'
        try:
            self.assertEqual(ElementTree.fromstring(adapter.domain_xml(target, 'hd')).get('type'), 'kvm')
            # The runtime still publishes tcg: no definition or start, and the
            # System reports the hardware unavailable.
            self.app.post('/redfish/v1/Systems/System-1/Actions/ComputerSystem.Reset', headers=AUTH, json={'ResetType': 'ForceOff'})
            starts = virsh_state()['domains']['fleet-lab-target-a']['starts']
            self.assertEqual(self.app.get('/redfish/v1/Systems/System-1', headers=AUTH).status_code, 503)
            self.assertEqual(self.app.post('/redfish/v1/Systems/System-1/Actions/ComputerSystem.Reset', headers=AUTH, json={'ResetType': 'On'}).status_code, 503)
            self.assertEqual(virsh_state()['domains']['fleet-lab-target-a']['starts'], starts)
            (WORK / 'accelerator').write_text('kvm\n')
            self.assertEqual(self.app.post('/redfish/v1/Systems/System-1/Actions/ComputerSystem.Reset', headers=AUTH, json={'ResetType': 'On'}).status_code, 204)
            self.assertEqual(len(virsh_state()['domains']['fleet-lab-target-a']['starts']), len(starts) + 1)
            (WORK / 'accelerator').unlink()
            self.assertEqual(self.app.get('/redfish/v1/Systems/System-1', headers=AUTH).status_code, 503)
        finally:
            adapter.ACCEL = 'tcg'
            (WORK / 'accelerator').write_text('tcg\n')


def raw_device_addresses(test, xml):
    """Every raw -device argument names its bus and slot, and no two share
    one: QEMU creates them before libvirt's devices, so one without an
    address takes a slot libvirt already assigned."""
    from xml.etree import ElementTree
    args = [a.get('value') for a in ElementTree.fromstring(xml).iter('{http://libvirt.org/schemas/domain/qemu/1.0}arg')]
    devices = [args[i + 1] for i, a in enumerate(args) if a == '-device']
    test.assertTrue(devices)
    addresses = []
    for device in devices:
        options = dict(o.split('=', 1) for o in device.split(',')[1:])
        test.assertIn('bus', options, device)
        test.assertIn('addr', options, device)
        test.assertGreaterEqual(int(options['addr'], 16), 0x10, device)
        test.assertNotEqual(int(options['addr'], 16), 0x1f, device)
        addresses.append((options['bus'], int(options['addr'], 16)))
    test.assertEqual(len(addresses), len(set(addresses)), addresses)
    test.assertNotIn("<address type='pci'", xml)


if __name__ == '__main__':
    unittest.main(verbosity=2)
