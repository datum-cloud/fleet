#!/usr/bin/env python3
"""Lab-only hardware adapter for the DMTF Redfish Interface Emulator.

The unmodified upstream emulator (DMTF Redfish-Interface-Emulator 1.2.2,
BSD-3-Clause) serves the service root, Systems, Chassis, Managers, ActionInfo
and its own routing and serialization. Upstream keeps ComputerSystem.Reset and
PowerState purely in memory, rejects Boot in a System PATCH and enforces no
authentication. This module, loaded into the same Flask process, adds only:

  * HTTP Basic authentication against a mounted synthetic credential;
  * ComputerSystem.Reset (On, ForceOff, ForceRestart) applied to an exact
    persistent libvirt domain per System, and PowerState read from libvirt;
  * Boot source override (Pxe, Hdd or Cd, Once) persisted like BMC NVRAM and
    consumed when the domain is started;
  * a Storage collection with one Drive per System: the target's emulated
    NVMe drive, with its fixed serial number and size. The emulator's
    SimpleStorage reports only a capacity;
  * a firmware inventory (UpdateService and FirmwareInventory) from
    firmware.json, which upstream does not serve, so a commissioning plan's
    firmware baseline can be checked against the lab;
  * LastResetTime, persisted per System and moved forward each time a reset
    starts the domain, or, for a power-on that waits for media, when the
    reset is accepted;
  * VirtualMedia on each System: two CD devices with InsertMedia, which
    accepts the mount at once and then fetches the image over HTTPS,
    verifying the lab media service's CA, as a BMC does, and EjectMedia,
    persisted like BMC state; fetched media are attached to the domain as
    CD-ROMs, and a power-on waits for its System's fetches;
  * an append-only request audit log (no bodies, no credentials), each
    entry naming the client's User-Agent so a check can tell readers apart;
  * bounded, one-shot lab fault injection driven by a state file.

With FLEET_LAB_FIRMWARE=uefi (the https-install acceptance mode) each target
is instead a q35 machine on OVMF with Secure Boot off and its own VARS file,
and the adapter serves what a UEFI HTTPS boot needs from a BMC:

  * BootSourceOverrideMode UEFI with the targets None, Hdd and UefiHttp, an
    HttpBootUri, BootOrder and BootNext, and an @odata.etag that every Boot
    PATCH must name in If-Match (missing: 428, stale: 412);
  * Boot.Certificates, the HTTPS boot trust store, with GET, POST (one PEM
    certificate) and DELETE, passed to the firmware as an EFI signature list
    on fw_cfg etc/edk2/https/cacerts when a UefiHttp Once boot starts. A
    POST may name an owner in Oem.Ami.OwnerGuid, and under the lab fault
    require-owner-guid it must, as an AMI MegaRAC BMC demands: without one
    the BMC answers 400 with the exact body that BMC sent, code
    Base.1.12.PropertyMissing for #/Oem/Ami/OwnerGuid, and a certificate
    enrolled with an owner echoes it in Oem.Ami.OwnerGuid;
  * a read-only SecureBoot resource, Disabled unless a lab fault says Enabled;
  * a UefiHttp Once power-on writes the URI into the target's VARS as a
    one-time boot entry (virt-fw-vars --set-boot-uri, BootNext) and is then
    consumed: Enabled turns Disabled while Target and HttpBootUri stay, as a
    BMC leaves them;
  * two emulated NVMe drives with fixed serials, the target and a decoy;
  * one EthernetInterface carrying the target's MAC;
  * libvirt's DHCP with each target's static reservation and no boot options.

It serves no VirtualMedia in that mode and captures no console.

It is never part of Fleet's production code. It is the only component in
Redfish mode that talks to libvirt; provisioning workers have no libvirt
socket and reach the lab hardware only through Redfish.
"""
import base64
import datetime
import fcntl
import hashlib
import hmac
import ipaddress
import ssl
import json
import os
import re
import shutil
import struct
import subprocess
import sys
import tempfile
import threading
import time
import urllib.parse
import urllib.request
import uuid

UPSTREAM = os.environ.get('FLEET_BMC_UPSTREAM', '/opt/redfish-emulator')
CONFIG_DIR = os.environ.get('FLEET_BMC_CONFIG', '/etc/fleet-bmc')
STATE = os.environ.get('FLEET_BMC_STATE', '/var/lib/fleet-bmc')
CREDENTIALS = os.environ.get('FLEET_BMC_CREDENTIALS', '/etc/fleet-bmc-credentials')
LIBVIRT_URI = os.environ.get('FLEET_LIBVIRT_URI', 'qemu:///system?socket=/run/fleet-libvirt/libvirt-sock')
VIRSH = os.environ.get('FLEET_VIRSH', 'virsh')
PORT = int(os.environ.get('FLEET_BMC_PORT', '8443'))
# The lab BMC serves TLS with a key the harness generates per run, so Fleet
# workers reach it only over a connection pinned to that key.
TLS_DIR = os.environ.get('FLEET_BMC_TLS', '/etc/fleet-bmc-tls')
RESET_TYPES = ('On', 'ForceOff', 'ForceRestart')
BOOT_TARGETS = ('None', 'Pxe', 'Hdd', 'Cd')
# Virtual media: two CD devices per System, attached to the domain as IDE
# CD-ROMs in this order. Fetched media live on a volume the hypervisor also
# mounts at the same path.
MEDIA_DEVICES = (('CD1', 'hdc'), ('CD2', 'hdd'))
MEDIA_DIR = os.environ.get('FLEET_BMC_MEDIA', '/var/lib/fleet-lab-media')
MEDIA_CA = os.environ.get('FLEET_BMC_MEDIA_CA', '/etc/fleet-bmc-media-ca/ca.crt')
MEDIA_LIMIT = 1 << 30
# How long a deferred power-on waits for its System's media fetches. A target
# then boots with the media that arrived; one that boots without its medium
# sends no report, as behind a BMC that could not fetch it.
MEDIA_WAIT = int(os.environ.get('FLEET_BMC_MEDIA_WAIT', '600'))
BOOT_ENABLED = ('Disabled', 'Once')
# Every lab target has one 2 GiB disk (hack/local-vm/site-runtime creates it).
LAB_DISK_BYTES = 2 << 30
NETWORK = 'fleet-lab-pxe'
# The accelerator the lab targets run under, kvm or tcg. The site runtime that
# hosts libvirt publishes its own beside the socket; the adapter defines and
# starts a target only while the two agree, with no software fallback.
ACCEL = os.environ.get('FLEET_LAB_ACCEL', '')
RUNTIME_ACCELERATOR = os.environ.get('FLEET_LAB_RUNTIME_ACCELERATOR', '/run/fleet-libvirt/accelerator')
# Lab DHCP mode. static: libvirt's dnsmasq hands each target a fixed lease.
# synced: the network has no DHCP of its own, and the site's Kea, fed by
# Fleet's reservation feed, is the only DHCP server on the bridge.
LAB_DHCP = os.environ.get('FLEET_LAB_DHCP', 'static')
# Lab firmware. bios: the SeaBIOS targets every other mode uses. uefi: OVMF
# targets for the https-install acceptance mode.
FIRMWARE = os.environ.get('FLEET_LAB_FIRMWARE', 'bios')
# OVMF without Secure Boot. CODE is read by the hypervisor; the VARS template
# is copied by the adapter into a per-target VARS file on the volume both
# share.
OVMF_CODE = os.environ.get('FLEET_LAB_OVMF_CODE', '/usr/share/OVMF/OVMF_CODE_4M.fd')
OVMF_VARS = os.environ.get('FLEET_LAB_OVMF_VARS', '/usr/share/OVMF/OVMF_VARS_4M.fd')
UEFI_DIR = os.environ.get('FLEET_BMC_UEFI', os.path.join(MEDIA_DIR, 'uefi'))
VIRT_FW_VARS = os.environ.get('FLEET_VIRT_FW_VARS', '/opt/virt-firmware/bin/virt-fw-vars')
UEFI_TARGETS = ('None', 'Hdd', 'UefiHttp')
# The upstream DNS server for a UEFI target, so the installer can fetch the
# OS image from its public mirror through the bridge's NAT. libvirt's
# dnsmasq answers on the bridge address, hands that out with each lease and
# forwards to this server. pod: the first nameserver of this Pod's
# resolv.conf. Unset: the bridge serves no DNS.
TARGET_DNS = os.environ.get('FLEET_LAB_TARGET_DNS', '')
UEFI_DISK_BYTES = int(os.environ.get('FLEET_LAB_UEFI_DISK_BYTES', str(10 << 30)))
DECOY_DISK_BYTES = int(os.environ.get('FLEET_LAB_DECOY_DISK_BYTES', str(1 << 30)))
# The installer verifies the 3 GiB OS image in RAM before writing it, so a
# UEFI target needs the image plus its own working memory.
UEFI_MEMORY_MIB = int(os.environ.get('FLEET_LAB_UEFI_MEMORY_MIB', '5120'))
# The adapter does not parse the firmware's VARS, so it reports fixed boot
# entries. The worker records BootOrder and BootNext and never compares them.
UEFI_BOOT_ORDER = ['Boot0001', 'Boot0002', 'Boot0000']
BOOT_CERTIFICATE_LIMIT = 8
EFI_CERT_X509 = uuid.UUID('a5c059a1-94e4-4aa7-87b5-ab155c2bf072').bytes_le
LAB_SIGNATURE_OWNER = uuid.UUID('6c6b8d3e-5f1a-4f0e-9d2c-466c65657442').bytes_le
LOCK = threading.RLock()


