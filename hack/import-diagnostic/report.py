"""Compare sanitized local observations. No collectors or effectful modes."""

import json
import re
import sys
from collections import Counter
from datetime import datetime, timedelta, timezone


SOURCES = ('projection', 'retained', 'status', 'graph', 'evidenceIndex')
FIELDS = {'device': ('manufacturer', 'model', 'serial', 'systemUUID',
                     'unidentified', 'unidentifiedReason', 'deviceTypeRef',
                     'claimManufacturer', 'claimModel', 'claimSerial'),
          'type': ('modelKey', 'manufacturerRef')}
REASONS = ('DependencyBlocked', 'EndpointUnsupported', 'NotInstalled', 'Unchanged', 'Other')


def require(condition):
    if not condition:
        raise ValueError('invalid sanitized snapshot')


def shape(value, allowed):
    require(isinstance(value, dict) and value.keys() <= set(allowed))
    return value


def alias(value, prefix):
    require(isinstance(value, str) and re.fullmatch(prefix + r'[1-9][0-9]{0,5}', value))
    return value


def unique(pairs):
    result = dict(pairs)
    require(len(result) == len(pairs))
    return result


def observation(data, now):
    shape(data, ('at', 'coverage', 'rows'))
    coverage = data.get('coverage', 'unknown')
    require(coverage in ('complete', 'truncated', 'unknown'))
    stamp = data.get('at')
    freshness = 'unknown'
    if stamp is not None:
        require(isinstance(stamp, str) and re.fullmatch(r'\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ', stamp))
        observed = datetime.strptime(stamp, '%Y-%m-%dT%H:%M:%SZ').replace(tzinfo=timezone.utc)
        if timedelta(0) <= now - observed <= timedelta(hours=24):
            freshness = 'fresh'
    rows = data.get('rows', {})
    require(isinstance(rows, dict))
    if 'rows' not in data:
        coverage = 'unknown'
    return {'at': stamp, 'coverage': coverage, 'freshness': freshness}, rows


def inventory(rows):
    for key, row in rows.items():
        alias(key, '[dt]')
        kind = 'device' if key.startswith('d') else 'type'
        shape(row, (*FIELDS[kind], 'consumers') if kind == 'type' else FIELDS[kind])
        for field, value in row.items():
            if field == 'consumers':
                require(isinstance(value, list) and len(set(alias(item, 'd') for item in value)) == len(value))
            elif field == 'deviceTypeRef' and value is not None:
                alias(value, 't')
            else:
                require(value is None or (isinstance(value, str) and re.fullmatch(r'v[1-9][0-9]{0,5}', value)))


