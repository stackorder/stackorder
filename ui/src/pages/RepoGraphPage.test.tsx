import { fireEvent, screen, waitFor, within } from '@testing-library/preact';
import { describe, expect, it } from 'vitest';

import { Routes } from '../app';
import { ids } from '../fixtures';
import type { StackDetail } from '../api/types';
import { json, renderWithApp, type Handler } from '../test/render';
import { RepoGraphPage } from './RepoGraphPage';

const page = <RepoGraphPage owner="acme" repo="infra" />;

describe('RepoGraphPage', () => {
  it('renders the current graph with a legend, a run selector and the runs table', async () => {
    const { calls } = renderWithApp(page, { url: '/repos/acme/infra' });
    const graph = await screen.findByRole('group', { name: 'Dependency graph of acme/infra' });
    expect(within(graph).getAllByRole('link')).toHaveLength(8);
    expect(screen.getByRole('heading', { level: 1, name: 'acme/infra' })).toBeInTheDocument();
    expect(screen.getByText('4f9c2d1')).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: 'Legend' })).toBeInTheDocument();
    expect(screen.queryByRole('heading', { name: 'Affected set' })).not.toBeInTheDocument();

    const select = screen.getByLabelText('Replay run');
    await waitFor(() => {
      expect(within(select).getAllByRole('option')).toHaveLength(6);
    });
    expect(within(select).getAllByRole('option')[1]?.textContent).toMatch(/^7d9f1b3c · apply · PR #42 · failed · /);
    expect(await screen.findByRole('table', { name: 'Runs of acme/infra' })).toBeInTheDocument();
    expect(screen.getByRole('table', { name: 'Edges of acme/infra' })).toBeInTheDocument();
    expect(calls.find((c) => c.path === '/v1/repos/acme/infra/graph')?.search).toBe('');
    expect(calls.some((c) => c.path.startsWith('/v1/runs/'))).toBe(false);
  });

  it('shows the freeze of the repository and lets an admin lift it', async () => {
    const handler: Handler = (c) =>
      c.path === '/v1/freezes'
        ? json({
            freezes: [{ id: 'f1', repo: 'acme/infra', reason: 'incident 42', include_drift: false, created_by: 'alice', created_at: '2026-09-28T07:00:00Z' }],
            can_freeze: true,
            can_freeze_server: false,
          })
        : undefined;
    const { calls } = renderWithApp(page, { url: '/repos/acme/infra', handler });
    const banner = await screen.findByRole('region', { name: 'Freezes' });
    expect(banner).toHaveTextContent('Applies to acme/infra are frozen since');
    expect(within(banner).getByRole('button', { name: 'Lift freeze' })).toBeInTheDocument();
    expect(calls.find((c) => c.path === '/v1/freezes')?.search).toBe('?repo=acme%2Finfra');
  });

  it('replays a run: affected set, waves and statuses', async () => {
    const { calls } = renderWithApp(page, { url: `/repos/acme/infra?run=${ids.run}` });
    const panel = await screen.findByRole('region', { name: 'Affected set' });
    await within(panel).findByText('7d9f1b3c');
    expect(within(panel).getByText('5 affected stacks in 3 waves.')).toBeInTheDocument();
    const waves = within(panel).getAllByRole('heading', { level: 3 }).map((h) => h.textContent);
    expect(waves).toEqual(['Wave 0', 'Wave 1', 'Wave 2']);
    expect(within(panel).getByRole('link', { name: 'stacks/prod/apps' })).toHaveAttribute(
      'href',
      `/stacks/${ids.stacks['stacks/prod/apps'] ?? ''}`,
    );
    const graph = screen.getByRole('group', { name: 'Dependency graph of acme/infra' });
    expect(
      await within(graph).findByRole('link', { name: 'Stack stacks/prod/eks, status failed, wave 1, affected because dependent' }),
    ).toHaveClass('node--tone-danger');
    expect(within(graph).getByRole('link', { name: /^Module acme\/infra\/\/modules\/eks$/ })).toHaveClass('node--dimmed');
    expect(screen.getByLabelText('Replay run')).toHaveValue(ids.run);
    expect(calls.find((c) => c.path === '/v1/repos/acme/infra/graph')?.search).toBe(`?run=${ids.run}`);
    expect(calls.some((c) => c.path === `/v1/runs/${ids.run}`)).toBe(true);
  });

  it('keeps the replay when the run detail cannot be loaded', async () => {
    renderWithApp(page, {
      url: `/repos/acme/infra?run=${ids.run}`,
      handler: (c) => (c.path.startsWith('/v1/runs/') ? json({ code: 'forbidden', message: 'no access' }, 403) : undefined),
    });
    expect(await screen.findByText('Stack statuses are unavailable: no access')).toBeInTheDocument();
    expect(screen.getByRole('link', { name: 'Stack stacks/prod/eks, wave 1, affected because dependent' })).toBeInTheDocument();
  });

  it('selecting a run puts it in the URL and fetches its replay', async () => {
    const { calls } = renderWithApp(page, { url: '/repos/acme/infra?ref=3f2a9c1' });
    const select = await screen.findByLabelText('Replay run');
    await waitFor(() => {
      expect(within(select).getAllByRole('option')).toHaveLength(6);
    });
    fireEvent.change(select, { target: { value: ids.planRun } });
    await waitFor(() => {
      expect(window.location.search).toBe(`?ref=3f2a9c1&run=${ids.planRun}`);
    });
    await screen.findByRole('region', { name: 'Affected set' });
    expect(calls.some((c) => c.path === '/v1/repos/acme/infra/graph' && c.search === `?ref=3f2a9c1&run=${ids.planRun}`)).toBe(true);
  });

  it('submitting a ref reloads the graph at that ref', async () => {
    const { calls } = renderWithApp(page, { url: '/repos/acme/infra' });
    const input = await screen.findByLabelText('Ref');
    expect(input).toHaveAttribute('placeholder', 'commit SHA or default');
    expect(input).toHaveAccessibleDescription(
      'A full commit SHA, a unique prefix of at least 7 characters, or default for the default branch. Branch names are not supported; leave it empty for the current graph.',
    );
    fireEvent.input(input, { target: { value: ' 3f2a9c1 ' } });
    fireEvent.submit(input);
    await waitFor(() => {
      expect(window.location.search).toBe('?ref=3f2a9c1');
    });
    await waitFor(() => {
      expect(calls.some((c) => c.search === '?ref=3f2a9c1')).toBe(true);
    });
  });

  it('shows why the server refused a ref', async () => {
    const reason = '"main" is not a commit SHA, a SHA prefix of at least 7 characters or "default"; branch names are not supported';
    renderWithApp(page, {
      url: '/repos/acme/infra?ref=main',
      handler: (c) =>
        c.path === '/v1/repos/acme/infra/graph'
          ? json({ code: 'invalid', message: `invalid ref: ${reason}`, details: { field: 'ref', reason } }, 400)
          : undefined,
    });
    expect(await screen.findByRole('alert')).toHaveTextContent(`invalid ref: ${reason}`);
  });

  it('shows the ref of the current address after going back', async () => {
    renderWithApp(<Routes />, { url: '/repos/acme/infra' });
    const input = await screen.findByLabelText('Ref');
    fireEvent.input(input, { target: { value: 'default' } });
    fireEvent.submit(input);
    await waitFor(() => {
      expect(window.location.search).toBe('?ref=default');
    });
    window.history.back();
    await waitFor(() => {
      expect(window.location.search).toBe('');
    });
    await waitFor(() => {
      expect(screen.getByLabelText('Ref')).toHaveValue('');
    });
  });

  it('navigates to a stack page when a stack node is activated', async () => {
    renderWithApp(page, { url: '/repos/acme/infra' });
    const node = await screen.findByRole('link', { name: 'Stack stacks/prod/eks' });
    fireEvent.keyDown(node, { key: 'Enter' });
    await waitFor(() => {
      expect(window.location.pathname).toBe(`/stacks/${ids.stack}`);
    });
  });

  it('navigates to the module list filtered by the module when a module node is clicked', async () => {
    renderWithApp(page, { url: '/repos/acme/infra' });
    fireEvent.click(await screen.findByRole('link', { name: 'Module acme/terraform-modules//eks-addons@v0.8.0' }));
    await waitFor(() => {
      expect(window.location.pathname + window.location.search).toBe(
        `/modules?q=${encodeURIComponent('acme/terraform-modules//eks-addons')}`,
      );
    });
  });

  it('shows a not-found state for an unknown repository', async () => {
    renderWithApp(<RepoGraphPage owner="acme" repo="nope" />, { url: '/repos/acme/nope' });
    expect(await screen.findByRole('heading', { name: 'Not found' })).toBeInTheDocument();
    expect(screen.getByText('This repository does not exist or you do not have access to it.')).toBeInTheDocument();
  });

  it('lists removed stacks with resources left and acknowledges one with a reason', async () => {
    const legacy: StackDetail = {
      id: 'b6f1c2d3-4e5f-4a6b-8c7d-9e0f1a2b3c4d',
      repo: 'acme/infra',
      key: 'stacks/prod/legacy',
      path: 'stacks/prod/legacy',
      removed_at: '2026-12-20T10:00:00Z',
      removed_with_resources: true,
    };
    let acknowledged = false;
    const handler: Handler = (c) => {
      if (c.method === 'POST' && c.path === `/v1/stacks/${legacy.id}/acknowledge-removal`) {
        acknowledged = true;
        return json({ ...legacy, removed_with_resources: undefined });
      }
      if (c.path === '/v1/repos/acme/infra/stacks' && new URLSearchParams(c.search).get('removed_with_resources') === 'true') {
        return json({ items: acknowledged ? [] : [legacy] });
      }
      return undefined;
    };
    const { calls } = renderWithApp(page, { url: '/repos/acme/infra', handler });
    const section = await screen.findByRole('region', { name: 'Removed, resources left' });
    const table = within(section).getByRole('table', { name: 'Removed stacks of acme/infra with resources left' });
    expect(within(table).getByRole('link', { name: 'stacks/prod/legacy' })).toHaveAttribute('href', `/stacks/${legacy.id}`);

    fireEvent.click(within(table).getByRole('button', { name: 'Acknowledge the removal of stacks/prod/legacy…' }));
    const dialog = screen.getByRole('dialog', { name: 'Acknowledge the removal of stacks/prod/legacy' });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Acknowledge' }));
    expect(within(dialog).getByRole('alert')).toHaveTextContent('Say what happened to the resources');
    expect(calls.some((c) => c.method === 'POST')).toBe(false);

    fireEvent.input(within(dialog).getByLabelText('Reason'), { target: { value: ' destroyed with terraform destroy ' } });
    expect(within(dialog).queryByRole('alert')).not.toBeInTheDocument();
    expect(within(dialog).getByLabelText('Reason')).not.toHaveAttribute('aria-invalid');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Acknowledge' }));
    expect(await within(section).findByText('Acknowledged the removal of stacks/prod/legacy.')).toBeInTheDocument();
    expect(calls.find((c) => c.method === 'POST')?.body).toEqual({
      reason: 'destroyed with terraform destroy',
      removed_at: '2026-12-20T10:00:00Z',
    });
    await waitFor(() => {
      expect(within(section).queryByRole('table')).not.toBeInTheDocument();
    });
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
  });

  it('keeps a newer dialog open when an earlier acknowledgement finishes', async () => {
    const legacy: StackDetail = {
      id: 'b6f1c2d3-4e5f-4a6b-8c7d-9e0f1a2b3c4d',
      repo: 'acme/infra',
      key: 'stacks/prod/legacy',
      path: 'stacks/prod/legacy',
      removed_at: '2026-12-20T10:00:00Z',
      removed_with_resources: true,
    };
    const old: StackDetail = { ...legacy, id: 'c7a2d3e4-5f6a-4b7c-8d9e-0f1a2b3c4d5e', key: 'stacks/prod/old', path: 'stacks/prod/old' };
    let finish: (r: Response) => void = () => undefined;
    let acknowledged = false;
    const handler: Handler = (c) => {
      if (c.method === 'POST' && c.path === `/v1/stacks/${legacy.id}/acknowledge-removal`) {
        return new Promise<Response>((resolve) => {
          finish = (r) => {
            acknowledged = true;
            resolve(r);
          };
        });
      }
      if (c.path === '/v1/repos/acme/infra/stacks' && new URLSearchParams(c.search).get('removed_with_resources') === 'true') {
        return json({ items: acknowledged ? [old] : [legacy, old] });
      }
      return undefined;
    };
    renderWithApp(page, { url: '/repos/acme/infra', handler });
    const section = await screen.findByRole('region', { name: 'Removed, resources left' });
    fireEvent.click(await within(section).findByRole('button', { name: 'Acknowledge the removal of stacks/prod/legacy…' }));
    const first = screen.getByRole('dialog', { name: 'Acknowledge the removal of stacks/prod/legacy' });
    fireEvent.input(within(first).getByLabelText('Reason'), { target: { value: 'destroyed' } });
    fireEvent.click(within(first).getByRole('button', { name: 'Acknowledge' }));
    fireEvent.click(within(first).getByRole('button', { name: 'Cancel' }));

    fireEvent.click(within(section).getByRole('button', { name: 'Acknowledge the removal of stacks/prod/old…' }));
    const second = screen.getByRole('dialog', { name: 'Acknowledge the removal of stacks/prod/old' });
    fireEvent.input(within(second).getByLabelText('Reason'), { target: { value: 'moved to stacks/prod/new' } });
    finish(json({ ...legacy, removed_with_resources: undefined }));

    expect(await within(section).findByText('Acknowledged the removal of stacks/prod/legacy.')).toBeInTheDocument();
    await waitFor(() => {
      expect(within(section).queryByRole('link', { name: 'stacks/prod/legacy' })).not.toBeInTheDocument();
    });
    expect(screen.getByRole('dialog', { name: 'Acknowledge the removal of stacks/prod/old' })).toBeInTheDocument();
    expect(within(second).getByLabelText('Reason')).toHaveValue('moved to stacks/prod/new');
    expect(within(second).getByRole('button', { name: 'Acknowledge' })).toBeEnabled();
  });

  it('says when the list could not be refreshed after an acknowledgement and retries', async () => {
    const legacy: StackDetail = {
      id: 'b6f1c2d3-4e5f-4a6b-8c7d-9e0f1a2b3c4d',
      repo: 'acme/infra',
      key: 'stacks/prod/legacy',
      path: 'stacks/prod/legacy',
      removed_at: '2026-12-20T10:00:00Z',
      removed_with_resources: true,
    };
    let lists = 0;
    const handler: Handler = (c) => {
      if (c.method === 'POST' && c.path === `/v1/stacks/${legacy.id}/acknowledge-removal`) {
        return json({ ...legacy, removed_with_resources: undefined });
      }
      if (c.path === '/v1/repos/acme/infra/stacks' && new URLSearchParams(c.search).get('removed_with_resources') === 'true') {
        lists += 1;
        if (lists === 2) return json({ code: 'internal', message: 'database unavailable' }, 500);
        return json({ items: lists === 1 ? [legacy] : [] });
      }
      return undefined;
    };
    renderWithApp(page, { url: '/repos/acme/infra', handler });
    const section = await screen.findByRole('region', { name: 'Removed, resources left' });
    fireEvent.click(await within(section).findByRole('button', { name: 'Acknowledge the removal of stacks/prod/legacy…' }));
    const dialog = screen.getByRole('dialog', { name: 'Acknowledge the removal of stacks/prod/legacy' });
    fireEvent.input(within(dialog).getByLabelText('Reason'), { target: { value: 'destroyed' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Acknowledge' }));

    const alert = await within(section).findByRole('alert');
    expect(alert).toHaveTextContent('The list could not be refreshed: database unavailable');
    expect(within(section).getByRole('link', { name: 'stacks/prod/legacy' })).toBeInTheDocument();
    fireEvent.click(within(alert).getByRole('button', { name: 'Try again' }));
    await waitFor(() => {
      expect(within(section).queryByRole('table')).not.toBeInTheDocument();
    });
    expect(within(section).queryByRole('alert')).not.toBeInTheDocument();
  });

  it('shows no removed section when no stack left resources behind', async () => {
    const { calls } = renderWithApp(page, { url: '/repos/acme/infra' });
    await screen.findByRole('group', { name: 'Dependency graph of acme/infra' });
    await waitFor(() => {
      expect(calls.some((c) => c.path === '/v1/repos/acme/infra/stacks' && c.search.includes('removed_with_resources=true'))).toBe(true);
    });
    expect(screen.queryByRole('region', { name: 'Removed, resources left' })).not.toBeInTheDocument();
  });
});