def now():
    return datetime.datetime.now(datetime.timezone.utc).isoformat()


def atomic_write(path, value):
    fd, tmp = tempfile.mkstemp(dir=os.path.dirname(path), prefix='.tmp-')
    with os.fdopen(fd, 'w') as f:
        json.dump(value, f, indent=2, sort_keys=True)
        f.flush()
        os.fsync(f.fileno())
    os.replace(tmp, path)
    d = os.open(os.path.dirname(path), os.O_RDONLY)
    try:
        os.fsync(d)
    finally:
        os.close(d)


def read_json(path, default):
    try:
        with open(path) as f:
            return json.load(f)
    except FileNotFoundError:
        return default


class FaultFile:
    """One-shot lab faults, shared with the fault CLI through an flock."""

    def __init__(self, state):
        self.path = os.path.join(state, 'faults.json')
        self.lock = os.path.join(state, 'faults.lock')

    def update(self, fn):
        with open(self.lock, 'a') as l:
            fcntl.flock(l, fcntl.LOCK_EX)
            value = read_json(self.path, {})
            result = fn(value)
            atomic_write(self.path, value)
            return result

    def read(self):
        return read_json(self.path, {})


def virsh(*args, input=None):
    try:
        r = subprocess.run([VIRSH, '--connect', LIBVIRT_URI, *args], input=input, text=True, capture_output=True, timeout=180)
    except subprocess.TimeoutExpired:
        raise LibvirtError('virsh %s timed out' % args[0])
    if r.returncode:
        raise LibvirtError('virsh %s failed: %s' % (args[0], r.stderr.strip()[-300:]))
    return r.stdout.strip()


class LibvirtError(Exception):
    pass


def require_accelerator():
    if ACCEL not in ('kvm', 'tcg'):
        raise LibvirtError('FLEET_LAB_ACCEL must be kvm or tcg')
    try:
        published = open(RUNTIME_ACCELERATOR).read().strip()
    except OSError:
        published = ''
    if published != ACCEL:
        raise LibvirtError('the site runtime publishes accelerator %r, not %r' % (published, ACCEL))


def media_xml(media):
    # Only a medium fetched in full is attached.
    return ''.join("<disk type='file' device='cdrom'><driver name='qemu' type='raw'/><source file='%s'/><target dev='%s' bus='ide'/><readonly/></disk>"
                   % (media[dev]['file'], target) for dev, target in MEDIA_DEVICES if media.get(dev, {}).get('Inserted') and media[dev].get('file'))


def domain_xml(t, boot, media=None):
    # Persistent lab target: fixed UUID, MAC, disk and console. Only the boot
    # device changes, from the Redfish boot override at power-on. The disk is
    # an emulated NVMe drive with the target's fixed serial number, attached
    # with QEMU arguments because this libvirt has no NVMe disk bus, so libvirt
    # neither labels nor chowns the disk file: the lab's libvirt runs QEMU as
    # root with no security driver. libvirt 9.0 emits -boot strict=on and gives
    # the NIC boot index 1 for a network boot; the drive's boot index 2 keeps it
    # bootable in both modes. QEMU creates a raw -device before the devices
    # libvirt defines, so a raw device without an address takes the first free
    # slot and the device libvirt pinned there cannot start: every raw device
    # has a fixed address above the slots libvirt fills.
    return ("<domain type='" + ('kvm' if ACCEL == 'kvm' else 'qemu') + "' xmlns:qemu='http://libvirt.org/schemas/domain/qemu/1.0'><name>{domain}</name><uuid>{uuid}</uuid><memory unit='MiB'>2048</memory><vcpu>2</vcpu>"
            "<cpu><topology sockets='1' cores='2' threads='1'/></cpu><features><acpi/><apic/></features>"
            "<os><type arch='x86_64' machine='pc'>hvm</type><boot dev='{boot}'/></os>"
            "<on_poweroff>destroy</on_poweroff><on_reboot>destroy</on_reboot><on_crash>destroy</on_crash>"
            "<devices><emulator>/usr/bin/qemu-system-x86_64</emulator>"
            "<interface type='network'><source network='" + NETWORK + "'/><mac address='{mac}'/><model type='e1000'/></interface>"
            "<serial type='file'><source path='{console}' append='on'/><target port='0'/></serial>"
            + media_xml(media or {}).replace('{', '{{').replace('}', '}}') +
            "</devices><qemu:commandline>"
            "<qemu:arg value='-drive'/><qemu:arg value='file={disk},if=none,id=lab-disk,format=raw,discard=unmap,detect-zeroes=unmap'/>"
            "<qemu:arg value='-device'/><qemu:arg value='nvme,serial={diskSerial},drive=lab-disk,bootindex=2," + BIOS_NVME_ADDRESS + "'/>"
            "</qemu:commandline></domain>").format(boot=boot, **t)


# The PCI addresses of the raw NVMe devices. libvirt fills the low slots: on
# the pc machine the NIC and the balloon from slot 2, on q35 its PCIe root
# ports from slot 1. q35 keeps slot 0x1f for its ICH9 functions.
BIOS_NVME_ADDRESS = 'bus=pci.0,addr=0x1e'
UEFI_NVME_ADDRESSES = ('bus=pcie.0,addr=0x10', 'bus=pcie.0,addr=0x11')


def uefi_vars_path(t):
    return os.path.join(UEFI_DIR, t['domain'] + '-VARS.fd')


def uefi_cacerts_path(t):
    return os.path.join(UEFI_DIR, t['domain'] + '-cacerts.esl')


def uefi_domain_xml(t, cacerts=False, smbios_uuid=None):
    """A q35 OVMF target without Secure Boot: its own VARS file, a virtio NIC
    and two emulated NVMe drives, the target and the decoy. No boot order is
    set, so the firmware follows the VARS file. The HTTPS boot trust store is
    passed on fw_cfg only for a UefiHttp boot."""
    args = ['-drive', 'file=%s,if=none,id=lab-disk,format=raw,discard=unmap,detect-zeroes=unmap' % t['uefiDisk'],
            '-device', 'nvme,serial=%s,drive=lab-disk,%s' % (t['diskSerial'], UEFI_NVME_ADDRESSES[0]),
            '-drive', 'file=%s,if=none,id=lab-decoy,format=raw' % t['decoyDisk'],
            '-device', 'nvme,serial=%s,drive=lab-decoy,%s' % (t['decoySerial'], UEFI_NVME_ADDRESSES[1])]
    if cacerts:
        args += ['-fw_cfg', 'name=etc/edk2/https/cacerts,file=%s' % uefi_cacerts_path(t)]
    if smbios_uuid:
        args += ['-smbios', 'type=1,uuid=%s' % smbios_uuid]
    return ("<domain type='" + ('kvm' if ACCEL == 'kvm' else 'qemu') + "' xmlns:qemu='http://libvirt.org/schemas/domain/qemu/1.0'>"
            "<name>%s</name><uuid>%s</uuid><memory unit='MiB'>" + str(UEFI_MEMORY_MIB) + "</memory><vcpu>2</vcpu>"
            "<cpu><topology sockets='1' cores='2' threads='1'/></cpu><features><acpi/><apic/></features>"
            "<os><type arch='x86_64' machine='q35'>hvm</type><loader readonly='yes' type='pflash'>%s</loader><nvram>%s</nvram></os>"
            "<on_poweroff>destroy</on_poweroff><on_reboot>restart</on_reboot><on_crash>destroy</on_crash>"
            "<devices><emulator>/usr/bin/qemu-system-x86_64</emulator>"
            "<interface type='network'><source network='" + NETWORK + "'/><mac address='%s'/><model type='virtio'/></interface>"
            "<serial type='file'><source path='%s' append='on'/><target port='0'/></serial>"
            "</devices><qemu:commandline>%s</qemu:commandline></domain>") % (
                t['domain'], t['uuid'], OVMF_CODE, uefi_vars_path(t), t['mac'], t['console'], ''.join("<qemu:arg value='%s'/>" % a for a in args))


