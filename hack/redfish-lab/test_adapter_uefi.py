#!/usr/bin/env python3
"""Self-test of the lab adapter's UEFI mode (FLEET_LAB_FIRMWARE=uefi), the
BMC the https-install acceptance mode drives.

Runs like test_adapter.py, inside the BMC image built with
FLEET_LAB_FIRMWARE=uefi, with fake_virsh.py in place of libvirt and
fake_virt_fw_vars.py in place of virt-fw-vars; see
docs/operations/https-install.md.
"""
import base64
import hashlib
import json
import os
import pathlib
import ssl
import struct
import sys
import tempfile
import unittest
import uuid
from xml.etree import ElementTree

HERE = pathlib.Path(__file__).resolve().parent
WORK = pathlib.Path(tempfile.mkdtemp())
(WORK / 'creds').mkdir()
(WORK / 'creds' / 'username').write_text('lab-operator\n')
(WORK / 'creds' / 'password').write_text('synthetic-test-password\n')
(WORK / 'accelerator').write_text('tcg\n')
(WORK / 'OVMF_VARS.fd').write_bytes(b'ovmf-vars-template')
os.environ.update(FLEET_VIRSH=str(HERE / 'fake_virsh.py'), FAKE_VIRSH_STATE=str(WORK / 'virsh.json'), FLEET_BMC_STATE=str(WORK / 'state'),
                  FLEET_LAB_ACCEL='tcg', FLEET_LAB_RUNTIME_ACCELERATOR=str(WORK / 'accelerator'), FLEET_BMC_MEDIA=str(WORK / 'media'),
                  FLEET_LAB_FIRMWARE='uefi', FLEET_LAB_OVMF_VARS=str(WORK / 'OVMF_VARS.fd'), FLEET_VIRT_FW_VARS=str(HERE / 'fake_virt_fw_vars.py'))
sys.path.insert(0, str(HERE))
import fleet_lab_adapter as adapter  # noqa: E402

AUTH = {'Authorization': 'Basic ' + base64.b64encode(b'lab-operator:synthetic-test-password').decode()}
SYSTEM = '/redfish/v1/Systems/System-1'
URI = 'https://192.168.77.1/boot/v1/ipxe.efi'
# A throwaway self-signed certificate; its key was never kept.
ROOT = '''-----BEGIN CERTIFICATE-----
MIIBcTCCARagAwIBAgIUcF604gcmv5QSqMRDfL81WK3qlVwwCgYIKoZIzj0EAwIw
HjEcMBoGA1UEAwwTZmxlZXQtbGFiLXRlc3Qtcm9vdDAeFw0yNjEyMDYwMTUwMTha
Fw0zNjEyMDMwMTUwMThaMB4xHDAaBgNVBAMME2ZsZWV0LWxhYi10ZXN0LXJvb3Qw
WTATBgcqhkjOPQIBBggqhkjOPQMBBwNCAARQjdNwF3liHiOORbelBAJ3df5i9imX
6D4GcEdM5pi4lZdcZZCIJ3hNKpwZ+PTDqaoo8PSG+rSFH4/CfrundxZiozIwMDAd
BgNVHQ4EFgQUS5hh3E1M58wLX+SfqBJfZ6vnUeYwDwYDVR0TAQH/BAUwAwEB/zAK
BggqhkjOPQQDAgNJADBGAiEA1BH0TnlysW/WQIkXMV0x2XZit9kcybGj3Tvhk/CT
LhUCIQDzvwq6/qG8qUUsqRY5KyhTAraW/be8H1b91FrmzJ2y6A==
-----END CERTIFICATE-----
'''
ROOT_SHA256 = '9537cab3b7240ab0ec9258f878d891fd7c268e5ea9e698283dfe088c1852e1f6'


def virsh_state():
    return json.loads((WORK / 'virsh.json').read_text())


