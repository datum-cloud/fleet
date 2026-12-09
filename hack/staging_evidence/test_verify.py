"""Run as a unittest suite, or print one non-secret example packet by phase."""

import copy
import json
import subprocess
import sys
import unittest
from pathlib import Path

import verify


def example(phase):
    epoch = verify.EPOCH
    if phase == 'freeze':
        lock = verify.subject('baseline')
        capture = {'subject': lock, 'selectors': ['synthetic-feature', 'synthetic-feature', 'synthetic-main-policy'],
                   'applied': {name: lock['sources'][source] for name, source in verify.CONSUMERS.items()},
                   'runningManifests': {name: {pod: {image: lock['images'][image]['platforms'][platform]
                       for image in images} for pod, platform in verify.PLATFORMS.items()}
                       for name, images in verify.LAYOUT.items()}}
        return {'before': dict(copy.deepcopy(capture), cursor=10), 'after': dict(capture, cursor=20),
                'uninterrupted': True, 'pendingPublications': [], 'pendingApplications': []}
    if phase == 'deny':
        return {key: value for key, value in example('drain').items() if key in ('epoch', 'probes')}
    if phase == 'drain':
        return {
            'epoch': epoch,
            'probes': {key: {'epoch': epoch, 'result': 'target-policy-denied'} for key in verify.probe_ids()},
            'stopped': {'leader-a': 'terminated', 'standby-b': 'terminated'}, 'restartBlocked': True,
            'audit': {path: {'epoch': epoch, 'continuousThroughDrain': True, 'inFlight': [],
                            'admittedBeforeDeny': [request], 'admittedAfterDeny': [], 'mutationsAfterDrain': []}
                      for path, request in [('api-a', 'release-1'), ('api-b', 'interim-1')]},
            'outcomes': {request: {'epoch': epoch, 'operation': operation, 'target': 'uid/' + request,
                                   'terminal': 'applied', 'readback': {'uid': 'uid/' + request,
                                   'versionAndOwnership': verify.digest(request + '/after')}}
                         for request, operation in verify.PENDING.items()},
        }
    lock = verify.subject('candidate' if phase == 'candidate-reader' else 'baseline')
    workloads = {}
    for name in verify.LAYOUT:
        template = verify.pins(lock, name)
        pods = {} if phase == 'stopped' and name == 'importer' else {
            replica: {'platform': platform, 'ready': True, 'admitted': dict(template), 'runtimeManifest': {
                image: lock['images'][image]['platforms'][platform] for image in template}}
            for replica, platform in verify.PLATFORMS.items()}
        workloads[name] = {'template': template, 'desired': len(pods), 'replicas': pods,
                           'identity': 'read-only' if name == 'importer' else 'runtime'}
    return {'phase': phase, 'tested': {'result': 'passed', 'subject': copy.deepcopy(lock)}, 'promoted': lock,
            'sources': {name: {'ref': {'digest': sha}, 'resolved': sha} for name, sha in lock['sources'].items()},
            'consumers': {name: {'source': source, 'applied': lock['sources'][source], 'currentGenerationReady': True}
                          for name, source in verify.CONSUMERS.items()}, 'workloads': workloads,
            'fence': {'epoch': epoch, 'oldInstances': [], 'restartBlocked': True}, 'reader': None if phase == 'stopped'
            else {'freshObserveCompleted': True, 'targetMutations': 0, 'targetWriteDenied': True,
                  'epoch': epoch, 'release': phase}}