def signature_list(ders):
    """An EFI signature list holding each DER certificate as an X.509
    signature, the form OVMF reads from etc/edk2/https/cacerts."""
    out = b''
    for der in ders:
        size = 16 + len(der)
        out += EFI_CERT_X509 + struct.pack('<III', 28 + size, 0, size) + LAB_SIGNATURE_OWNER + der
    return out


def one_pem_certificate(text):
    """The DER bytes of exactly one PEM certificate, or ValueError."""
    if not isinstance(text, str) or len(text) > 16384 or text.count('-----BEGIN CERTIFICATE-----') != 1:
        raise ValueError('one PEM certificate is required')
    der = ssl.PEM_cert_to_DER_cert(text.strip())
    if not der:
        raise ValueError('the certificate is empty')
    return der


def https_uri(value):
    """Whether value is an HTTPS URI a firmware boot entry can carry."""
    if not isinstance(value, str) or len(value) > 2048 or any(c <= ' ' or c > '~' for c in value):
        return False
    u = urllib.parse.urlsplit(value)
    return u.scheme == 'https' and bool(u.hostname) and not u.username and not u.password and not u.fragment


def target_dns(resolv='/etc/resolv.conf'):
    if TARGET_DNS != 'pod':
        return TARGET_DNS
    with open(resolv) as f:
        for line in f:
            fields = line.split()
            if len(fields) >= 2 and fields[0] == 'nameserver':
                return str(ipaddress.IPv4Address(fields[1]))
    raise ValueError(resolv + ' names no IPv4 nameserver')


def network_xml(targets, boot_ip, dhcp=None, dns=None):
    dns = target_dns() if dns is None and FIRMWARE == 'uefi' else dns
    resolver = ("<dns><forwarder addr='%s'/></dns>" % ipaddress.IPv4Address(dns)) if dns else "<dns enable='no'/>"
    head = ("<network><name>" + NETWORK + "</name><forward mode='nat'/><bridge name='fleetpxe0' stp='off' delay='0'/>" + resolver +
            "<ip address='192.168.77.1' netmask='255.255.255.0'>")
    if (dhcp or LAB_DHCP) == 'synced':
        return head + "</ip></network>"
    if (dhcp or LAB_DHCP) != 'static':
        raise ValueError('FLEET_LAB_DHCP must be static or synced')
    hosts = ''.join("<host mac='%s' ip='%s'/>" % (t['mac'], t['ip']) for t in targets.values())
    ips = sorted(t['ip'] for t in targets.values())
    if FIRMWARE == 'uefi':
        # Addresses only: a UEFI HTTPS boot takes its URI from the boot
        # entry, never from DHCP.
        return head + "<dhcp><range start='%s' end='%s'/>%s</dhcp></ip></network>" % (ips[0], ips[-1], hosts)
    return head + ("<dhcp><range start='%s' end='%s'/>%s"
                   "<bootp file='http://%s:8080/pxe/boot.ipxe'/></dhcp></ip></network>") % (ips[0], ips[-1], hosts, boot_ip)


