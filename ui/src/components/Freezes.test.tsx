import { act, fireEvent, screen, waitFor, within } from '@testing-library/preact';
import { afterEach, describe, expect, it, vi } from 'vitest';

import type { Freeze, FreezeList } from '../api/types';
import { json, renderWithApp, type Handler } from '../test/render';
import { Freezes } from './Freezes';

const repoFreeze: Freeze = {
  id: 'f1',
  repo: 'acme/infra',
  reason: 'incident 42: database failover',
  include_drift: false,
  created_by: 'alice',
  created_at: '2026-09-28T08:00:00Z',
};

const serverFreeze: Freeze = {
  id: 'f2',
  reason: 'year-end change freeze',
  include_drift: true,
  created_by: 'apikey:ops',
  created_at: '2026-09-28T07:00:00Z',
  expires_at: '2099-01-02T00:00:00Z',
};

function serve(lists: FreezeList[]): Handler {
  let i = 0;
  return (c) => {
    if (c.method === 'GET' && c.path === '/v1/freezes') {
      const list = lists[Math.min(i, lists.length - 1)];
      i += 1;
      return json(list);
    }
    if (c.method === 'POST' && c.path === '/v1/freezes') return json({ ...repoFreeze, reason: 'release' }, 201);
    if (c.method === 'DELETE') return json({ ...repoFreeze, lifted_by: 'octocat' });
    return undefined;
  };
}

