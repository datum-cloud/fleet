// The Machine page's History card: the platform's Activity feed over the
// fixture activity, which has the sentences Fleet's ActivityPolicies write.

import { historyRange, MachineHistory } from './machine-history';
import { fixtureActivities, fixtureActivityClient, FIXTURE_VIEWER } from '../lib/activity-fixtures';
import { fixtureMachines } from '../lib/fixtures';
import { fixtureInstallList } from '../lib/install-fixtures';
import { toInstall } from '../installs';
import { toMachineDetail } from '../types';
import { MACHINE_PAGE_WORDS } from '../../../shared/wording';
import { ActivityApiError, type ActivityClient, type ActivityListRequest } from '@datum-cloud/datum-ui/activity';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { MemoryRouter, Route, Routes, useLocation } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';

const WORDS = MACHINE_PAGE_WORDS.history;

const machineOf = (name: string) => {
  const raw = fixtureMachines.list().find(({ metadata }) => metadata.name === name);
  if (!raw) throw new Error(`no fixture ${name}`);
  return toMachineDetail(raw);
};

function Where() {
  const location = useLocation();
  return <output data-testid="where">{location.pathname + location.search}</output>;
}

function show(name: string, { client = fixtureActivityClient(), installs = fixtureInstallList().map(toInstall), installsRead = true } = {}) {
  return render(
    <MemoryRouter initialEntries={[`/project/project-a/services/metal/${name}`]}>
      <Routes>
        <Route
          path="/project/:projectId/services/:serviceSlug/:machineName"
          element={<MachineHistory projectId="project-a" machine={machineOf(name)} installs={installs} installsRead={installsRead} currentUser={FIXTURE_VIEWER} client={client} />}
        />
        <Route path="*" element={<Where />} />
      </Routes>
    </MemoryRouter>
  );
}

const card = () => screen.getByTestId('fleet-plugin-machine-history');
const rows = async () => {
  const feed = await within(card()).findAllByRole('article');
  return feed.map((row) => row.textContent ?? '');
};

/** A client that records each request and answers with `answer`. */
function recording(answer: (request: ActivityListRequest) => Promise<{ items: never[] }>) {
  const requests: ActivityListRequest[] = [];
  const client: ActivityClient = { list: (request) => (requests.push(request), answer(request)) };
  return { client, requests };
}

afterEach(cleanup);