class Lab:
    """Exact System -> persistent libvirt domain mapping and BMC NVRAM."""

    def __init__(self, targets, state, boot_ip):
        self.targets, self.state, self.boot_ip = targets, state, boot_ip
        self.nvram_path = os.path.join(state, 'nvram.json')
        self.nvram = read_json(self.nvram_path, {})
        self.media_path = os.path.join(state, 'media.json')
        self.media = read_json(self.media_path, {})
        self.certificates_path = os.path.join(state, 'boot-certificates.json')
        self.certificates = read_json(self.certificates_path, {})
        for sid in targets:
            if FIRMWARE == 'uefi':
                self.nvram.setdefault(sid, {'BootSourceOverrideEnabled': 'Disabled', 'BootSourceOverrideTarget': 'None',
                                            'BootSourceOverrideMode': 'UEFI', 'HttpBootUri': None, 'generation': 1})
                self.certificates.setdefault(sid, {'next': 1, 'members': {}})
            self.nvram.setdefault(sid, {'BootSourceOverrideEnabled': 'Disabled', 'BootSourceOverrideTarget': 'None'})
            for dev, _ in MEDIA_DEVICES:
                self.media.setdefault(sid, {}).setdefault(dev, {'Inserted': False, 'Image': None, 'file': None})
        atomic_write(self.nvram_path, self.nvram)
        atomic_write(self.media_path, self.media)
        atomic_write(self.certificates_path, self.certificates)
        self.reset_path = os.path.join(state, 'last-reset.json')
        self.last_reset = read_json(self.reset_path, {})
        # A real BMC reports a reset time from its first read, so a restart
        # always has a baseline to move past.
        for sid in targets:
            self.last_reset.setdefault(sid, now())
        atomic_write(self.reset_path, self.last_reset)
        # In-flight media fetches by (System, device), and power-ons that wait
        # for them, by System. Neither survives a restart: a medium whose
        # fetch a restart interrupted stays inserted but is never attached,
        # and its partial file is swept with every other file no state names.
        self.fetches, self.pending = {}, {}
        kept = {d.get('file') for devices in self.media.values() for d in devices.values()}
        if os.path.isdir(MEDIA_DIR):
            for name in os.listdir(MEDIA_DIR):
                path = os.path.join(MEDIA_DIR, name)
                if path not in kept and os.path.isfile(path):
                    os.remove(path)

    def ensure(self, sid):
        """Define lost libvirt objects (the runtime Pod's libvirt config is not durable)."""
        t = self.targets[sid]
        require_accelerator()
        try:
            info = virsh('net-info', NETWORK)
            if not re.search(r'^Active:\s+yes', info, re.M):
                virsh('net-start', NETWORK)
        except LibvirtError:
            virsh('net-define', '/dev/stdin', input=network_xml(self.targets, self.boot_ip))
            virsh('net-start', NETWORK)
        try:
            uuid = virsh('domuuid', t['domain'])
        except LibvirtError:
            if FIRMWARE == 'uefi':
                self.ensure_vars(t)
            virsh('define', '/dev/stdin', input=uefi_domain_xml(t) if FIRMWARE == 'uefi' else domain_xml(t, 'hd'))
            uuid = virsh('domuuid', t['domain'])
        if uuid != t['uuid']:
            raise LibvirtError('lab domain identity changed; refusing to control it')

    def power(self, sid):
        if sid in self.pending:
            # Powered on, waiting for its media: the firmware has not booted.
            return 'On'
        state = virsh('domstate', self.targets[sid]['domain'])
        if state in ('running', 'paused', 'idle', 'blocked'):
            return 'On'
        if state == 'in shutdown':
            return 'PoweringOff'
        return 'Off'

    def save(self):
        atomic_write(self.nvram_path, self.nvram)
        atomic_write(self.media_path, self.media)

    def fetching(self, sid):
        return any(s == sid and fetch.is_alive() for (s, _), fetch in self.fetches.items())

    def fetch_medium(self, sid, dev, insert, url, path, fault, stray):
        """Start fetching an accepted medium in the background, then apply the
        lab fault its insert took. The medium is attached only once fetched in
        full and still the one inserted. Called under LOCK."""
        def run():
            outcome = {}
            try:
                outcome['bytes'] = fetch(url, path)
                applied = {'corrupt-config-token': lambda: corrupt_token(path), 'add-config-download': lambda: add_download(path),
                           'add-stray-source': lambda: add_stray_source(path, stray['address'])}.get(fault, lambda: True)()
                if not applied:
                    raise ValueError('the medium did not take the lab fault')
            except Exception as e:  # noqa: BLE001  the class of failure only, never the URL
                outcome = {'fetchError': type(e).__name__}
                print('fleet-lab-adapter: %s %s fetch failed: %s' % (sid, dev, type(e).__name__), file=sys.stderr, flush=True)
            with LOCK:
                current = self.media[sid][dev]
                if current.get('insert') != insert or 'fetchError' in outcome:
                    # Ejected or replaced while it was fetched, or not fetched.
                    remove(path)
                if current.get('insert') == insert:
                    current.update(outcome, file=None if 'fetchError' in outcome else path)
                    self.save()
        thread = threading.Thread(target=run, daemon=True)
        self.fetches[(sid, dev)] = thread
        thread.start()

    def defer_power_on(self, sid):
        """Power on once the System's media fetches end, within MEDIA_WAIT, as a
        server whose firmware waits for its virtual media. Called under LOCK;
        a ForceOff in the meantime cancels it. The reset time is the time the
        reset was accepted, as a BMC reports it, not the later start. A start
        that fails leaves the System Off and its boot override unconsumed.
        Returns the boot device the override selects when the reset is
        accepted; the device actually started is logged."""
        token = os.urandom(8).hex()
        self.stamp_reset(sid)
        self.pending[sid] = token

        def run():
            # Every fetch of the System counts, including one that starts
            # while this waits; each check is under LOCK.
            deadline = time.monotonic() + MEDIA_WAIT
            while True:
                with LOCK:
                    if self.pending.get(sid) != token:
                        return
                    waiting = [f for (s, _), f in self.fetches.items() if s == sid and f.is_alive()]
                    if not waiting or time.monotonic() >= deadline:
                        del self.pending[sid]
                        try:
                            boot = self.power_on(sid, stamp=False)
                            print('fleet-lab-adapter: %s deferred power-on started:%s' % (sid, boot), file=sys.stderr, flush=True)
                        except Exception as e:  # noqa: BLE001  the System stays Off
                            print('fleet-lab-adapter: %s deferred power-on failed: %s' % (sid, type(e).__name__), file=sys.stderr, flush=True)
                        return
                waiting[0].join(max(0, min(1, deadline - time.monotonic())))
        threading.Thread(target=run, daemon=True).start()
        override = self.nvram[sid]
        if override['BootSourceOverrideEnabled'] == 'Once' and override['BootSourceOverrideTarget'] in ('Pxe', 'Hdd', 'Cd'):
            return {'Pxe': 'network', 'Hdd': 'hd', 'Cd': 'cdrom'}[override['BootSourceOverrideTarget']]
        return 'hd'

    def stamp_reset(self, sid):
        # The System came out of a reset now, as a BMC reports it.
        self.last_reset[sid] = now()
        atomic_write(self.reset_path, self.last_reset)

    def ensure_vars(self, t):
        """The target's own VARS file, from the OVMF template, kept across
        power cycles like a server's NVRAM."""
        path = uefi_vars_path(t)
        if not os.path.exists(path):
            os.makedirs(UEFI_DIR, exist_ok=True)
            shutil.copyfile(OVMF_VARS, path + '.tmp')
            os.replace(path + '.tmp', path)
        return path

    def bump(self, sid):
        """A new ETag for the System's boot settings. Called under LOCK."""
        self.nvram[sid]['generation'] = self.nvram[sid].get('generation', 0) + 1

    def save_certificates(self):
        atomic_write(self.certificates_path, self.certificates)

    def power_on_uefi(self, sid, stamp, faults):
        """Start an OVMF target. A UefiHttp Once override writes its URI into
        the VARS file as a one-time boot entry and passes the trust store;
        a Hdd Once override boots the VARS file's own order. Either Once is
        then consumed. A start that fails restores the VARS file and the
        override."""
        t = self.targets[sid]
        override = dict(self.nvram[sid])
        once = override['BootSourceOverrideEnabled'] == 'Once' and override['BootSourceOverrideTarget'] in ('Hdd', 'UefiHttp')
        http = once and override['BootSourceOverrideTarget'] == 'UefiHttp'
        path = self.ensure_vars(t)
        backup = path + '.before-boot'
        shutil.copyfile(path, backup)
        withheld = smbios = None
        try:
            if http:
                subprocess.run([VIRT_FW_VARS, '--inplace', path, '--set-boot-uri', override['HttpBootUri']], check=True, capture_output=True, timeout=60)
                withheld = faults('withholdCACerts', lambda f: f.get('system') == sid)
                ders = [] if withheld else [ssl.PEM_cert_to_DER_cert(pem) for pem in self.certificates[sid]['members'].values()]
                with open(uefi_cacerts_path(t), 'wb') as f:
                    f.write(signature_list(ders))
            smbios = faults('smbiosUUID', lambda f: f.get('system') == sid)
            if once:
                # Consumed by this boot, persisted before start, like NVRAM.
                # Target and HttpBootUri stay, as a BMC leaves them.
                self.nvram[sid]['BootSourceOverrideEnabled'] = 'Disabled'
                self.bump(sid)
                self.save()
            virsh('define', '/dev/stdin', input=uefi_domain_xml(t, cacerts=http, smbios_uuid=smbios and smbios['uuid']))
            virsh('start', t['domain'])
        except Exception:
            # Nothing booted, so nothing consumed the override or the entry.
            os.replace(backup, path)
            self.nvram[sid] = dict(override, generation=self.nvram[sid].get('generation', 0) + 1)
            self.save()
            raise
        os.remove(backup)
        if stamp:
            self.stamp_reset(sid)
        boot = 'uefi-http' if http else 'uefi'
        if withheld:
            boot += ':withheld-cacerts'
        if smbios:
            boot += ':smbios-uuid'
        return boot

    def power_on(self, sid, stamp=True, faults=None):
        # Before any override is consumed: a target never starts under
        # another accelerator than the runtime's.
        require_accelerator()
        if FIRMWARE == 'uefi':
            return self.power_on_uefi(sid, stamp, faults or (lambda kind, match: None))
        t, boot = self.targets[sid], 'hd'
        override = self.nvram[sid]
        if override['BootSourceOverrideEnabled'] == 'Once' and override['BootSourceOverrideTarget'] in ('Pxe', 'Hdd', 'Cd'):
            boot = {'Pxe': 'network', 'Hdd': 'hd', 'Cd': 'cdrom'}[override['BootSourceOverrideTarget']]
            # Once is consumed by this boot. Persisted before start, like NVRAM.
            self.nvram[sid] = {'BootSourceOverrideEnabled': 'Disabled', 'BootSourceOverrideTarget': 'None'}
            self.save()
        try:
            virsh('define', '/dev/stdin', input=domain_xml(t, boot, self.media[sid]))
            virsh('start', t['domain'])
        except Exception:
            # Nothing booted, so nothing consumed the override.
            self.nvram[sid] = override
            self.save()
            raise
        if stamp:
            self.stamp_reset(sid)
        return boot


def client(user_agent):
    """The User-Agent as the audit records it: printable ASCII, at most 128
    characters. It identifies a reader; it is not a credential."""
    return ''.join(c for c in user_agent if ' ' <= c <= '~')[:128]


def remove(path):
    for p in (path, path + '.part'):
        try:
            os.remove(p)
        except FileNotFoundError:
            pass


def corrupt_token(path):
    """Replace a config medium's report token with another value of the
    same shape, in place. Returns False for any other medium."""
    with open(path, 'r+b') as f:
        data = f.read()
        m = re.search(rb'\ntoken=([0-9a-f]{64})\n', data)
        if not data.startswith(b'FLEET-CONFIG-V1') or not m:
            return False
        other = hashlib.sha256(m.group(1)).hexdigest().encode()
        f.seek(0)
        f.write(data[:m.start(1)] + other + data[m.end(1):])
    return True


def add_stray_source(path, address):
    """Add a stray source to a config medium, in place, within its padded
    size: the installed OS then posts its report, with the right token, from
    that address first. Returns False for any other medium."""
    if not re.fullmatch(r'[0-9]{1,3}(\.[0-9]{1,3}){3}', address):
        return False
    with open(path, 'r+b') as f:
        data = f.read()
        if not data.startswith(b'FLEET-CONFIG-V1') or b'\nend\n' not in data:
            return False
        text = data.rstrip(b'\x00').replace(b'\nend\n', b'\nstraysource=' + address.encode() + b'\nend\n')
        if len(text) > len(data):
            return False
        f.seek(0)
        f.write(text.ljust(len(data), b'\x00'))
    return True


def add_download(path):
    """Add a download line the operation never pinned to a config medium,
    in place, within its padded size. Returns False for any other medium."""
    with open(path, 'r+b') as f:
        data = f.read()
        if not data.startswith(b'FLEET-CONFIG-V1') or b'\nend\n' not in data:
            return False
        line = b'download=extension registry.example/extension@sha256:' + hashlib.sha256(b'unpinned').hexdigest().encode() + b'\n'
        text = data.rstrip(b'\x00').replace(b'\nend\n', b'\n' + line + b'end\n')
        if len(text) > len(data):
            return False
        f.seek(0)
        f.write(text.ljust(len(data), b'\x00'))
    return True


