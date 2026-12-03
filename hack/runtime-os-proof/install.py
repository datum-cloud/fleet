#!/usr/bin/python3 -I
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import tempfile


def run(*arguments):
    return subprocess.check_output(arguments, text=True).strip()


def digest(path):
    with path.open("rb") as stream:
        return "sha256:" + hashlib.file_digest(stream, "sha256").hexdigest()


def manifest(root):
    result = {}
    for path in root.rglob("*"):
        metadata = path.lstat()
        content = os.readlink(path) if path.is_symlink() else digest(path) if path.is_file() else None
        result[str(path.relative_to(root))] = (metadata.st_mode, metadata.st_uid, metadata.st_gid, content)
    return result


def validate(config):
    if set(config) != {"installationIncarnation", "imageDigest", "nicMAC", "verifierPublicKey", "disk", "firmware"}:
        raise ValueError("unexpected configuration fields")
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]{0,127}", config["installationIncarnation"]):
        raise ValueError("invalid incarnation")
    if not re.fullmatch(r"sha256:[0-9a-f]{64}", config["imageDigest"]):
        raise ValueError("invalid image digest")
    if not re.fullmatch(r"(?:[0-9a-f]{2}:){5}[0-9a-f]{2}", config["nicMAC"]) or int(config["nicMAC"][:2], 16) & 1 or config["nicMAC"] == "00:00:00:00:00:00":
        raise ValueError("invalid unicast MAC")
    if not re.fullmatch(r"ssh-ed25519 [A-Za-z0-9+/]{68}", config["verifierPublicKey"]):
        raise ValueError("one bare Ed25519 verifier key required")
    if not re.fullmatch(r"/dev/disk/by-id/[A-Za-z0-9_.:+-]+", config["disk"]) or re.search(r"-part[0-9]+$", config["disk"]):
        raise ValueError("explicit whole-disk by-id required")
    if config["firmware"] not in ("bios", "uefi"):
        raise ValueError("unsupported firmware")
    return (json.dumps(config, sort_keys=True, separators=(",", ":")) + "\n").encode()


def write(root, relative, content, mode=0o644):
    path = root / relative
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content)
    path.chmod(mode)


def configure(root, config, canonical, root_uuid, disk):
    (root / "etc/fleet-runtime-proof/config.json").write_bytes(canonical)
    write(root, "etc/fleet-runtime-proof/identity.json", json.dumps({"rootUUID": root_uuid, "disk": disk}) + "\n")
    write(root, "etc/systemd/network/10-proof.network", "[Match]\nMACAddress=" + config["nicMAC"] + "\n\n[Network]\nDHCP=ipv4\nIPv6AcceptRA=no\nLinkLocalAddressing=no\n\n[DHCPv4]\nClientIdentifier=mac\nUseRoutes=yes\nUseDNS=yes\n")
    write(root, "etc/ssh/sshd_config", "Port 22\nAddressFamily inet\nHostKey /etc/ssh/ssh_host_ed25519_key\nPermitRootLogin forced-commands-only\nAllowUsers root\nPubkeyAuthentication yes\nPasswordAuthentication no\nKbdInteractiveAuthentication no\nUsePAM yes\nAuthorizedKeysFile /root/.ssh/authorized_keys\nStrictModes yes\nPermitUserEnvironment no\nPermitUserRC no\nDisableForwarding yes\nPermitTTY no\nX11Forwarding no\nMaxSessions 1\nMaxAuthTries 2\nLoginGraceTime 20\nForceCommand /usr/local/bin/fleet-runtime-proof\n")
    write(root, "root/.ssh/authorized_keys", 'restrict,command="/usr/local/bin/fleet-runtime-proof" ' + config["verifierPublicKey"] + "\n", 0o600)
    write(root, "etc/fstab", "UUID=" + root_uuid + " / ext4 defaults 0 1\n")
    write(root, "etc/hostname", "fleet-runtime-proof\n")
    write(root, "etc/hosts", "127.0.0.1 localhost\n127.0.1.1 fleet-runtime-proof\n")
    (root / "etc/resolv.conf").symlink_to("/run/systemd/resolve/stub-resolv.conf")
    write(root, "etc/default/grub", 'GRUB_TIMEOUT=0\nGRUB_DISTRIBUTOR=Debian\nGRUB_CMDLINE_LINUX=""\nGRUB_DISABLE_OS_PROBER=true\n')
    run("chroot", str(root), "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", "/etc/ssh/ssh_host_ed25519_key")