class Checkpoints(unittest.TestCase):
    def test_freeze_and_deny_independently(self):
        verify.deny(example('deny'))
        packet = example('freeze')
        verify.freeze(packet)
        packet['after']['selectors'][0] = 'moved'
        with self.assertRaises(verify.Rejected):
            verify.freeze(packet)
        packet = example('freeze')
        packet['pendingPublications'].append('queued')
        with self.assertRaises(verify.Rejected):
            verify.freeze(packet)

    def test_examples(self):
        for phase in ('stopped', 'baseline-reader', 'candidate-reader'):
            verify.artifact(example(phase), phase)
        verify.drain(example('drain'))

    def test_missing_proof(self):
        for phase, path in [
            ('candidate-reader', 'sources/fleet-inventory-kustomize'), ('stopped', 'consumers/registration'),
            ('baseline-reader', 'workloads/importer/replicas/pod-a'),
            ('candidate-reader', 'workloads/importer/replicas/pod-b/runtimeManifest/reader'),
            ('candidate-reader', 'tested/subject/providerFixture'), ('drain', 'outcomes/interim-1'),
            ('drain', 'outcomes/release-1/readback'), ('drain', 'audit/api-b'), ('drain', 'stopped/standby-b'),
        ]:
            with self.subTest(phase=phase, path=path):
                packet = example(phase)
                current = packet
                *parents, leaf = path.split('/')
                for parent in parents:
                    current = current[parent]
                del current[leaf]
                with self.assertRaises(verify.Rejected):
                    verify.drain(packet) if phase == 'drain' else verify.artifact(packet, phase)

    def test_artifact_substitution(self):
        def cases(packet):
            lock = packet['promoted']
            runtime = packet['workloads']['runtime']
            return [(lock['sources'], verify.SOURCES[0], verify.digest('rebuilt')),
                    (packet['tested']['subject'], 'reconciledTree', lock['fleetMain']),
                    (packet['sources'][verify.SOURCES[0]]['ref'], 'tag', 'main'),
                    (runtime['template'], 'init/setup', 'example.invalid/setup:later'),
                    (runtime['replicas']['pod-a']['runtimeManifest'], 'manager',
                     lock['images']['manager']['platforms']['linux/arm64']),
                    (packet['reader'], 'targetMutations', False), (packet['fence'], 'oldInstances', ['paused'])]
        for target, field, value in cases(packet := example('candidate-reader')):
            with self.subTest(field=field):
                old = target.get(field)
                target[field] = value
                with self.assertRaises(verify.Rejected):
                    verify.artifact(packet, 'candidate-reader')
                if old is None:
                    del target[field]
                else:
                    target[field] = old

    def test_checkpoint_confusion(self):
        packet = example('stopped')
        with self.assertRaises(verify.Rejected):
            verify.artifact(packet, 'baseline-reader')
        packet['workloads']['importer']['replicas'] = example('baseline-reader')['workloads']['importer']['replicas']
        with self.assertRaises(verify.Rejected):
            verify.artifact(packet, 'stopped')

    def test_drain_failures(self):
        packet = example('drain')
        probe = 'api-b/old-alias/interim/dry-run'
        outcome = packet['outcomes']['release-1']
        for target, field, value in [(packet['probes'][probe], 'result', 'schema-error'),
                                     (packet['probes'][probe], 'epoch', 'previous'),
                                     (packet['stopped'], 'leader-a', 'paused'),
                                     (packet['audit']['api-a'], 'continuousThroughDrain', False),
                                     (packet['audit']['api-b'], 'inFlight', ['late']),
                                     (packet['audit']['api-a'], 'admittedAfterDeny', ['new-write']),
                                     (outcome, 'terminal', 'unknown'), (outcome, 'terminal', 'rejected')]:
            with self.subTest(field=field, value=value):
                old, target[field] = target[field], value
                with self.assertRaises(verify.Rejected):
                    verify.drain(packet)
                target[field] = old
        del packet['probes'][probe]
        with self.assertRaises(verify.Rejected):
            verify.drain(packet)

    def test_cli(self):
        for raw, expected in [(json.dumps(example('stopped')), 0), ('{"a":1,"a":2}', 1), ('{', 1), ('null', 1)]:
            result = subprocess.run([sys.executable, '-B', str(Path(verify.__file__)), 'stopped'],
                                    input=raw, capture_output=True, text=True, check=False)
            self.assertEqual(result.returncode, expected)


if __name__ == '__main__':
    print(json.dumps(example(sys.argv[1])))