class NoRedirect(urllib.request.HTTPRedirectHandler):
    """Refuse every redirect: the response then fails the fetch."""

    def redirect_request(self, *args, **kwargs):
        return None


def fetch(url, path):
    """Fetch a medium the way a BMC does: HTTPS only, to a literal IPv4
    endpoint, verifying the lab media service's certificate. Returns the
    byte count."""
    u = urllib.parse.urlsplit(url)
    if u.scheme != 'https' or u.username or u.password or u.query or u.fragment:
        raise ValueError('media must be fetched over HTTPS without credentials or a query')
    ipaddress.IPv4Address(u.hostname)
    context = ssl.create_default_context(cafile=MEDIA_CA)
    # No proxy, and no redirect, which could lead away from HTTPS to the
    # literal address.
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), urllib.request.HTTPSHandler(context=context), NoRedirect())
    tmp = path + '.part'
    with opener.open(url, timeout=25) as r, open(tmp, 'wb') as f:
        n = 0
        while True:
            chunk = r.read(1 << 20)
            if not chunk:
                break
            n += len(chunk)
            if n > MEDIA_LIMIT:
                raise ValueError('medium exceeds the size bound')
            f.write(chunk)
        f.flush()
        os.fsync(f.fileno())
    os.replace(tmp, path)
    return n


# The answer an MSI CX171-S4056's AMI MegaRAC BMC gave, with HTTP 400, to a
# boot certificate POST that carried no owner GUID, byte for byte. The Go
# tests keep the same body in internal/redfish/testdata, and the self-test
# compares the two.
AMI_SERVER = 'AMI MegaRAC Redfish Service'
AMI_OWNER_GUID_MISSING = (
    '{"error":{"@Message.ExtendedInfo":[{"@odata.type":"#Message.v1_0_8.Message",'
    '"Message":"The property #/Oem/Ami/OwnerGuid is a required property and must be included in the request.",'
    '"MessageArgs":["#/Oem/Ami/OwnerGuid"],"MessageId":"Base.1.12.PropertyMissing","RelatedProperties":["/Oem/Ami/OwnerGuid"],'
    '"Resolution":"Ensure that the property is in the request body and has a valid value and resubmit the request if the operation failed.",'
    '"Severity":"Warning"}],"code":"Base.1.12.PropertyMissing",'
    '"message":"The property #/Oem/Ami/OwnerGuid is a required property and must be included in the request."}}')


def owner_guid(body):
    """The Oem.Ami.OwnerGuid a certificate POST names, None when it names no
    Oem, or ValueError for any other Oem content."""
    if 'Oem' not in body:
        return None
    oem = body['Oem']
    if not isinstance(oem, dict) or set(oem) != {'Ami'} or not isinstance(oem['Ami'], dict) or set(oem['Ami']) != {'OwnerGuid'} or not isinstance(oem['Ami']['OwnerGuid'], str):
        raise ValueError('Oem holds only Ami.OwnerGuid')
    return str(uuid.UUID(oem['Ami']['OwnerGuid']))


def error(status, message):
    return {'error': {'code': 'Base.1.0.GeneralError', 'message': message}}, status


def challenge():
    body, status = error(401, 'authentication required')
    return body, status, {'WWW-Authenticate': 'Basic realm="fleet-lab-bmc"'}


