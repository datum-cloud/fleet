import concurrent.futures
import hashlib
import http.client
import json
import multiprocessing
import os
import ssl
import sys
import time
import urllib.parse


def exercise(cpu, blocks, seconds):
    os.sched_setaffinity(0, {cpu})
    size = 1 << 20
    memory = memoryview(bytearray(blocks * size))
    patterns = [bytes((offset ^ (offset >> 8) ^ mask) & 255 for offset in range(65536)) * 16
                for mask in (0x55, 0xaa)]
    expected = ('a841a9c93c8875c974f8da0a8c60322bd6b490ba46376f6301bc54836373c244',
                'bb95f52e348e817e9a70158e02f72cca70797c464d667182688637e035ad54f0')
    until = time.monotonic() + seconds
    while True:
        for pattern, digest in zip(patterns, expected):
            for offset in range(0, len(memory), size):
                memory[offset:offset + size] = pattern
            for offset in range(0, len(memory), size):
                if hashlib.sha256(memory[offset:offset + size]).hexdigest() != digest:
                    return False
        if time.monotonic() >= until:
            return True


def main():
    config = json.load(sys.stdin)
    with open('/sys/class/dmi/id/product_uuid') as source:
        if source.read().strip().lower() != config['uuid'].lower():
            return 1
    with open('/proc/meminfo') as source:
        available = next(int(line.split()[1]) for line in source if line.startswith('MemAvailable:'))
    cpus = sorted(os.sched_getaffinity(0))
    blocks = available // (2048 * len(cpus))
    if not blocks or len(cpus) != os.cpu_count():
        return 1
    with concurrent.futures.ProcessPoolExecutor(len(cpus), mp_context=multiprocessing.get_context('fork')) as pool:
        jobs = [pool.submit(exercise, cpu, blocks, config['seconds']) for cpu in cpus]
        passed = all(job.result() for job in jobs)
    url = urllib.parse.urlsplit(config['url'])
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    tls.load_verify_locations(cadata=config['ca'])
    client = http.client.HTTPSConnection(url.hostname, url.port, context=tls, timeout=10)
    client.request('POST', url.path, 'passed' if passed else 'failed',
                   {'Authorization': 'Bearer ' + config['token']})
    return 0 if client.getresponse().status == 204 else 1


if __name__ == '__main__':
    sys.exit(main())