def install(arguments):
    config = json.loads(arguments.config.read_text())
    canonical = validate(config)
    if os.geteuid() != 0 or not arguments.erase_disk:
        raise ValueError("root and --erase-disk required")
    if not arguments.enroll.is_absolute() or not os.access(arguments.enroll, os.X_OK):
        raise ValueError("absolute executable enrollment adapter required")
    if digest(arguments.rootfs) != config["imageDigest"]:
        raise ValueError("rootfs digest mismatch")
    disk = str(Path(config["disk"]).resolve(strict=True))
    if not stat.S_ISBLK(os.stat(disk).st_mode):
        raise ValueError("not a block device")
    devices = json.loads(run("lsblk", "-J", "-o", "PATH,TYPE,MOUNTPOINTS", disk))["blockdevices"]
    def mounted(device):
        return any(device.get("mountpoints", [])) or any(mounted(child) for child in device.get("children", []))
    if len(devices) != 1 or devices[0]["type"] != "disk" or mounted(devices[0]) or devices[0].get("children") and any(child["type"] != "part" for child in devices[0]["children"]):
        raise ValueError("disk is mounted or has active mappings")
    matches = [path for path in Path("/sys/class/net").iterdir() if (path / "address").read_text().strip() == config["nicMAC"]]
    if len(matches) != 1 or not (matches[0] / "device").exists() or (matches[0] / "master").exists() or (matches[0] / "bonding").exists():
        raise ValueError("unique non-bonded NIC required")
    if int(run("blockdev", "--getsize64", disk)) < 4 * 1024 ** 3:
        raise ValueError("at least 4 GiB required")
    with tempfile.TemporaryDirectory(prefix="fleet-install-") as temporary:
        root = Path(temporary)
        keycheck = root / "verifier.pub"
        keycheck.write_text(config["verifierPublicKey"] + "\n")
        run("ssh-keygen", "-l", "-f", str(keycheck))
        keycheck.unlink()
        subprocess.run(["sfdisk", "--wipe", "always", disk], input="label: gpt\nsize=1M,type=21686148-6449-6E6F-744E-656564454649\nsize=512M,type=C12A7328-F81F-11D2-BA4B-00A0C93EC93B\ntype=0FC63DAF-8483-4772-8E79-3D69D8477DE4\n", text=True, check=True)
        run("udevadm", "settle")
        suffix = "p" if disk[-1].isdigit() else ""
        esp, partition = disk + suffix + "2", disk + suffix + "3"
        run("mkfs.vfat", "-F", "32", esp)
        run("mkfs.ext4", "-F", partition)
        root_uuid = run("blkid", "-s", "UUID", "-o", "value", partition)
        run("mount", partition, str(root))
        mounts = [root]
        try:
            run("tar", "--numeric-owner", "-xpf", str(arguments.rootfs.resolve()), "-C", str(root))
            for directory in ("dev", "proc", "sys", "run", "tmp", "boot/efi"):
                (root / directory).mkdir(parents=True, exist_ok=True)
            (root / "tmp").chmod(0o1777)
            run("mount", esp, str(root / "boot/efi"))
            mounts.append(root / "boot/efi")
            for directory in ("dev", "proc", "sys"):
                run("mount", "--bind", "/" + directory, str(root / directory))
                mounts.append(root / directory)
            configure(root, config, canonical, root_uuid, config["disk"])
            run("chroot", str(root), "update-initramfs", "-u", "-k", "all")
            target = "x86_64-efi" if config["firmware"] == "uefi" else "i386-pc"
            extra = ["--efi-directory=/boot/efi", "--removable", "--no-nvram"] if config["firmware"] == "uefi" else [disk]
            run("chroot", str(root), "grub-install", "--target=" + target, *extra)
            run("chroot", str(root), "update-grub")
            for mount in reversed(mounts[2:]):
                run("umount", str(mount))
            mounts = mounts[:2]
            host_key = (root / "etc/ssh/ssh_host_ed25519_key.pub").read_text().split()
            written = manifest(root)
            run("sync")
            for mount in reversed(mounts):
                run("umount", str(mount))
            mounts = []
            run("blockdev", "--flushbufs", disk)
            Path("/proc/sys/vm/drop_caches").write_text("3\n")
            run("mount", "-o", "ro", partition, str(root))
            mounts.append(root)
            run("mount", "-o", "ro", esp, str(root / "boot/efi"))
            mounts.append(root / "boot/efi")
            if manifest(root) != written:
                raise ValueError("disk readback mismatch")
            receipt = {"schema": "fleet-installer-receipt/v1", "installationIncarnation": config["installationIncarnation"],
                       "imageDigest": config["imageDigest"], "configDigest": "sha256:" + hashlib.sha256(canonical).hexdigest(),
                       "hostPublicKey": " ".join(host_key[:2]), "rootUUID": root_uuid, "disk": config["disk"],
                       "nicMAC": config["nicMAC"], "firmware": config["firmware"], "readback": "verified", "nextPowerAction": "Off"}
            receipt_path = Path("/run") / ("fleet-receipt-" + root_uuid + ".json")
            descriptor = os.open(receipt_path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
            with os.fdopen(descriptor, "w") as stream:
                json.dump(receipt, stream, sort_keys=True)
                stream.flush()
                os.fsync(stream.fileno())
            subprocess.run([str(arguments.enroll), str(receipt_path)], check=True, timeout=120)
        finally:
            for mount in reversed(mounts):
                run("umount", str(mount))
    run("sync")
    run("systemctl", "poweroff")


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--config", type=Path, required=True)
    parser.add_argument("--rootfs", type=Path, required=True)
    parser.add_argument("--enroll", type=Path, required=True)
    parser.add_argument("--erase-disk", action="store_true")
    install(parser.parse_args())