def create_app(targets, state, credentials, boot_ip):
    os.makedirs(state, exist_ok=True)
    os.chdir(CONFIG_DIR)
    sys.path.insert(0, UPSTREAM)
    import logging
    import g  # upstream module: Flask app and flask_restful API
    import emulator  # noqa: F401  upstream: loads resources and runs infragen populate on import
    from api_emulator.redfish import ComputerSystem_api as cs
    from api_emulator.redfish import ResetActionInfo_api as rai
    from flask import g as request_context, request
    logging.getLogger().setLevel(logging.WARNING)
    lab = Lab(targets, state, boot_ip)
    faults = FaultFile(state)
    audit_path = os.path.join(state, 'audit.log')

    def publish(sid, power=None):
        m = cs.members[sid]
        current = faults.read()
        # Lab fault: the BMC reports another server, as after a board swap.
        m['UUID'] = current.get('swapIdentity', {}).get(sid, targets[sid]['uuid'])
        # The serial the target's synthetic Device records, so commissioning
        # can match the chassis to the Device.
        m['SerialNumber'] = targets[sid]['serial']
        m['Name'] = targets[sid]['name']
        m['Manufacturer'] = 'DMTF Redfish Interface Emulator (Fleet lab adapter)'
        m['Model'] = 'libvirt/QEMU lab target'
        if FIRMWARE == 'uefi':
            system = '/redfish/v1/Systems/' + sid
            boot = {k: v for k, v in lab.nvram[sid].items() if k != 'generation'}
            m['Boot'] = dict(boot, BootOrder=list(UEFI_BOOT_ORDER), BootNext='', Certificates={'@odata.id': system + '/Boot/Certificates'}, **{
                'BootSourceOverrideTarget@Redfish.AllowableValues': list(UEFI_TARGETS),
                'BootSourceOverrideEnabled@Redfish.AllowableValues': list(BOOT_ENABLED)})
            m['@odata.etag'] = boot_etag(sid)
            m['SecureBoot'] = {'@odata.id': system + '/SecureBoot'}
            m['EthernetInterfaces'] = {'@odata.id': system + '/EthernetInterfaces'}
            m.pop('VirtualMedia', None)
        else:
            m['VirtualMedia'] = {'@odata.id': '/redfish/v1/Systems/%s/VirtualMedia' % sid}
            m['Boot'] = dict(lab.nvram[sid], BootSourceOverrideMode='Legacy', **{
                'BootSourceOverrideTarget@Redfish.AllowableValues': list(BOOT_TARGETS),
                'BootSourceOverrideEnabled@Redfish.AllowableValues': list(BOOT_ENABLED)})
        m['Storage'] = {'@odata.id': '/redfish/v1/Systems/%s/Storage' % sid}
        if power:
            m['PowerState'] = power
        if sid in lab.last_reset and sid not in current.get('hideResetTime', []):
            m['LastResetTime'] = lab.last_reset[sid]
        else:
            m.pop('LastResetTime', None)
        hidden = set(current.get('hideResetTypes', []))
        rai.members[sid]['Parameters'][0]['AllowableValues'] = [v for v in RESET_TYPES if v not in hidden]

    def boot_etag(sid):
        return 'W/"boot-%d"' % lab.nvram[sid].get('generation', 0)

    for sid in targets:
        if sid not in cs.members or sid not in rai.members:
            raise SystemExit('populate did not create lab System ' + sid)
        publish(sid, 'Off')

    def authorized():
        header = request.headers.get('Authorization', '')
        if not header.startswith('Basic '):
            return False
        try:
            user, _, password = base64.b64decode(header[6:], validate=True).decode().partition(':')
        except ValueError:
            return False
        with open(os.path.join(credentials, 'username')) as f:
            want_user = f.read().strip()
        with open(os.path.join(credentials, 'password')) as f:
            want_password = f.read().strip()
        return hmac.compare_digest(user.encode(), want_user.encode()) & hmac.compare_digest(password.encode(), want_password.encode())

    def take(kind, match=None):
        def fn(value):
            if kind == 'rejectAuth':
                if value.get('rejectAuth', 0) > 0:
                    value['rejectAuth'] -= 1
                    return True
                return False
            for i, f in enumerate(value.get(kind, [])):
                if match(f):
                    if f.get('skip', 0) > 0:
                        f['skip'] -= 1  # let this matching request through unfaulted
                        return None
                    return value[kind].pop(i)
            return None
        return faults.update(fn)

    firmware = load_firmware()
    inventory = '/redfish/v1/UpdateService/FirmwareInventory'
    firmware_docs = {
        '/redfish/v1/UpdateService': {'@odata.id': '/redfish/v1/UpdateService', '@odata.type': '#UpdateService.v1_11_0.UpdateService',
                                      'Id': 'UpdateService', 'Name': 'Update Service', 'FirmwareInventory': {'@odata.id': inventory}},
        inventory: {'@odata.id': inventory, '@odata.type': '#SoftwareInventoryCollection.SoftwareInventoryCollection', 'Name': 'Firmware Inventory',
                    'Members@odata.count': len(firmware), 'Members': [{'@odata.id': inventory + '/' + f['Id']} for f in firmware]},
    }
    for f in firmware:
        firmware_docs[inventory + '/' + f['Id']] = dict(f, **{'@odata.id': inventory + '/' + f['Id'], '@odata.type': '#SoftwareInventory.v1_10_0.SoftwareInventory',
                                                              'Status': {'State': 'Enabled', 'Health': 'OK'}, 'Updateable': False})

    @g.app.before_request
    def guard():
        request_context.principal, request_context.detail = 'anonymous', {}
        path = request.path.rstrip('/') or '/'
        if path in ('/redfish', '/redfish/v1') and request.method == 'GET':
            return None  # the service root is unauthenticated (Redfish specification)
        if not path.startswith('/redfish/v1/') or path == '/redfish/v1/reset':
            return error(404, 'not served by this lab BMC')
        if not authorized():
            request_context.principal = 'rejected'
            return challenge()
        if take('rejectAuth'):
            request_context.principal, request_context.detail = 'rejected', {'fault': 'reject-auth'}
            return challenge()
        request_context.principal = 'authenticated'
        s = re.fullmatch(r'/redfish/v1/Systems/([^/]+)/Storage(/1(/Drives/([01]))?)?', path)
        if s and s.group(1) in targets:
            if request.method != 'GET':
                return error(405, 'lab Storage is read-only')
            if s.group(4) == '1' and FIRMWARE != 'uefi':
                return error(404, 'no such drive')
            return storage(s.group(1), s.group(2), s.group(4))
        if path in firmware_docs:
            return (firmware_docs[path], 200) if request.method == 'GET' else error(405, 'the lab firmware inventory is read-only')
        if FIRMWARE == 'uefi':
            u = re.fullmatch(r'/redfish/v1/Systems/([^/]+)/(Boot/Certificates(?:/([^/]+))?|SecureBoot|EthernetInterfaces(?:/(NIC1))?|VirtualMedia.*)', path)
            if u and u.group(1) in targets:
                sid, what = u.group(1), u.group(2)
                if what.startswith('Boot/Certificates'):
                    return boot_certificates(sid, u.group(3))
                if request.method != 'GET':
                    return error(405, 'method not allowed')
                if what == 'SecureBoot':
                    return secure_boot(sid), 200
                if what.startswith('EthernetInterfaces'):
                    return ethernet_interfaces(sid, u.group(4)), 200
                return error(404, 'this lab BMC serves no virtual media in UEFI mode')
        v = re.fullmatch(r'/redfish/v1/Systems/([^/]+)/VirtualMedia(?:/([^/]+)(/Actions/VirtualMedia\.(InsertMedia|EjectMedia))?)?', path)
        if v and v.group(1) in targets:
            return virtual_media(v.group(1), v.group(2), v.group(4))
        m = re.fullmatch(r'/redfish/v1/Systems/([^/]+)(/Actions/ComputerSystem\.Reset|/ResetActionInfo)?', path)
        if not m:
            return None
        sid, sub = m.group(1), m.group(2)
        if sid not in targets:
            return None
        try:
            with LOCK:
                lab.ensure(sid)
                publish(sid, lab.power(sid))
        except LibvirtError as e:
            return error(503, 'lab hardware unavailable: %s' % e)
        if sub is None and request.method == 'PATCH':
            body = request.get_json(force=True, silent=True)
            if not isinstance(body, dict) or 'Boot' not in body:
                return None  # upstream handles its own patchable properties
            return patch_boot_uefi(sid, body) if FIRMWARE == 'uefi' else patch_boot(sid, body)
        if sub == '/Actions/ComputerSystem.Reset' and request.method == 'POST':
            return reset(sid)
        return None

    def storage(sid, one, drive):
        """The lab target's emulated NVMe drives: its one disk, or in UEFI
        mode the target disk and the decoy."""
        base = '/redfish/v1/Systems/%s/Storage' % sid
        t = targets[sid]
        if drive:
            name, serial, size = 'Lab disk', t['diskSerial'], UEFI_DISK_BYTES if FIRMWARE == 'uefi' else LAB_DISK_BYTES
            if drive == '1':
                name, serial, size = 'Lab decoy disk', t['decoySerial'], DECOY_DISK_BYTES
            return {'@odata.id': base + '/1/Drives/' + drive, '@odata.type': '#Drive.v1_17_0.Drive', 'Id': drive, 'Name': name,
                    'SerialNumber': serial, 'Model': 'QEMU NVMe Ctrl', 'Revision': 'lab', 'Protocol': 'NVMe', 'MediaType': 'SSD',
                    'CapacityBytes': size}, 200
        if one:
            drives = ['0', '1'] if FIRMWARE == 'uefi' else ['0']
            return {'@odata.id': base + '/1', '@odata.type': '#Storage.v1_15_0.Storage', 'Id': '1', 'Name': 'Lab storage',
                    'Drives': [{'@odata.id': base + '/1/Drives/' + d} for d in drives]}, 200
        return {'@odata.id': base, '@odata.type': '#StorageCollection.StorageCollection', 'Name': 'Storage',
                'Members@odata.count': 1, 'Members': [{'@odata.id': base + '/1'}]}, 200

    def patch_boot(sid, body):
        boot = body['Boot']
        if set(body) != {'Boot'} or not isinstance(boot, dict) or not set(boot) <= {'BootSourceOverrideTarget', 'BootSourceOverrideEnabled', 'BootSourceOverrideMode'}:
            return error(400, 'only Boot source override properties are patchable with Boot')
        current = dict(lab.nvram[sid])
        current.update({k: v for k, v in boot.items() if k != 'BootSourceOverrideMode'})
        if boot.get('BootSourceOverrideMode', 'Legacy') != 'Legacy' or current['BootSourceOverrideTarget'] not in BOOT_TARGETS or current['BootSourceOverrideEnabled'] not in BOOT_ENABLED:
            return error(400, 'unsupported boot override value')
        if current['BootSourceOverrideTarget'] == 'None':
            current['BootSourceOverrideEnabled'] = 'Disabled'
        with LOCK:
            lab.nvram[sid] = current
            lab.save()
            publish(sid)
        request_context.detail = {'boot': current}
        return cs.members[sid], 200

    def patch_boot_uefi(sid, body):
        """A Boot PATCH conditional on the ETag the client read. The URI is
        audited by its digest only."""
        boot = body['Boot']
        patchable = {'BootSourceOverrideTarget', 'BootSourceOverrideEnabled', 'BootSourceOverrideMode', 'HttpBootUri'}
        if set(body) != {'Boot'} or not isinstance(boot, dict) or not set(boot) <= patchable:
            return error(400, 'only Boot source override properties and HttpBootUri are patchable with Boot')
        match = request.headers.get('If-Match', '')
        if not match:
            return error(428, 'a Boot PATCH must name the ETag it read in If-Match')
        with LOCK:
            if match != boot_etag(sid):
                request_context.detail = {'effect': 'none', 'precondition': 'failed'}
                return error(412, 'the boot settings changed since they were read')
            current = dict(lab.nvram[sid])
            current.update(boot)
            uri = current['HttpBootUri']
            if (current['BootSourceOverrideMode'] != 'UEFI' or current['BootSourceOverrideTarget'] not in UEFI_TARGETS
                    or current['BootSourceOverrideEnabled'] not in BOOT_ENABLED or (uri not in (None, '') and not https_uri(uri))
                    or (current['BootSourceOverrideTarget'] == 'UefiHttp' and current['BootSourceOverrideEnabled'] == 'Once' and not uri)):
                return error(400, 'unsupported boot override value')
            if current['BootSourceOverrideTarget'] == 'None':
                current['BootSourceOverrideEnabled'] = 'Disabled'
            lab.nvram[sid] = current
            lab.bump(sid)
            lab.save()
            publish(sid)
        shown = {k: v for k, v in current.items() if k not in ('HttpBootUri', 'generation')}
        shown['uriSHA256'] = hashlib.sha256(uri.encode()).hexdigest() if uri else uri
        request_context.detail = {'boot': shown, 'effect': 'patched'}
        return cs.members[sid], 200

    def boot_certificates(sid, member):
        """The System's HTTPS boot trust store."""
        base = '/redfish/v1/Systems/%s/Boot/Certificates' % sid
        store = lab.certificates[sid]
        if member is None:
            if request.method == 'GET':
                ids = sorted(store['members'], key=int)
                return {'@odata.id': base, '@odata.type': '#CertificateCollection.CertificateCollection', 'Name': 'HTTPS boot certificates',
                        'Members@odata.count': len(ids), 'Members': [{'@odata.id': base + '/' + i} for i in ids]}, 200
            if request.method != 'POST':
                return error(405, 'method not allowed')
            body = request.get_json(force=True, silent=True)
            if not isinstance(body, dict) or set(body) - {'CertificateString', 'CertificateType', 'Oem'} or body.get('CertificateType', 'PEM') != 'PEM':
                return error(400, 'a PEM CertificateString is required')
            try:
                der = one_pem_certificate(body.get('CertificateString'))
                owner = owner_guid(body)
            except ValueError:
                return error(400, 'a PEM CertificateString and, if any, an Oem.Ami.OwnerGuid are required')
            if owner is None and sid in faults.read().get('requireOwnerGUID', []):
                request_context.detail = {'certificateSHA256': hashlib.sha256(der).hexdigest(), 'effect': 'refused:owner-guid-missing'}
                return AMI_OWNER_GUID_MISSING, 400, {'Content-Type': 'application/json', 'Server': AMI_SERVER}
            with LOCK:
                if len(store['members']) >= BOOT_CERTIFICATE_LIMIT:
                    return error(400, 'the boot trust store is full')
                cid = str(store['next'])
                store['next'] += 1
                store['members'][cid] = ssl.DER_cert_to_PEM_cert(der)
                if owner:
                    store.setdefault('owners', {})[cid] = owner.upper()
                lab.save_certificates()
            request_context.detail = {'certificateSHA256': hashlib.sha256(der).hexdigest(), 'effect': 'added:owner-guid' if owner else 'added'}
            return certificate(sid, cid), 201, {'Location': base + '/' + cid}
        if member not in store['members']:
            return error(404, 'no such certificate')
        if request.method == 'GET':
            return certificate(sid, member), 200
        if request.method != 'DELETE':
            return error(405, 'method not allowed')
        with LOCK:
            pem = store['members'].pop(member, None)
            store.get('owners', {}).pop(member, None)
            lab.save_certificates()
        request_context.detail = {'certificateSHA256': hashlib.sha256(ssl.PEM_cert_to_DER_cert(pem)).hexdigest() if pem else None, 'effect': 'removed'}
        return '', 204

    def certificate(sid, cid):
        base = '/redfish/v1/Systems/%s/Boot/Certificates/%s' % (sid, cid)
        doc = {'@odata.id': base, '@odata.type': '#Certificate.v1_8_0.Certificate', 'Id': cid, 'Name': 'HTTPS boot certificate ' + cid,
               'CertificateString': lab.certificates[sid]['members'][cid], 'CertificateType': 'PEM'}
        # The AMI BMC echoes the owner a certificate was enrolled under.
        owner = lab.certificates[sid].get('owners', {}).get(cid)
        if owner:
            doc['Oem'] = {'Ami': {'OwnerGuid': owner}}
        return doc

    def secure_boot(sid):
        enabled = sid in faults.read().get('secureBoot', [])
        return {'@odata.id': '/redfish/v1/Systems/%s/SecureBoot' % sid, '@odata.type': '#SecureBoot.v1_1_0.SecureBoot', 'Id': 'SecureBoot',
                'Name': 'UEFI Secure Boot', 'SecureBootEnable': enabled, 'SecureBootCurrentBoot': 'Enabled' if enabled else 'Disabled',
                'SecureBootMode': 'UserMode' if enabled else 'SetupMode'}

    def ethernet_interfaces(sid, member):
        base = '/redfish/v1/Systems/%s/EthernetInterfaces' % sid
        if member:
            mac = targets[sid]['mac']
            return {'@odata.id': base + '/NIC1', '@odata.type': '#EthernetInterface.v1_9_0.EthernetInterface', 'Id': 'NIC1', 'Name': 'Lab NIC',
                    'MACAddress': mac, 'PermanentMACAddress': mac, 'LinkStatus': 'LinkUp', 'SpeedMbps': 1000,
                    'Status': {'State': 'Enabled', 'Health': 'OK'}}
        return {'@odata.id': base, '@odata.type': '#EthernetInterfaceCollection.EthernetInterfaceCollection', 'Name': 'Ethernet interfaces',
                'Members@odata.count': 1, 'Members': [{'@odata.id': base + '/NIC1'}]}

    def media_resource(sid, dev):
        state = lab.media[sid][dev]
        base = '/redfish/v1/Systems/%s/VirtualMedia/%s' % (sid, dev)
        return {'@odata.id': base, '@odata.type': '#VirtualMedia.v1_6_0.VirtualMedia', 'Id': dev, 'Name': 'Virtual ' + dev,
                'MediaTypes': ['CD', 'DVD'], 'Inserted': state['Inserted'], 'Image': state['Image'], 'WriteProtected': True,
                'TransferProtocolType': 'HTTPS' if state['Inserted'] else None, 'ConnectedVia': 'URI' if state['Inserted'] else 'NotConnected',
                'Actions': {'#VirtualMedia.InsertMedia': {'target': base + '/Actions/VirtualMedia.InsertMedia'},
                            '#VirtualMedia.EjectMedia': {'target': base + '/Actions/VirtualMedia.EjectMedia'}}}

    def virtual_media(sid, dev, action):
        devices = [d for d, _ in MEDIA_DEVICES]
        if dev is None:
            if request.method != 'GET':
                return error(405, 'method not allowed')
            base = '/redfish/v1/Systems/%s/VirtualMedia' % sid
            return {'@odata.id': base, '@odata.type': '#VirtualMediaCollection.VirtualMediaCollection', 'Name': 'Virtual media',
                    'Members': [{'@odata.id': base + '/' + d} for d in devices], 'Members@odata.count': len(devices)}, 200
        if dev not in devices:
            return error(404, 'no such virtual media device')
        if action is None:
            if request.method != 'GET':
                return error(405, 'method not allowed')
            return media_resource(sid, dev), 200
        if request.method != 'POST':
            return error(405, 'method not allowed')
        body = request.get_json(force=True, silent=True)
        if not isinstance(body, dict):
            return error(400, 'a JSON object is required')
        if action == 'InsertMedia':
            if not set(body) <= {'Image', 'Inserted', 'WriteProtected', 'TransferProtocolType', 'TransferMethod'} or not isinstance(body.get('Image'), str) or body.get('Inserted', True) is not True:
                return error(400, 'unsupported InsertMedia parameters')
            if body.get('TransferProtocolType', 'HTTPS') != 'HTTPS':
                return error(400, 'only HTTPS media are accepted')
            url = body['Image']
            request_context.detail = {'media': dev, 'urlSHA256': hashlib.sha256(url.encode()).hexdigest()}
            # The device state is read and changed under LOCK, so two inserts
            # cannot both be accepted.
            with LOCK:
                if lab.media[sid][dev]['Inserted']:
                    return error(400, 'a medium is already inserted')
                # A BMC accepts the mount, then fetches the medium. The
                # insert's lab fault, which only a config medium takes, is
                # chosen now and recorded with the insert; the fetch applies it.
                fault, stray = None, None
                if urllib.parse.urlsplit(url).path.split('/')[3:4] == ['config']:
                    if take('corruptConfig', lambda f: f.get('system') == sid):
                        # Lab fault: the medium the BMC holds carries another
                        # report token than the one the media service served.
                        fault = 'corrupt-config-token'
                    elif take('addDownload', lambda f: f.get('system') == sid):
                        # Lab fault: the medium the BMC holds lists a download
                        # the operation never pinned.
                        fault = 'add-config-download'
                    elif stray := take('straySource', lambda f: f.get('system') == sid):
                        # Lab fault: another server in the site's ranges posts
                        # the report with the right token before the Machine
                        # does.
                        fault = 'add-stray-source'
                insert = os.urandom(8).hex()
                path = os.path.join(MEDIA_DIR, '%s-%s-%s.img' % (targets[sid]['domain'], dev, insert))
                lab.media[sid][dev] = {'Inserted': True, 'Image': url, 'file': None, 'insert': insert}
                lab.save()
                lab.fetch_medium(sid, dev, insert, url, path, fault, stray)
            request_context.detail['effect'] = 'inserted'
            if fault:
                request_context.detail['fault'] = fault
            return '', 204
        if set(body) - {'Inserted'}:
            return error(400, 'unsupported EjectMedia parameters')
        with LOCK:
            # The state ejected, and the file removed, are the ones inserted
            # now, not before LOCK was taken.
            state = lab.media[sid][dev]
            drop = take('dropEject', lambda f: f.get('system') == sid and f.get('device') == dev) if state['Inserted'] else None
            effect = 'none'
            if state['Inserted']:
                if state.get('file'):
                    remove(state['file'])
                lab.media[sid][dev] = {'Inserted': False, 'Image': None, 'file': None}
                lab.save()
                effect = 'ejected'
        request_context.detail = {'media': dev, 'effect': effect}
        if drop:
            # Lab fault: the eject is applied, the response is withheld past the client timeout.
            request_context.detail['fault'] = 'drop-response-after-effect'
            time.sleep(min(int(drop.get('seconds', 45)), 120))
        return '', 204

    def reset(sid):
        body = request.get_json(force=True, silent=True)
        kind = body.get('ResetType') if isinstance(body, dict) and set(body) == {'ResetType'} else None
        allowed = [v for v in RESET_TYPES if v not in set(faults.read().get('hideResetTypes', []))]
        if kind not in allowed:
            return error(400, 'unsupported ResetType')
        domain = targets[sid]['domain']
        withheld = take('dropRequest', lambda f: f.get('system') == sid and f.get('resetType') == kind)
        if withheld:
            # Lab fault: the request is withheld past the client timeout and
            # never applied.
            request_context.detail = {'resetType': kind, 'effect': 'none', 'fault': 'drop-request'}
            time.sleep(min(int(withheld.get('seconds', 45)), 120))
            return error(503, 'lab BMC dropped the request')
        try:
            with LOCK:
                power = lab.power(sid)
                effect = 'none'
                if kind in ('ForceOff', 'ForceRestart') and power != 'Off':
                    # A power-on still waiting for media has started nothing.
                    if lab.pending.pop(sid, None) is None:
                        virsh('destroy', domain)
                    effect = 'destroyed'
                if kind in ('On', 'ForceRestart') and (kind == 'ForceRestart' or power == 'Off'):
                    # Answer at once; the target starts once its media are
                    # fetched, so a slow fetch never outlasts the request.
                    effect = 'started:' + (lab.defer_power_on(sid) if lab.fetching(sid) else lab.power_on(sid, faults=take))
                publish(sid, lab.power(sid))
        except LibvirtError as e:
            return error(503, 'lab hardware unavailable: %s' % e)
        request_context.detail = {'resetType': kind, 'effect': effect}
        drop = take('dropResponse', lambda f: f.get('system') == sid and f.get('resetType') == kind) if effect != 'none' else None
        if drop:
            # Lab fault: the effect is applied, the response is withheld past the client timeout.
            request_context.detail['fault'] = 'drop-response-after-effect'
            time.sleep(min(int(drop.get('seconds', 45)), 120))
        return '', 204

    @g.app.after_request
    def link_update_service(response):
        # Upstream's service root names no UpdateService; link the adapter's.
        if request.method == 'GET' and (request.path.rstrip('/') or '/') == '/redfish/v1' and response.status_code == 200:
            root = response.get_json(silent=True)
            if isinstance(root, dict):
                root['UpdateService'] = {'@odata.id': '/redfish/v1/UpdateService'}
                response.set_data(json.dumps(root))
        return response

    @g.app.after_request
    def audit(response):
        entry = {'at': now(), 'method': request.method, 'path': request.path, 'status': response.status_code,
                 'principal': getattr(request_context, 'principal', 'anonymous'), 'client': client(request.headers.get('User-Agent', ''))}
        entry.update(getattr(request_context, 'detail', {}))
        with LOCK, open(audit_path, 'a') as f:
            f.write(json.dumps(entry, sort_keys=True) + '\n')
            f.flush()
            os.fsync(f.fileno())
        return response

    return g.app


