import json
import subprocess
import sys
import unittest
from copy import deepcopy
from datetime import datetime, timezone
from pathlib import Path

from report import SOURCES, report


NOW = datetime(2030, 1, 1, tzinfo=timezone.utc)


def snapshot():
    data = {source: {'at': '2030-01-01T00:00:00Z', 'coverage': 'complete', 'rows': {}}
            for source in SOURCES}
    projected = {'d1': {'model': 'v1', 'serial': 'v2', 'deviceTypeRef': 't1', 'claimModel': 'v1'},
                 'd2': {'model': 'v3', 'unidentified': 'v4', 'deviceTypeRef': 't1'},
                 't1': {'modelKey': 'v5', 'consumers': ['d1', 'd2', 'd3', 'd4']}}
    data['projection']['rows'] = projected
    stored = deepcopy(projected)
    stored['d1'].update(model='v6', deviceTypeRef='t2', claimModel='v7')
    stored['t1'] = {'modelKey': 'v8'}
    data['retained']['rows'] = stored
    data['evidenceIndex']['rows'] = {'d2': {'kind': 'currentPhotoOnly'}}
    return data


class ReportTest(unittest.TestCase):
    def test_identity_ref_key_claim_and_independence(self):
        result = report(snapshot(), NOW)
        device = result['inventory']['d1']
        self.assertEqual(device['fields']['serial'], 'matchesRecord')
        self.assertEqual(device['fields']['model'], 'differs')
        self.assertEqual(device['fields']['claimModel'], 'differs')
        self.assertEqual(device['fields']['systemUUID'], 'unknown')
        self.assertEqual(device['assignedType'], 'boundRefWouldChange')
        self.assertEqual(result['inventory']['t1']['fields']['modelKey'], 'differs')
        for row in result['inventory'].values():
            self.assertEqual(row['physicalIdentity'], 'unknown')
        self.assertEqual(result['inventory']['d2']['indexedEvidence'], 'currentPhotoOnly')
        self.assertEqual(result['authority'], 'none')
        self.assertEqual(result['physicalContinuity'], 'unknown')

    def test_catalog_scope(self):
        data = snapshot()
        consumers = lambda: report(data, NOW)['inventory']['t1']['consumers']
        self.assertEqual(consumers(), {'coverage': 'unknown', 'listed': 4, 'withinComparison': 2})
        for device in ('d3', 'd4'):
            for source in ('projection', 'retained'):
                data[source]['rows'][device] = {'deviceTypeRef': 't1'}
        self.assertEqual(consumers()['coverage'], 'accountedInInputs')
        data['projection']['rows']['d3'] = {}
        self.assertEqual(consumers()['coverage'], 'unknown')

    def test_cables_once_per_cable_not_per_end(self):
        data = snapshot()
        blocked = [{'device': device, 'state': 'blocked'} for device in ('d1', 'd2')]
        reasons = ['DependencyBlocked', 'Unchanged', 'Unchanged'] + ['EndpointUnsupported'] * 2 + ['NotInstalled'] * 8
        for index, reason in enumerate(reasons, 1):
            cable = f'c{index}'
            data['status']['rows'][cable] = {'reason': reason}
            data['graph']['rows'][cable] = [None, None]
        data['status']['rows']['c1']['first'] = 'd1'
        data['graph']['rows']['c1'] = blocked
        data['graph']['rows']['c2'] = [blocked[1], None]
        result = report(data, NOW)
        self.assertEqual(result['observedCablesWithBlockedEnds'], 2)
        self.assertEqual(result['firstReportedCounts'], {'d1': 1})
        self.assertEqual(result['cables']['c1']['observedEndpointBlockers'], ['d1', 'd2'])
        self.assertEqual(result['cables']['c1']['comparison'], 'blockedInInputs')
        self.assertEqual(result['cables']['c2']['comparison'], 'unknown')
        self.assertEqual(result['cables']['c3']['comparison'], 'unknown')
        self.assertEqual(result['reportedReasons']['EndpointUnsupported'], 2)
        self.assertEqual(result['reportedReasons']['NotInstalled'], 8)
        data['graph']['rows']['c2'] = blocked
        self.assertEqual(report(data, NOW)['cables']['c2']['comparison'], 'unknown')
        data['status']['coverage'] = 'truncated'
        partial = report(data, NOW)
        self.assertEqual(partial['dependencyScope'], 'unknown')
        self.assertEqual(partial['cables']['c1']['comparison'], 'unknown')
        self.assertEqual(partial['observedCablesWithBlockedEnds'], 2)

    def test_repeated_device_needs_distinct_ports(self):
        data = snapshot()
        data['status']['rows']['c1'] = {'reason': 'Unchanged'}
        clear = {'device': 'd1', 'state': 'noBlockReported'}
        def comparison(left, right):
            data['graph']['rows']['c1'] = [left, right]
            return report(data, NOW)['cables']['c1']['comparison']
        self.assertEqual(comparison(clear, clear), 'unknown')
        port = dict(clear, endpoint='p1')
        self.assertEqual(comparison(port, port), 'unknown')
        self.assertEqual(comparison(port, dict(clear, endpoint='p2')), 'noBlockReportedInInputs')
        data['status']['rows']['c1'] = {'reason': 'DependencyBlocked', 'first': 'd1'}
        self.assertEqual(comparison(port, dict(port, state='blocked')), 'unknown')

    def test_non_utf8_uses_sanitized_error(self):
        cli = [sys.executable, '-B', str(Path(__file__).with_name('report.py'))]
        for encoding in ('utf-16', 'utf-32'):
            proc = subprocess.run(cli, input='{}'.encode(encoding), capture_output=True)
            self.assertNotEqual(proc.returncode, 0)
            self.assertEqual(proc.stdout, b'')
            self.assertEqual(proc.stderr, b'Invalid sanitized snapshot or arguments; see the offline diagnostic guide.\n')

    def test_shared_port_invalidates_every_cable(self):
        clear = {'device': 'd1', 'endpoint': 'p1', 'state': 'noBlockReported'}
        for first, second in [('c1', 'c2'), ('c2', 'c1')]:
            data = snapshot()
            data['status']['rows'] = {first: {'reason': 'Unchanged'},
                                      second: {'reason': 'DependencyBlocked', 'first': 'd1'}}
            data['graph']['rows'] = {first: [clear, dict(clear, device='d2')],
                                     second: [dict(clear, state='blocked'), dict(clear, device='d3')]}
            result = report(data, NOW)
            for cable in (first, second):
                self.assertEqual(result['cables'][cable]['comparison'], 'unknown')
            self.assertEqual(result['observedCablesWithBlockedEnds'], 1)

    def test_input_time_and_source(self):
        for key, value in [('at', None), ('at', '2029-12-30T00:00:00Z'),
                           ('at', '2030-01-02T00:00:00Z'), ('coverage', 'truncated')]:
            with self.subTest(value=value):
                data = snapshot()
                data['retained'][key] = value
                result = report(data, NOW)
                self.assertEqual(result['inventory']['d1']['fields']['serial'], 'unknown')
                self.assertEqual(result['sources']['retained'][key], value)

    def test_first_blocker_distribution_is_not_full_graph(self):
        data = snapshot()
        firsts = ['d1'] * 27 + ['d2'] * 19 + ['d3'] * 19
        for number, first in enumerate(firsts, 1):
            data['status']['rows'][f'c{number}'] = {'reason': 'DependencyBlocked', 'first': first}
            data['graph']['rows'][f'c{number}'] = [{'device': first, 'state': 'blocked'},
                                                   {'device': 'd4', 'state': 'blocked'}]
        result = report(data, NOW)
        self.assertEqual(result['firstReportedCounts'], {'d1': 27, 'd2': 19, 'd3': 19})
        self.assertEqual(result['observedCablesWithBlockedEnds'], 65)
        del data['status']['rows']['c1']
        self.assertEqual(report(data, NOW)['dependencyScope'], 'unknown')

    def test_cli_has_no_apply_and_rejects_raw_fields_without_echo(self):
        cli = [sys.executable, '-B', str(Path(__file__).with_name('report.py'))]
        for args, payload in [(['--apply'], '{}'), ([], '{"status":{},"status":{}}'),
                              ([], '{"private-marker":{}}')]:
            proc = subprocess.run(cli + args, input=payload, text=True, capture_output=True)
            self.assertNotEqual(proc.returncode, 0)
            self.assertEqual(proc.stdout, '')
            self.assertNotIn('private-marker', proc.stderr)
        data = snapshot()
        before = deepcopy(data)
        result = subprocess.run(cli, input=json.dumps(data), text=True, capture_output=True, check=True)
        self.assertEqual(json.loads(result.stdout)['authority'], 'none')
        report(data, NOW)
        self.assertEqual(data, before)