class UEFITest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.targets = adapter.load_targets()
        cls.app = adapter.create_app(cls.targets, str(WORK / 'state'), str(WORK / 'creds'), '10.96.0.80').test_client()

    def setUp(self):
        adapter.fault_cli(['clear'])
        self.clear()

    def audit(self):
        return [json.loads(line) for line in (WORK / 'state' / 'audit.log').read_text().splitlines()]

    def system(self):
        return self.app.get(SYSTEM, headers=AUTH).json

    def patch(self, boot, etag=None):
        headers = dict(AUTH)
        if etag is not False:
            headers['If-Match'] = etag or self.system()['@odata.etag']
        return self.app.patch(SYSTEM, headers=headers, json={'Boot': boot})

    def reset(self, kind):
        return self.app.post(SYSTEM + '/Actions/ComputerSystem.Reset', headers=AUTH, json={'ResetType': kind}).status_code

    def arm(self):
        r = self.patch({'BootSourceOverrideEnabled': 'Once', 'BootSourceOverrideTarget': 'UefiHttp', 'BootSourceOverrideMode': 'UEFI', 'HttpBootUri': URI})
        self.assertEqual(r.status_code, 200, r.json)

    def clear(self):
        self.reset('ForceOff')
        r = self.patch({'BootSourceOverrideEnabled': 'Disabled', 'BootSourceOverrideTarget': 'None', 'BootSourceOverrideMode': 'UEFI', 'HttpBootUri': None})
        self.assertEqual(r.status_code, 200, r.json)

    def enroll(self):
        r = self.app.post(SYSTEM + '/Boot/Certificates', headers=AUTH, json={'CertificateString': ROOT, 'CertificateType': 'PEM'})
        self.assertEqual(r.status_code, 201, r.json)
        return r.headers['Location']

    def test_1_boot_is_uefi_with_etag_secure_boot_and_trust_store_links(self):
        s = self.system()
        boot = s['Boot']
        self.assertEqual((boot['BootSourceOverrideMode'], boot['BootSourceOverrideEnabled'], boot['BootSourceOverrideTarget']), ('UEFI', 'Disabled', 'None'))
        self.assertIsNone(boot['HttpBootUri'])
        self.assertEqual(boot['BootSourceOverrideTarget@Redfish.AllowableValues'], ['None', 'Hdd', 'UefiHttp'])
        self.assertEqual((boot['BootOrder'], boot['BootNext']), (adapter.UEFI_BOOT_ORDER, ''))
        self.assertEqual(boot['Certificates'], {'@odata.id': SYSTEM + '/Boot/Certificates'})
        self.assertTrue(s['@odata.etag'].startswith('W/"boot-'))
        self.assertNotIn('generation', boot)
        self.assertNotIn('VirtualMedia', s)
        secure = self.app.get(s['SecureBoot']['@odata.id'], headers=AUTH).json
        self.assertEqual((secure['SecureBootEnable'], secure['SecureBootCurrentBoot']), (False, 'Disabled'))
        adapter.fault_cli(['secure-boot', 'System-1'])
        secure = self.app.get(s['SecureBoot']['@odata.id'], headers=AUTH).json
        self.assertEqual((secure['SecureBootEnable'], secure['SecureBootCurrentBoot']), (True, 'Enabled'))
        self.assertEqual(self.app.patch(s['SecureBoot']['@odata.id'], headers=AUTH, json={'SecureBootEnable': False}).status_code, 405)
        self.assertEqual(self.app.get(SYSTEM + '/VirtualMedia', headers=AUTH).status_code, 404)

    def test_2_two_nvme_drives_and_one_nic(self):
        storage = self.app.get(SYSTEM + '/Storage/1', headers=AUTH).json
        drives = [self.app.get(d['@odata.id'], headers=AUTH).json for d in storage['Drives']]
        self.assertEqual([(d['SerialNumber'], d['CapacityBytes']) for d in drives],
                         [('FLEETLAB-DISK-A', adapter.UEFI_DISK_BYTES), ('FLEETLAB-DECOY-A', adapter.DECOY_DISK_BYTES)])
        nics = self.app.get(self.system()['EthernetInterfaces']['@odata.id'], headers=AUTH).json['Members']
        self.assertEqual([self.app.get(n['@odata.id'], headers=AUTH).json['MACAddress'] for n in nics], ['52:54:00:77:01:0a'])

    def test_3_boot_patch_needs_the_current_etag(self):
        before = self.system()['@odata.etag']
        once = {'BootSourceOverrideEnabled': 'Once', 'BootSourceOverrideTarget': 'UefiHttp', 'BootSourceOverrideMode': 'UEFI', 'HttpBootUri': URI}
        self.assertEqual(self.patch(once, etag=False).status_code, 428)
        self.assertEqual(self.patch(once, etag='W/"boot-0"').status_code, 412)
        self.assertEqual(self.audit()[-1].get('precondition'), 'failed')
        self.assertEqual(self.system()['@odata.etag'], before)
        self.assertEqual(self.system()['Boot']['BootSourceOverrideEnabled'], 'Disabled')
        self.arm()
        after = self.system()
        self.assertNotEqual(after['@odata.etag'], before)
        self.assertEqual((after['Boot']['BootSourceOverrideEnabled'], after['Boot']['HttpBootUri']), ('Once', URI))
        # The ETag read before the change no longer matches.
        self.assertEqual(self.patch({'BootSourceOverrideEnabled': 'Disabled'}, etag=before).status_code, 412)
        # The audit names the URI by its digest only.
        armed = [e for e in self.audit() if e.get('effect') == 'patched'][-1]
        self.assertEqual(armed['boot']['uriSHA256'], hashlib.sha256(URI.encode()).hexdigest())
        self.assertNotIn(URI, (WORK / 'state' / 'audit.log').read_text())
        self.clear()

    def test_4_unsupported_boot_values_are_refused(self):
        for boot in ({'BootSourceOverrideTarget': 'Pxe', 'BootSourceOverrideEnabled': 'Once'},
                     {'BootSourceOverrideMode': 'Legacy'},
                     {'BootSourceOverrideEnabled': 'Continuous', 'BootSourceOverrideTarget': 'Hdd'},
                     {'BootSourceOverrideTarget': 'UefiHttp', 'BootSourceOverrideEnabled': 'Once'},
                     {'HttpBootUri': 'http://192.168.77.1/boot/v1/ipxe.efi'},
                     {'HttpBootUri': 'https://user:pw@192.168.77.1/x'},
                     {'BootSourceOverrideTarget': 'UefiHttp', 'Bogus': 1}):
            self.assertEqual(self.patch(boot).status_code, 400, boot)
        # The empty string clears the URI as null does.
        self.assertEqual(self.patch({'HttpBootUri': ''}).status_code, 200)
        self.assertEqual(self.system()['Boot']['HttpBootUri'], '')
        self.clear()

    def test_5_trust_store_get_post_delete(self):
        collection = SYSTEM + '/Boot/Certificates'
        self.assertEqual(self.app.get(collection).status_code, 401)
        for bad in ({'CertificateString': 'not a certificate'}, {'CertificateString': ROOT + ROOT}, {'CertificateString': ROOT, 'CertificateType': 'PKCS7'}, {}):
            self.assertEqual(self.app.post(collection, headers=AUTH, json=bad).status_code, 400, bad)
        member = self.enroll()
        self.assertEqual(self.audit()[-1]['certificateSHA256'], ROOT_SHA256)
        members = self.app.get(collection, headers=AUTH).json['Members']
        self.assertEqual([m['@odata.id'] for m in members], [member])
        doc = self.app.get(member, headers=AUTH).json
        self.assertEqual(hashlib.sha256(ssl.PEM_cert_to_DER_cert(doc['CertificateString'])).hexdigest(), ROOT_SHA256)
        self.assertEqual(doc['CertificateType'], 'PEM')
        self.assertEqual(self.app.delete(member, headers=AUTH).status_code, 204)
        self.assertEqual(self.app.get(collection, headers=AUTH).json['Members'], [])
        self.assertEqual(self.app.get(member, headers=AUTH).status_code, 404)

    def test_5b_trust_store_post_with_an_ami_owner_guid(self):
        collection = SYSTEM + '/Boot/Certificates'
        standard = {'CertificateString': ROOT, 'CertificateType': 'PEM'}
        owned = dict(standard, Oem={'Ami': {'OwnerGuid': 'BD3E4FBD-506A-4E41-9DB1-1E20ED75F321'}})
        for bad in ({'Ami': {}}, {'Ami': {'OwnerGuid': 'not-a-guid'}}, {'Ami': {'OwnerGuid': 7}}, {'Other': {}}, {'Ami': {'OwnerGuid': owned['Oem']['Ami']['OwnerGuid'], 'Extra': 1}}, 'x'):
            self.assertEqual(self.app.post(collection, headers=AUTH, json=dict(standard, Oem=bad)).status_code, 400, bad)
        # A BMC that takes the standard body also takes one with an owner.
        r = self.app.post(collection, headers=AUTH, json=owned)
        self.assertEqual((r.status_code, self.audit()[-1]['effect']), (201, 'added:owner-guid'))
        self.assertEqual(self.app.delete(r.headers['Location'], headers=AUTH).status_code, 204)
        # Under the fault, as on an AMI MegaRAC BMC, the standard body is
        # refused with PropertyMissing for the owner and nothing is enrolled.
        adapter.fault_cli(['require-owner-guid', 'System-1'])
        r = self.app.post(collection, headers=AUTH, json=standard)
        info = r.json['error']['@Message.ExtendedInfo'][0]
        self.assertEqual((r.status_code, info['MessageId'], info['MessageArgs']), (400, 'Base.1.12.PropertyMissing', ['#/Oem/Ami/OwnerGuid']))
        # The refusal is the body observed on the AMI BMC, byte for byte:
        # the file shipped beside the adapter, which a Go test holds equal
        # to the fixture the Go client's tests match against.
        fixture = pathlib.Path(adapter.__file__).resolve().parent / 'ami-owner-guid-missing.json'
        self.assertEqual(r.get_data(as_text=True), fixture.read_text().rstrip('\n'))
        self.assertEqual((r.json['error']['code'], r.headers['Server'], r.mimetype), ('Base.1.12.PropertyMissing', 'AMI MegaRAC Redfish Service', 'application/json'))
        self.assertEqual(self.audit()[-1]['effect'], 'refused:owner-guid-missing')
        self.assertEqual(self.app.get(collection, headers=AUTH).json['Members'], [])
        r = self.app.post(collection, headers=AUTH, json=owned)
        self.assertEqual(r.status_code, 201)
        # The accepted retry echoes the owner it was enrolled under, as the
        # member read does, and the collection has no Actions.
        self.assertEqual((r.json['CertificateType'], r.json['Oem']), ('PEM', {'Ami': {'OwnerGuid': 'BD3E4FBD-506A-4E41-9DB1-1E20ED75F321'}}))
        listed = self.app.get(collection, headers=AUTH).json
        self.assertEqual((listed['Members@odata.count'], 'Actions' in listed), (1, False))
        doc = self.app.get(r.headers['Location'], headers=AUTH).json
        self.assertEqual(doc['Oem'], {'Ami': {'OwnerGuid': 'BD3E4FBD-506A-4E41-9DB1-1E20ED75F321'}})
        self.assertEqual(hashlib.sha256(ssl.PEM_cert_to_DER_cert(doc['CertificateString'])).hexdigest(), ROOT_SHA256)
        # The fault holds until cleared.
        self.assertEqual(self.app.post(collection, headers=AUTH, json=standard).status_code, 400)
        self.assertEqual(self.app.delete(r.headers['Location'], headers=AUTH).status_code, 204)
        adapter.fault_cli(['clear'])
        self.assertEqual(self.app.post(collection, headers=AUTH, json=standard).status_code, 201)
        self.assertEqual(self.app.delete(self.app.get(collection, headers=AUTH).json['Members'][0]['@odata.id'], headers=AUTH).status_code, 204)

    def test_6_uefi_http_once_boots_the_uri_with_the_trust_store_then_is_consumed(self):
        member = self.enroll()
        self.arm()
        etag = self.system()['@odata.etag']
        self.assertEqual(self.reset('On'), 204)
        self.assertEqual(self.audit()[-1]['effect'], 'started:uefi-http')
        domain = virsh_state()['domains']['fleet-lab-target-a']
        self.assertEqual((domain['machine'], domain['starts'][-1]), ('q35', 'uefi'))
        target = self.targets['System-1']
        self.assertEqual(domain['nvram'], adapter.uefi_vars_path(target))
        self.assertIn('nvme,serial=FLEETLAB-DISK-A,drive=lab-disk,' + adapter.UEFI_NVME_ADDRESSES[0], domain['args'])
        self.assertIn('nvme,serial=FLEETLAB-DECOY-A,drive=lab-decoy,' + adapter.UEFI_NVME_ADDRESSES[1], domain['args'])
        self.assertIn('name=etc/edk2/https/cacerts,file=%s' % adapter.uefi_cacerts_path(target), domain['args'])
        vars_file = pathlib.Path(adapter.uefi_vars_path(target)).read_bytes()
        self.assertTrue(vars_file.startswith(b'ovmf-vars-template'))
        self.assertIn(b'BootNext=' + URI.encode(), vars_file)
        # The trust store reaches the firmware as an EFI signature list of
        # X.509 entries.
        esl = pathlib.Path(adapter.uefi_cacerts_path(target)).read_bytes()
        der = ssl.PEM_cert_to_DER_cert(ROOT)
        self.assertEqual(esl[:16], uuid.UUID('a5c059a1-94e4-4aa7-87b5-ab155c2bf072').bytes_le)
        self.assertEqual(struct.unpack('<III', esl[16:28]), (28 + 16 + len(der), 0, 16 + len(der)))
        self.assertEqual(esl[44:], der)
        # Consumed: Once turns Disabled, Target and URI stay, the ETag moves.
        s = self.system()
        self.assertEqual((s['PowerState'], s['Boot']['BootSourceOverrideEnabled'], s['Boot']['BootSourceOverrideTarget'], s['Boot']['HttpBootUri']),
                         ('On', 'Disabled', 'UefiHttp', URI))
        self.assertNotEqual(s['@odata.etag'], etag)
        # A boot from disk passes no trust store and leaves the VARS alone.
        self.reset('ForceOff')
        self.assertEqual(self.reset('On'), 204)
        self.assertEqual(self.audit()[-1]['effect'], 'started:uefi')
        self.assertFalse(any('cacerts' in a for a in virsh_state()['domains']['fleet-lab-target-a']['args']))
        self.assertEqual(pathlib.Path(adapter.uefi_vars_path(target)).read_bytes(), vars_file)
        self.app.delete(member, headers=AUTH)
        self.clear()

    def test_7_faults_withhold_the_trust_store_and_change_the_smbios_uuid(self):
        member = self.enroll()
        self.arm()
        adapter.fault_cli(['withhold-cacerts', 'System-1'])
        adapter.fault_cli(['smbios-uuid', 'System-1', '00000000-0000-4000-8000-0000000000a1'])
        self.assertEqual(self.reset('On'), 204)
        self.assertEqual(self.audit()[-1]['effect'], 'started:uefi-http:withheld-cacerts:smbios-uuid')
        target = self.targets['System-1']
        self.assertEqual(pathlib.Path(adapter.uefi_cacerts_path(target)).read_bytes(), b'')
        self.assertIn('type=1,uuid=00000000-0000-4000-8000-0000000000a1', virsh_state()['domains']['fleet-lab-target-a']['args'])
        # Both are one-shot.
        self.assertEqual(adapter.FaultFile(str(WORK / 'state')).read().get('withholdCACerts'), [])
        self.app.delete(member, headers=AUTH)
        self.clear()

    def test_7b_a_fault_sets_the_memory_of_one_boot(self):
        self.arm()
        adapter.fault_cli(['memory-mib', 'System-1', '2048'])
        self.assertEqual(self.reset('On'), 204)
        self.assertEqual(self.audit()[-1]['effect'], 'started:uefi-http:memory-mib')
        self.assertEqual(adapter.FaultFile(str(WORK / 'state')).read().get('memoryMiB'), [])
        target = self.targets['System-1']
        self.assertIn("<memory unit='MiB'>2048</memory>", adapter.uefi_domain_xml(target, memory_mib=2048))
        self.assertIn("<memory unit='MiB'>%d</memory>" % adapter.UEFI_MEMORY_MIB, adapter.uefi_domain_xml(target))
        self.clear()

    def test_8_a_failed_start_keeps_the_override_and_the_vars(self):
        self.arm()
        target = self.targets['System-1']
        before = pathlib.Path(adapter.uefi_vars_path(target)).read_bytes()
        os.environ['FAKE_VIRSH_FAIL_START'] = '1'
        try:
            self.assertEqual(self.app.post(SYSTEM + '/Actions/ComputerSystem.Reset', headers=AUTH, json={'ResetType': 'On'}).status_code, 503)
        finally:
            del os.environ['FAKE_VIRSH_FAIL_START']
        boot = self.system()['Boot']
        self.assertEqual((boot['BootSourceOverrideEnabled'], boot['BootSourceOverrideTarget'], boot['HttpBootUri']), ('Once', 'UefiHttp', URI))
        self.assertEqual(pathlib.Path(adapter.uefi_vars_path(target)).read_bytes(), before)
        self.clear()

    def test_9a_raw_devices_have_fixed_distinct_pci_addresses(self):
        for t in self.targets.values():
            for cacerts in (False, True):
                raw_device_addresses(self, adapter.uefi_domain_xml(t, cacerts=cacerts, smbios_uuid='00000000-0000-4000-8000-000000000001'))

    def test_9_domain_and_network_have_no_legacy_boot(self):
        target = self.targets['System-2']
        xml = adapter.uefi_domain_xml(target, cacerts=True)
        root = ElementTree.fromstring(xml)
        self.assertEqual(root.find('os/type').get('machine'), 'q35')
        self.assertEqual(root.find('os/loader').text, adapter.OVMF_CODE)
        self.assertIsNone(root.find('os/boot'))
        self.assertEqual(root.find('devices/serial/source').get('path'), target['console'])
        self.assertEqual(root.find('devices/interface/model').get('type'), 'virtio')
        self.assertNotIn('bootindex', xml)
        network = adapter.network_xml(self.targets, '10.96.0.80', 'static')
        self.assertIn("<host mac='52:54:00:77:01:0b' ip='192.168.77.11'/>", network)
        self.assertNotIn('bootp', network)
        self.assertIn("<dns enable='no'/>", network)
        with_dns = ElementTree.fromstring(adapter.network_xml(self.targets, '10.96.0.80', 'static', dns='10.96.0.10'))
        self.assertEqual(with_dns.find('dns').get('enable'), None)
        self.assertEqual(with_dns.find('dns/forwarder').get('addr'), '10.96.0.10')
        with self.assertRaises(ValueError):
            adapter.network_xml(self.targets, '10.96.0.80', 'static', dns="10.96.0.10'/><x a='")
        resolv = WORK / 'resolv.conf'
        resolv.write_text('search fleet-site.svc.cluster.local\nnameserver 10.96.0.10\noptions ndots:5\n')
        saved, adapter.TARGET_DNS = adapter.TARGET_DNS, 'pod'
        try:
            self.assertEqual(adapter.target_dns(str(resolv)), '10.96.0.10')
        finally:
            adapter.TARGET_DNS = saved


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
