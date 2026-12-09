"""Offline consistency checks for a fixed synthetic staging exercise, not authorization."""

import argparse
import hashlib
import itertools
import json
import sys


class Rejected(ValueError):
    pass


def require(condition, reason):
    if not condition:
        raise Rejected(reason)


def equal(actual, expected, reason):
    require(json.dumps(actual, sort_keys=True) == json.dumps(expected, sort_keys=True), reason)


def keys(value, expected, reason):
    require(isinstance(value, dict) and set(value) == set(expected), reason)


def digest(label):
    return 'sha256:' + hashlib.sha256(('synthetic-v1:' + label).encode()).hexdigest()


SOURCES = ('fleet-kustomize', 'fleet-inventory-kustomize', 'netbox-provider-kustomize')
CONSUMERS = dict(zip(('runtime', 'registration', 'importer'), SOURCES))
LAYOUT = {'runtime': ('manager', 'init/setup'), 'importer': ('reader',)}
PLATFORMS = {'pod-a': 'linux/amd64', 'pod-b': 'linux/arm64'}
PATHS = ('api-a', 'api-b')
IDENTITIES = ('old-writer', 'old-alias')
OPERATIONS = ('create', 'patch', 'update', 'delete', 'deletecollection', 'status', 'finalizers', 'release', 'interim')
PENDING = {'release-1': 'release', 'interim-1': 'interim'}
INSTANCES = ('leader-a', 'standby-b')
EPOCH = 'synthetic-barrier-1'


def subject(release):
    """Independent reviewed fixture lock; never infer inventory from observation."""
    return {
        'fleetMain': digest('main'), 'fleetFeature': digest('feature'),
        'mergeBase': digest('base'), 'reconciledTree': digest('tree/' + release),
        'providerTree': digest('provider/' + release), 'infraTree': digest('infra/' + release),
        'providerFixture': digest('schema/' + release), 'fleetCRD': digest('schema/' + release),
        'sources': {name: digest(release + '/' + name) for name in SOURCES},
        'images': {image: {'index': digest(release + '/' + image), 'platforms': {
            platform: digest(release + '/' + image + '/' + platform) for platform in PLATFORMS.values()
        }} for images in LAYOUT.values() for image in images},
    }


def pins(lock, workload):
    return {image: 'example.invalid/' + image.replace('/', '-') + '@' + lock['images'][image]['index']
            for image in LAYOUT[workload]}


def artifact(data, phase):
    keys(data, ['phase', 'tested', 'promoted', 'sources', 'consumers', 'workloads', 'fence', 'reader'], 'artifact fields')
    equal(data['phase'], phase, 'wrong checkpoint')
    equal(data['fence'], {'epoch': EPOCH, 'oldInstances': [], 'restartBlocked': True}, 'old writer barrier')
    equal(data['reader'], None if phase == 'stopped' else {
        'freshObserveCompleted': True, 'targetMutations': 0, 'targetWriteDenied': True,
        'epoch': EPOCH, 'release': phase,
    }, 'reader evidence')
    lock = subject('candidate' if phase == 'candidate-reader' else 'baseline')
    equal(data['tested'], {'result': 'passed', 'subject': lock}, 'tested subject')
    equal(data['promoted'], lock, 'promoted subject')
    keys(data['sources'], SOURCES, 'source coverage')
    for name, expected in lock['sources'].items():
        equal(data['sources'][name], {'ref': {'digest': expected}, 'resolved': expected}, 'source pin')
    keys(data['consumers'], CONSUMERS, 'consumer coverage')
    for name, source in CONSUMERS.items():
        equal(data['consumers'][name], {'source': source, 'applied': lock['sources'][source],
                                        'currentGenerationReady': True}, 'consumer not current')
    keys(data['workloads'], LAYOUT, 'workload coverage')
    for name, images in LAYOUT.items():
        workload = data['workloads'][name]
        keys(workload, ['template', 'desired', 'replicas', 'identity'], 'workload fields')
        equal(workload['template'], pins(lock, name), 'template pin')
        stopped = phase == 'stopped' and name == 'importer'
        equal(workload['identity'], 'read-only' if name == 'importer' else 'runtime', 'identity')
        equal(workload['desired'], 0 if stopped else len(PLATFORMS), 'replica count')
        keys(workload['replicas'], () if stopped else PLATFORMS, 'replica inventory')
        if not stopped:
            for replica, platform in PLATFORMS.items():
                equal(workload['replicas'][replica], {
                    'ready': True, 'platform': platform, 'admitted': pins(lock, name),
                    'runtimeManifest': {image: lock['images'][image]['platforms'][platform] for image in images},
                }, 'replica/platform evidence')


