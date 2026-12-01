#!/usr/bin/env python3
import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import socket
import subprocess
import sys
import time


def wait_file(path, process, seconds=30):
    deadline = time.monotonic() + seconds
    while not path.exists():
        if process.poll() is not None or time.monotonic() > deadline:
            raise RuntimeError("proof process did not become ready")
        time.sleep(0.2)


def run(arguments):
    os.umask(0o077)
    directory = arguments.directory.resolve()
    directory.mkdir(mode=0o700)
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        port = listener.getsockname()[1]
    server_directory = directory / "server"
    with (directory / "server.log").open("w") as server_log:
        server = subprocess.Popen([str(arguments.server.resolve()), "--directory", str(server_directory), "--rootfs", str(arguments.rootfs.resolve()), "--port", str(port)], stdout=server_log, stderr=server_log)
        try:
            wait_file(server_directory / "ready.json", server)
            medium = directory / "config.raw"
            subprocess.run([sys.executable, "-I", str(Path(__file__).with_name("load-medium.py")), "pack", "--input", str(server_directory / "medium-source.json"), "--output", str(medium)], check=True)
            target = directory / "target.raw"
            with target.open("xb") as stream:
                stream.truncate(4 * 1024 ** 3)
            variables = directory / "uefi-vars.fd"
            shutil.copyfile(arguments.firmware / "edk2-i386-vars.fd", variables)
            qmp_path = directory / "qmp.sock"
            command = [arguments.qemu, "-accel", "tcg", "-machine", "q35", "-m", "4096", "-smp", "2", "-nodefaults", "-display", "none", "-monitor", "none", "-no-reboot",
                       "-drive", "if=pflash,format=raw,readonly=on,file=" + str(arguments.firmware / "edk2-x86_64-code.fd"),
                       "-drive", "if=pflash,format=raw,file=" + str(variables),
                       "-drive", "file=" + str(arguments.iso.resolve()) + ",format=raw,media=cdrom,readonly=on,index=0",
                       "-drive", "file=" + str(medium) + ",format=raw,media=cdrom,readonly=on,index=1",
                       "-drive", "file=" + str(target) + ",format=raw,if=none,id=target",
                       "-device", "virtio-blk-pci,drive=target,serial=fleet-proof-target",
                       "-netdev", f"user,id=proof,restrict=on,guestfwd=tcp:10.0.2.100:{port}-cmd:nc 127.0.0.1 {port}",
                       "-device", "virtio-net-pci,netdev=proof,mac=52:54:00:12:34:56",
                       "-qmp", "unix:" + str(qmp_path) + ",server=on,wait=off",
                       "-serial", "file:" + str(directory / "console.log"), "-boot", "order=d"]
            with (directory / "qemu.log").open("w") as output:
                vm = subprocess.Popen(command, stdout=output, stderr=output)
                try:
                    wait_file(qmp_path, vm)
                    events = []
                    with socket.socket(socket.AF_UNIX) as connection:
                        connection.settimeout(arguments.timeout)
                        connection.connect(str(qmp_path))
                        stream = connection.makefile("rwb", buffering=0)
                        events.append(json.loads(stream.readline()))
                        stream.write(b'{"execute":"qmp_capabilities"}\n')
                        deadline = time.monotonic() + arguments.timeout
                        while time.monotonic() < deadline:
                            line = stream.readline()
                            if not line:
                                break
                            event = json.loads(line)
                            events.append(event)
                            if event.get("event") == "SHUTDOWN":
                                break
                    (directory / "qmp-events.json").write_text(json.dumps(events, indent=2) + "\n")
                    vm.wait(timeout=30)
                    shutdown = [event for event in events if event.get("event") == "SHUTDOWN"]
                    if vm.returncode != 0 or not shutdown or shutdown[-1].get("data", {}).get("reason") != "guest-shutdown":
                        raise RuntimeError("no independently observed guest poweroff")
                    wait_file(server_directory / "accepted.json", server)
                    accepted = json.loads((server_directory / "accepted.json").read_text())
                    ack = json.loads((server_directory / "ack.json").read_text())
                    if ack != {"schema":"fleet-enrollment-ack/v1", "operationUID":accepted["expected"]["operationUID"], "installationIncarnation":accepted["expected"]["installationIncarnation"], "receiptSHA256":accepted["receiptSHA256"], "durable":True}:
                        raise RuntimeError("actual enrollment acknowledgement mismatch")
                    console = (directory / "console.log").read_bytes()
                    token = json.loads((server_directory / "medium-source.json").read_text())["token"].encode()
                    if token in console:
                        raise RuntimeError("secret appeared in console")
                    evidence = {"authority":"synthetic local fixture, not production worker admission", "delivery":"actual RuntimeInstallerDelivery HTTPS", "enrollment":"actual RuntimeEnrollmentHandler with durable FileStore", "power":"QMP guest-shutdown event and QEMU exit 0", "receiptSHA256":accepted["receiptSHA256"], "files":[], "unverified":["Redfish transport", "Secure Boot", "physical hardware", "live control-plane authority", "NSO/DHCP transitions", "runtime disk boot in this proof"]}
                    for path in (arguments.iso.resolve(), arguments.rootfs.resolve(), directory / "console.log", directory / "qmp-events.json", server_directory / "accepted.json", server_directory / "ack.json"):
                        with path.open("rb") as source:
                            checksum = hashlib.file_digest(source,"sha256").hexdigest()
                        evidence["files"].append({"path":str(path), "sha256":checksum, "sizeBytes":path.stat().st_size})
                    (directory / "evidence.json").write_text(json.dumps(evidence,indent=2) + "\n")
                    print("PASS: UEFI ISO -> private CD medium -> TLS delivery -> durable enrollment -> observed Off")
                finally:
                    if vm.poll() is None:
                        vm.terminate()
                        try:
                            vm.wait(timeout=10)
                        except subprocess.TimeoutExpired:
                            vm.kill()
                            vm.wait()
        finally:
            server.terminate()
            server.wait(timeout=10)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--directory", type=Path, required=True)
    parser.add_argument("--iso", type=Path, required=True)
    parser.add_argument("--rootfs", type=Path, required=True)
    parser.add_argument("--server", type=Path, required=True)
    parser.add_argument("--qemu", default="qemu-system-x86_64")
    parser.add_argument("--firmware", type=Path, default=Path("/opt/homebrew/share/qemu"))
    parser.add_argument("--timeout", type=int, default=1200)
    run(parser.parse_args())