describe('Freezes', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('shows nothing when nothing is frozen and the viewer may not freeze', async () => {
    const { calls } = renderWithApp(<Freezes repo="acme/infra" />);
    await waitFor(() => {
      expect(calls.some((c) => c.path === '/v1/freezes')).toBe(true);
    });
    expect(calls.find((c) => c.path === '/v1/freezes')?.search).toBe('?repo=acme%2Finfra');
    expect(screen.queryByRole('region', { name: 'Freezes' })).not.toBeInTheDocument();
  });

  it('shows every freeze and lifts only the ones the viewer may lift', async () => {
    const handler = serve([
      { freezes: [serverFreeze, repoFreeze], can_freeze: true, can_freeze_server: false },
      { freezes: [serverFreeze], can_freeze: true, can_freeze_server: false },
    ]);
    const { calls } = renderWithApp(<Freezes repo="acme/infra" />, { handler });
    const banner = await screen.findByRole('region', { name: 'Freezes' });
    const items = within(banner).getAllByRole('listitem');
    expect(items).toHaveLength(2);
    const [server, repo] = items;
    if (!server || !repo) throw new Error('two freezes');
    expect(server).toHaveTextContent('Applies to every repository are frozen, drift checks too, since');
    expect(server).toHaveTextContent('by apikey:ops: year-end change freeze');
    expect(server).toHaveTextContent('Lifts itself');
    expect(within(server).queryByRole('button')).not.toBeInTheDocument();
    expect(repo).toHaveTextContent('Applies to acme/infra are frozen since');
    expect(repo).toHaveTextContent('by alice: incident 42: database failover');
    expect(within(banner).queryByRole('button', { name: 'Freeze applies…' })).not.toBeInTheDocument();

    fireEvent.click(within(repo).getByRole('button', { name: 'Lift freeze' }));
    expect(await screen.findByText('Lifted the freeze of acme/infra.')).toBeInTheDocument();
    expect(calls.find((c) => c.method === 'DELETE')?.path).toBe('/v1/freezes/f1');
    await waitFor(() => {
      expect(within(screen.getByRole('region', { name: 'Freezes' })).getAllByRole('listitem')).toHaveLength(1);
    });
    expect(screen.getByRole('button', { name: 'Freeze applies…' })).toBeInTheDocument();
  });

  it('freezes a repository with a reason, drift checks and an expiry', async () => {
    const handler = serve([
      { freezes: [], can_freeze: true, can_freeze_server: false },
      { freezes: [repoFreeze], can_freeze: true, can_freeze_server: false },
    ]);
    const { calls } = renderWithApp(<Freezes repo="acme/infra" />, { handler });
    fireEvent.click(await screen.findByRole('button', { name: 'Freeze applies…' }));
    const dialog = screen.getByRole('dialog', { name: 'Freeze applies of acme/infra' });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Freeze applies' }));
    expect(within(dialog).getByRole('alert')).toHaveTextContent('Give a reason');
    fireEvent.input(within(dialog).getByLabelText('Lift automatically at (optional)'), { target: { value: '2001-01-01T00:00' } });
    fireEvent.input(within(dialog).getByLabelText('Reason'), { target: { value: '  release  ' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Freeze applies' }));
    expect(within(dialog).getByRole('alert')).toHaveTextContent('The expiry must be in the future.');
    expect(calls.some((c) => c.method === 'POST')).toBe(false);

    fireEvent.input(within(dialog).getByLabelText('Lift automatically at (optional)'), { target: { value: '2099-01-02T00:00' } });
    fireEvent.click(within(dialog).getByLabelText('Stop scheduled drift checks too'));
    fireEvent.click(within(dialog).getByRole('button', { name: 'Freeze applies' }));
    expect(await screen.findByText('Froze applies of acme/infra.')).toBeInTheDocument();
    const post = calls.find((c) => c.method === 'POST');
    expect(post?.body).toEqual({
      repo: 'acme/infra',
      reason: 'release',
      include_drift: true,
      expires_at: new Date('2099-01-02T00:00').toISOString(),
    });
    expect(await screen.findByText(/Applies to acme\/infra are frozen/)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Freeze applies…' })).not.toBeInTheDocument();
  });

  it('shows why the server refused a freeze', async () => {
    const handler: Handler = (c) => {
      if (c.path === '/v1/freezes' && c.method === 'GET') return json({ freezes: [], can_freeze: true, can_freeze_server: false });
      if (c.method === 'POST') return json({ code: 'conflict', message: 'acme/infra is already frozen' }, 409);
      return undefined;
    };
    renderWithApp(<Freezes repo="acme/infra" />, { handler });
    fireEvent.click(await screen.findByRole('button', { name: 'Freeze applies…' }));
    fireEvent.input(screen.getByLabelText('Reason'), { target: { value: 'release' } });
    fireEvent.click(screen.getByRole('button', { name: 'Freeze applies' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('acme/infra is already frozen');
  });

  it('says when the freezes cannot be loaded and loads them again on retry', async () => {
    let fail = true;
    const handler: Handler = (c) => {
      if (c.method !== 'GET' || c.path !== '/v1/freezes') return undefined;
      if (fail) return json({ code: 'internal', message: 'database unavailable' }, 500);
      return json({ freezes: [repoFreeze], can_freeze: true, can_freeze_server: false });
    };
    renderWithApp(<Freezes repo="acme/infra" />, { handler });
    const alert = await screen.findByRole('alert');
    expect(alert).toHaveTextContent('Could not load the freezes: database unavailable');
    fail = false;
    fireEvent.click(within(alert).getByRole('button', { name: 'Try again' }));
    expect(await screen.findByText(/Applies to acme\/infra are frozen/)).toBeInTheDocument();
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });

  it('keeps the freezes it showed and warns when a refresh fails', async () => {
    let loads = 0;
    const handler: Handler = (c) => {
      if (c.method === 'GET' && c.path === '/v1/freezes') {
        loads += 1;
        if (loads > 1) return json({ code: 'internal', message: 'database unavailable' }, 500);
        return json({ freezes: [serverFreeze, repoFreeze], can_freeze: true, can_freeze_server: false });
      }
      if (c.method === 'DELETE') return json({ ...repoFreeze, lifted_by: 'octocat' });
      return undefined;
    };
    renderWithApp(<Freezes repo="acme/infra" />, { handler });
    fireEvent.click(await screen.findByRole('button', { name: 'Lift freeze' }));
    expect(await screen.findByRole('alert')).toHaveTextContent(
      'Could not refresh the freezes; they may be out of date: database unavailable',
    );
    expect(within(screen.getByRole('region', { name: 'Freezes' })).getAllByRole('listitem')).toHaveLength(2);
  });

  it('loads the freezes again when one reaches its expiry', async () => {
    const expiring = { ...repoFreeze, expires_at: new Date(Date.now() + 100).toISOString() };
    const handler = serve([
      { freezes: [expiring], can_freeze: true, can_freeze_server: false },
      { freezes: [], can_freeze: true, can_freeze_server: false },
    ]);
    renderWithApp(<Freezes repo="acme/infra" />, { handler });
    expect(await screen.findByText(/Applies to acme\/infra are frozen/)).toBeInTheDocument();
    expect(await screen.findByRole('button', { name: 'Freeze applies…' }, { timeout: 3000 })).toBeInTheDocument();
    expect(screen.queryByText(/Applies to acme\/infra are frozen/)).not.toBeInTheDocument();
  });

  it('waits for an expiry further away than a timer can wait', async () => {
    const maxTimeout = 2 ** 31 - 1;
    const day = 24 * 60 * 60 * 1000;
    const start = Date.now();
    const expiring = { ...repoFreeze, expires_at: new Date(start + 30 * day).toISOString() };
    const timeouts = vi.spyOn(globalThis, 'setTimeout');
    const handler = serve([
      { freezes: [expiring], can_freeze: true, can_freeze_server: false },
      { freezes: [], can_freeze: true, can_freeze_server: false },
    ]);
    const { calls } = renderWithApp(<Freezes repo="acme/infra" />, { handler });
    expect(await screen.findByText(/Applies to acme\/infra are frozen/)).toBeInTheDocument();
    await waitFor(() => {
      expect(timeouts.mock.calls.some(([, ms]) => ms === maxTimeout)).toBe(true);
    });
    const capped = timeouts.mock.calls.find(([, ms]) => ms === maxTimeout);
    if (!capped) throw new Error('a capped timer');
    const loads = () => calls.filter((c) => c.method === 'GET' && c.path === '/v1/freezes').length;
    expect(loads()).toBe(1);

    vi.spyOn(Date, 'now').mockReturnValue(start + 29 * day);
    const before = timeouts.mock.calls.length;
    await act(() => {
      (capped[0] as () => void)();
    });
    expect(loads()).toBe(1);
    const rest = (ms: unknown) => typeof ms === 'number' && ms > day && ms < maxTimeout;
    await waitFor(() => {
      expect(timeouts.mock.calls.slice(before).some(([, ms]) => rest(ms))).toBe(true);
    });
    const rearmed = timeouts.mock.calls.slice(before).find(([, ms]) => rest(ms));
    if (!rearmed) throw new Error('a timer for the rest of the wait');
    await act(() => {
      (rearmed[0] as () => void)();
    });
    expect(await screen.findByRole('button', { name: 'Freeze applies…' })).toBeInTheDocument();
    expect(loads()).toBe(2);
  });

  it('loads the freezes again when the freeze it lifts is no longer active', async () => {
    let loads = 0;
    const handler: Handler = (c) => {
      if (c.method === 'GET' && c.path === '/v1/freezes') {
        loads += 1;
        return json({ freezes: loads > 1 ? [] : [repoFreeze], can_freeze: true, can_freeze_server: false });
      }
      if (c.method === 'DELETE') return json({ code: 'not_found', message: 'freeze f1 is not active' }, 404);
      return undefined;
    };
    renderWithApp(<Freezes repo="acme/infra" />, { handler });
    fireEvent.click(await screen.findByRole('button', { name: 'Lift freeze' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('freeze f1 is not active');
    expect(await screen.findByRole('button', { name: 'Freeze applies…' })).toBeInTheDocument();
    expect(screen.queryByText(/Applies to acme\/infra are frozen/)).not.toBeInTheDocument();
  });

  it('offers a server-wide freeze on the overview only to those who may set one', async () => {
    renderWithApp(<Freezes />, { handler: serve([{ freezes: [], can_freeze_server: true }]) });
    fireEvent.click(await screen.findByRole('button', { name: 'Freeze every repository…' }));
    expect(screen.getByRole('dialog', { name: 'Freeze applies of every repository' })).toBeInTheDocument();
  });
});