def probe_ids():
    return ('/'.join(parts) for parts in itertools.product(PATHS, IDENTITIES, OPERATIONS, ('authz', 'dry-run')))


def deny(data):
    keys(data, ['epoch', 'probes'], 'deny fields')
    equal(data['epoch'], EPOCH, 'epoch')
    equal(data['probes'], {key: {'epoch': EPOCH, 'result': 'target-policy-denied'} for key in probe_ids()},
          'denial evidence')


def freeze(data):
    keys(data, ['before', 'after', 'uninterrupted', 'pendingPublications', 'pendingApplications'], 'capture fields')
    lock = subject('baseline')
    for label in ('before', 'after'):
        equal(data[label], {'cursor': 10 if label == 'before' else 20, 'subject': lock,
                            'selectors': ['synthetic-feature', 'synthetic-feature', 'synthetic-main-policy'],
                            'applied': {consumer: lock['sources'][source] for consumer, source in CONSUMERS.items()},
                            'runningManifests': {name: {pod: {image: lock['images'][image]['platforms'][platform]
                                for image in images} for pod, platform in PLATFORMS.items()}
                                for name, images in LAYOUT.items()}}, 'capture changed or incomplete')
    equal(data['uninterrupted'], True, 'freeze gap')
    equal(data['pendingPublications'], [], 'pending publication')
    equal(data['pendingApplications'], [], 'pending application')


def drain(data):
    keys(data, ['epoch', 'probes', 'stopped', 'restartBlocked', 'audit', 'outcomes'], 'drain fields')
    deny({key: data[key] for key in ('epoch', 'probes')})
    equal(data['stopped'], {name: 'terminated' for name in INSTANCES}, 'old writer still executable')
    equal(data['restartBlocked'], True, 'restart not blocked')
    keys(data['audit'], PATHS, 'audit replica coverage')
    keys(data['outcomes'], PENDING, 'admitted request coverage')
    for path in PATHS:
        window = data['audit'][path]
        equal(window, {'epoch': EPOCH, 'continuousThroughDrain': True, 'inFlight': [],
                       'admittedBeforeDeny': ['release-1'] if path == 'api-a' else ['interim-1'],
                       'admittedAfterDeny': [], 'mutationsAfterDrain': []}, 'audit window')
    for request, operation in PENDING.items():
        outcome = data['outcomes'][request]
        keys(outcome, ['epoch', 'operation', 'target', 'terminal', 'readback'], 'terminal evidence')
        equal(outcome['epoch'], EPOCH, 'old terminal evidence')
        equal(outcome['operation'], operation, 'request operation')
        equal(outcome['target'], 'uid/' + request, 'request target')
        require(outcome['terminal'] in ('applied', 'rejected'), 'unknown outcome')
        expected = digest(request + ('/after' if outcome['terminal'] == 'applied' else '/before'))
        equal(outcome['readback'], {'uid': 'uid/' + request, 'versionAndOwnership': expected}, 'readback mismatch')


def unique(pairs):
    result = dict(pairs)
    require(len(result) == len(pairs), 'duplicate JSON key')
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    standalone = {'freeze': freeze, 'deny': deny, 'drain': drain}
    parser.add_argument('checkpoint', choices=(*standalone, 'stopped', 'baseline-reader', 'candidate-reader'))
    checkpoint = parser.parse_args().checkpoint
    try:
        raw = sys.stdin.buffer.read(1_048_577)
        require(len(raw) <= 1_048_576, 'input too large')
        packet = json.loads(raw, object_pairs_hook=unique)
        if checkpoint in standalone:
            standalone[checkpoint](packet)
        else:
            artifact(packet, checkpoint)
    except Rejected as error:
        print('INCOMPLETE OR INCONSISTENT:', error, file=sys.stderr)
        return 1
    except (ValueError, RecursionError, TypeError):
        print('INVALID SYNTHETIC INPUT', file=sys.stderr)
        return 1
    print('CONSISTENT synthetic checkpoint only; no runtime authority')
    return 0


if __name__ == '__main__':
    sys.exit(main())