def load_firmware():
    with open(os.path.join(CONFIG_DIR, 'firmware.json')) as f:
        return json.load(f)


def load_targets():
    with open(os.path.join(CONFIG_DIR, 'targets.json')) as f:
        return {t['system']: t for t in json.load(f)}


def fault_cli(args):
    faults = FaultFile(STATE)
    if args[:1] == ['drop-response'] and len(args) in (4, 5):
        skip = int(args[4]) if len(args) == 5 else 0
        faults.update(lambda v: v.setdefault('dropResponse', []).append({'system': args[1], 'resetType': args[2], 'seconds': int(args[3]), 'skip': skip}))
    elif args[:1] == ['drop-eject'] and len(args) == 4:
        faults.update(lambda v: v.setdefault('dropEject', []).append({'system': args[1], 'device': args[2], 'seconds': int(args[3])}))
    elif args[:1] == ['stray-source'] and len(args) == 3:
        faults.update(lambda v: v.setdefault('straySource', []).append({'system': args[1], 'address': args[2]}))
    elif args[:1] == ['add-download'] and len(args) == 2:
        faults.update(lambda v: v.setdefault('addDownload', []).append({'system': args[1]}))
    elif args[:1] == ['corrupt-config'] and len(args) == 2:
        faults.update(lambda v: v.setdefault('corruptConfig', []).append({'system': args[1]}))
    elif args[:1] == ['reject-auth'] and len(args) == 2:
        faults.update(lambda v: v.__setitem__('rejectAuth', int(args[1])))
    elif args[:1] == ['hide-reset'] and len(args) == 2:
        faults.update(lambda v: v.setdefault('hideResetTypes', []).append(args[1]))
    elif args[:1] == ['drop-request'] and len(args) in (4, 5):
        skip = int(args[4]) if len(args) == 5 else 0
        faults.update(lambda v: v.setdefault('dropRequest', []).append({'system': args[1], 'resetType': args[2], 'seconds': int(args[3]), 'skip': skip}))
    elif args[:1] == ['swap-identity'] and len(args) == 3:
        faults.update(lambda v: v.setdefault('swapIdentity', {}).__setitem__(args[1], args[2]))
    elif args[:1] == ['hide-reset-time'] and len(args) == 2:
        faults.update(lambda v: v.setdefault('hideResetTime', []).append(args[1]))
    elif args[:1] == ['secure-boot'] and len(args) == 2:
        faults.update(lambda v: v.setdefault('secureBoot', []).append(args[1]))
    elif args[:1] == ['require-owner-guid'] and len(args) == 2:
        faults.update(lambda v: v.setdefault('requireOwnerGUID', []).append(args[1]))
    elif args[:1] == ['withhold-cacerts'] and len(args) == 2:
        faults.update(lambda v: v.setdefault('withholdCACerts', []).append({'system': args[1]}))
    elif args[:1] == ['smbios-uuid'] and len(args) == 3:
        faults.update(lambda v: v.setdefault('smbiosUUID', []).append({'system': args[1], 'uuid': str(uuid.UUID(args[2]))}))
    elif args == ['clear']:
        faults.update(lambda v: v.clear())
    elif args == ['show']:
        pass
    else:
        raise SystemExit('usage: fault drop-response SYSTEM RESETTYPE SECONDS [SKIP] | drop-request SYSTEM RESETTYPE SECONDS [SKIP]'
                         ' | swap-identity SYSTEM UUID | hide-reset-time SYSTEM | drop-eject SYSTEM DEVICE SECONDS | corrupt-config SYSTEM | add-download SYSTEM'
                         ' | reject-auth COUNT | hide-reset TYPE | secure-boot SYSTEM | require-owner-guid SYSTEM | withhold-cacerts SYSTEM | smbios-uuid SYSTEM UUID | clear | show')
    print(json.dumps(faults.read(), sort_keys=True))