describe('the history card', () => {
  it("shows one row per install, the viewer's own as You, newest first", async () => {
    show('os-reinstalled');
    const lines = await rows();
    expect(lines).toHaveLength(4);
    expect(lines[0]).toContain('bob@example.com set the power of os-reinstalled to On');
    expect(lines[1]).toContain('bob@example.com reinstalled Ubuntu 24.04 on os-reinstalled');
    expect(lines[2]).toContain('You installed Debian 12 on os-reinstalled · Replaced');
    expect(lines[3]).toContain('You requested os-reinstalled');
    // Each request folded into its result.
    expect(lines.join('\n')).not.toMatch(/started an? .* install/);
  });

  it('keeps how a failed attempt ended in its sentence', async () => {
    show('os-failed');
    expect(await rows()).toContainEqual(expect.stringContaining('You started a Debian 12 install on os-failed · Install interrupted'));
  });

  it("asks for the Machine's entries and its installs', since it was created, all sources", async () => {
    const { client, requests } = recording(async () => ({ items: [] }));
    show('os-reinstalled', { client });
    await waitFor(() => expect(requests).toHaveLength(1));
    const [request] = requests;
    expect(request.scope).toEqual({ type: 'project', projectId: 'project-a' });
    expect(request.startTime).toBe(historyRange(machineOf('os-reinstalled').createdAt).start);
    expect(request.startTime).not.toBe('now-30d');
    expect(request.filter).toContain("'uid-os-reinstalled' in spec.relatedUIDs");
    expect(request.filter).toContain("(spec.resource.kind == 'Machine' && spec.resource.name == 'os-reinstalled')");
    expect(request.filter).toContain("'uid-os-reinstalled-a1' in spec.relatedUIDs || 'uid-os-reinstalled-a2' in spec.relatedUIDs");
    expect(request.filter).toContain("spec.resource.kind == 'Machine' || spec.resource.kind == 'Installation'");
    expect(request.filter).not.toContain('changeSource');
    // Another machine's install is not named.
    expect(request.filter).not.toContain('uid-os-installed-a1');
  });

  it('waits for the installs before it reads, then reads with the Machine alone if they failed', async () => {
    const { client, requests } = recording(async () => ({ items: [] }));
    const view = show('os-reinstalled', { client, installs: [], installsRead: false });
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(requests).toHaveLength(0);
    view.unmount();
    show('os-reinstalled', { client, installs: [], installsRead: true });
    await waitFor(() => expect(requests).toHaveLength(1));
    expect(requests[0].filter).toContain("('uid-os-reinstalled' in spec.relatedUIDs || (spec.resource.kind == 'Machine'");
  });

  it('says nothing was recorded when the feed is empty', async () => {
    show('os-reinstalled', { client: fixtureActivityClient(() => []) });
    expect(await within(card()).findByText(WORDS.empty)).toBeInTheDocument();
  });

  it('shows a skeleton while it loads', async () => {
    show('os-reinstalled', { client: { list: () => new Promise(() => {}) } });
    await waitFor(() => expect(card().querySelector('[data-slot="skeleton"], [data-slot="activity-skeleton"]')).not.toBeNull(), { timeout: 2000 });
  });

  it('offers to try again when the read fails', async () => {
    let fail = true;
    const client: ActivityClient = {
      list: async (request, options) => {
        if (fail) throw new ActivityApiError(500, 'Internal error');
        return fixtureActivityClient().list(request, options);
      },
    };
    show('os-reinstalled', { client });
    const retry = await within(card()).findByRole('button', { name: /try again/i }, { timeout: 15_000 });
    fail = false;
    fireEvent.click(retry);
    expect(await rows()).toContainEqual(expect.stringContaining('reinstalled Ubuntu 24.04'));
  }, 20_000);

  it("links the Machine to its page, and View all to the project's Activity for the Machine", async () => {
    show('os-reinstalled');
    await rows();
    const machineLinks = within(card()).getAllByRole('link', { name: 'os-reinstalled' });
    expect(machineLinks[0]).toHaveAttribute('href', '/project/project-a/services/metal/os-reinstalled');
    expect(within(card()).getByRole('link', { name: WORDS.viewAll })).toHaveAttribute('href', '/project/project-a/activity?names=os-reinstalled');
    // An install has no page of its own, so its label is text.
    expect(within(card()).queryByRole('link', { name: 'Ubuntu 24.04' })).toBeNull();
  });

  it("opens a row on the project's Activity page", async () => {
    show('os-reinstalled');
    await rows();
    const name = fixtureActivities().find((a) => a.spec.summary === 'bob@example.com reinstalled Ubuntu 24.04 on os-reinstalled')?.metadata.name;
    fireEvent.click(within(card()).getByRole('button', { name: /reinstalled Ubuntu 24.04/ }));
    await waitFor(() => expect(screen.getByTestId('where')).toHaveTextContent(`/project/project-a/activity?activity=${name}`));
  });
});

describe('historyRange', () => {
  const now = Date.parse('2026-12-29T12:00:00Z');
  it('starts a minute before the Machine was created', () => {
    expect(historyRange('2026-12-20T12:00:00Z', now)).toEqual({ start: '2026-12-20T11:59:00.000Z' });
  });
  it('reaches back 30 days at most, or when the creation time is unknown', () => {
    expect(historyRange('2026-10-01T00:00:00Z', now)).toEqual({ start: 'now-30d' });
    expect(historyRange(undefined, now)).toEqual({ start: 'now-30d' });
  });
});

vi.setConfig({ testTimeout: 10_000 });