def report(snapshot, now):
    shape(snapshot, SOURCES)
    provenance, inputs = {}, {}
    for source in SOURCES:
        provenance[source], inputs[source] = observation(snapshot.get(source, {}), now)

    def complete(*sources):
        return all(provenance[source]['coverage'] == 'complete' and
                   provenance[source]['freshness'] == 'fresh' for source in sources)

    projection, retained, status, graph, evidence = (inputs[source] for source in SOURCES)
    inventory(projection)
    inventory(retained)
    for device, item in evidence.items():
        alias(device, 'd')
        shape(item, ('kind',))
        require(item.get('kind', 'unknown') in ('currentPhotoOnly', 'historicalRecord', 'unknown'))
    comparisons = {}
    for key in sorted(projection.keys() | retained.keys() | evidence.keys()):
        desired, existing = projection.get(key, {}), retained.get(key, {})
        kind = 'device' if key.startswith('d') else 'type'
        entry = {'fields': {}, 'physicalIdentity': 'unknown'}
        for field in FIELDS[kind]:
            left, right = desired.get(field), existing.get(field)
            state = 'unknown'
            if complete('projection', 'retained') and left is not None and right is not None:
                state = 'matchesRecord' if left == right else 'differs'
            entry['fields'][field] = state
        if kind == 'device':
            entry['indexedEvidence'] = evidence.get(key, {}).get('kind', 'unknown')
            entry['assignedType'] = ('boundRefWouldChange' if existing.get('deviceTypeRef') and
                                     entry['fields']['deviceTypeRef'] == 'differs' else
                                     entry['fields']['deviceTypeRef'])
        if kind == 'type':
            consumers = desired.get('consumers')
            listed = set(consumers or [])
            compared = listed & projection.keys() & retained.keys()
            referenced = {device for device, row in projection.items() if row.get('deviceTypeRef') == key}
            entry['consumers'] = {'listed': len(listed) if consumers is not None else None,
                                  'withinComparison': len(compared), 'coverage': 'unknown'}
            if (consumers is not None and complete('projection', 'retained') and
                    listed == compared == referenced):
                entry['consumers']['coverage'] = 'accountedInInputs'
        comparisons[key] = entry

    cable_scope = complete('status', 'graph') and status.keys() == graph.keys()
    cables, reasons, first_counts = {}, Counter(), Counter()
    cables_by_port = {}
    for key in sorted(status.keys() | graph.keys()):
        alias(key, 'c')
        summary = shape(status.get(key, {}), ('reason', 'first'))
        reason = summary.get('reason', 'unknown')
        require(reason in (*REASONS, 'unknown'))
        first = summary.get('first')
        if first is not None:
            alias(first, 'd')
            require(reason == 'DependencyBlocked')
            first_counts[first] += 1
        reasons[reason] += 1
        ends = graph.get(key, [None, None])
        require(isinstance(ends, list) and len(ends) == 2)
        blockers = set()
        endpoints = []
        inspected = True
        for end in ends:
            if end is None:
                inspected = False
                continue
            shape(end, ('device', 'endpoint', 'state'))
            device = end.get('device')
            if device is not None:
                alias(device, 'd')
            endpoint = end.get('endpoint')
            if endpoint is not None:
                alias(endpoint, 'p')
                if device is not None:
                    cables_by_port.setdefault((device, endpoint), set()).add(key)
            endpoints.append((device, endpoint))
            state = end.get('state', 'unknown')
            require(state in ('blocked', 'noBlockReported', 'unknown'))
            if device is None or state == 'unknown':
                inspected = False
            elif state == 'blocked':
                blockers.add(device)
        if len(endpoints) == 2 and endpoints[0][0] == endpoints[1][0]:
            inspected = inspected and all(port for _, port in endpoints) and endpoints[0] != endpoints[1]
        consistent = ((reason == 'DependencyBlocked' and first in blockers) or
                      (reason == 'Unchanged' and not blockers))
        assessment = 'unknown'
        if cable_scope and inspected and consistent:
            assessment = 'blockedInInputs' if blockers else 'noBlockReportedInInputs'
        cables[key] = {'reportedReason': reason, 'firstReportedBlocker': first,
                       'observedEndpointBlockers': sorted(blockers), 'comparison': assessment}
    for attached in cables_by_port.values():
        if len(attached) > 1:
            for cable in attached:
                cables[cable]['comparison'] = 'unknown'
    return {'sources': provenance, 'inventory': comparisons, 'cables': cables,
            'reportedReasons': dict(reasons), 'firstReportedCounts': dict(first_counts),
            'observedCablesWithBlockedEnds': sum(bool(row['observedEndpointBlockers']) for row in cables.values()),
            'dependencyScope': 'completeInInputs' if cable_scope else 'unknown',
            'authority': 'none', 'physicalContinuity': 'unknown'}


if __name__ == '__main__':
    try:
        require(len(sys.argv) == 1)
        raw = sys.stdin.buffer.read(4 * 1024 * 1024 + 1)
        require(len(raw) <= 4 * 1024 * 1024)
        result = report(json.loads(raw.decode('utf-8'), object_pairs_hook=unique), datetime.now(timezone.utc))
    except (ValueError, TypeError, RecursionError):
        sys.exit('Invalid sanitized snapshot or arguments; see the offline diagnostic guide.')
    print(json.dumps(result, indent=2, sort_keys=True))