def main():
    if sys.argv[1:2] == ['serve']:
        boot_ip = os.environ.get('FLEET_BOOT_IP', '')
        if not re.fullmatch(r'\d+\.\d+\.\d+\.\d+', boot_ip):
            raise SystemExit('FLEET_BOOT_IP must be the boot Service IPv4 address')
        if ACCEL not in ('kvm', 'tcg'):
            raise SystemExit('FLEET_LAB_ACCEL must be kvm or tcg')
        if FIRMWARE not in ('bios', 'uefi'):
            raise SystemExit('FLEET_LAB_FIRMWARE must be bios or uefi')
        if FIRMWARE == 'uefi':
            for need in (OVMF_VARS, VIRT_FW_VARS):
                if not os.path.exists(need):
                    raise SystemExit('UEFI mode needs %s; build the image with FLEET_LAB_FIRMWARE=uefi' % need)
            if any(not t.get(k) for t in load_targets().values() for k in ('uefiDisk', 'decoyDisk', 'decoySerial')):
                raise SystemExit('UEFI mode needs uefiDisk, decoyDisk and decoySerial for every target')
        tls = (os.path.join(TLS_DIR, 'tls.crt'), os.path.join(TLS_DIR, 'tls.key'))
        create_app(load_targets(), STATE, CREDENTIALS, boot_ip).run(host='0.0.0.0', port=PORT, threaded=True, ssl_context=tls)
    elif sys.argv[1:2] == ['fault']:
        fault_cli(sys.argv[2:])
    else:
        raise SystemExit('usage: fleet_lab_adapter.py serve | fault ...')


if __name__ == '__main__':
    main()
