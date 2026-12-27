import { fireEvent, screen, waitFor, within } from '@testing-library/preact';
import { describe, expect, it, vi } from 'vitest';

import { Routes } from '../app';
import type { Run } from '../api/types';
import { clone, fullPlanText, ids, run, truncatedPlanStack } from '../fixtures';
import { json, renderWithApp } from '../test/render';
import { REFRESH_MS, RunPage, runWaves } from './RunPage';

const url = `/runs/${ids.run}`;
const page = <RunPage id={ids.run} />;

describe('runWaves', () => {
  it.each<[string, Pick<Run, 'waves' | 'stacks'>, string[][]]>([
    ['the fixture run', run, [['stacks/prod/vpc', 'stacks/staging/vpc'], ['stacks/prod/eks', 'stacks/staging/eks'], ['stacks/prod/apps']]],
    ['declared waves with no stacks yet', { waves: 2 }, [[], []]],
    [
      'stacks beyond the declared count',
      { waves: 1, stacks: [{ stack_id: 'x', key: 'b', path: 'b', wave: 1, status: 'pending' }] },
      [[], ['b']],
    ],
  ])('%s', (_name, r, want) => {
    expect(runWaves(r).map((w) => w.stacks.map((s) => s.key))).toEqual(want);
  });
});

describe('RunPage', () => {
  it('shows the status header with PR, commit and graph links', async () => {
    renderWithApp(page, { url });
    const heading = await screen.findByRole('heading', { level: 1 });
    expect(heading).toHaveTextContent('Run 7d9f1b3c failed');
    expect(within(heading).getByText('failed')).toHaveClass('badge--danger');
    expect(screen.getByText('apply · PR #42')).toBeInTheDocument();
    expect(screen.getByRole('link', { name: '#42' })).toHaveAttribute('href', 'https://github.com/acme/infra/pull/42');
    expect(screen.getByRole('link', { name: '4f9c2d1' })).toHaveAttribute(
      'href',
      'https://github.com/acme/infra/commit/4f9c2d1e8b7a6c5d3e2f1a0b9c8d7e6f5a4b3c2d',
    );
    expect(screen.getByRole('link', { name: 'View in graph' })).toHaveAttribute('href', `/repos/acme/infra?run=${ids.run}`);
    expect(screen.getByText('15m 2s')).toBeInTheDocument();
    expect(screen.getByRole('list', { name: 'Run warnings' })).toHaveTextContent('stacks/prod/apps is blocked');
    expect(screen.queryByText(/Refreshing every/)).not.toBeInTheDocument();
  });

  it('says when an apply broke glass, with its reason and the gate failures it overrode', async () => {
    const broke = clone(run);
    broke.requested_by = 'alice';
    broke.break_glass = {
      reason: 'INC-42: NAT gateway down.\nThe on-call engineer is the only reviewer.',
      overridden: [
        { layer: 2, name: 'four eyes', reason: 'alice opened this pull request' },
        { layer: 4, stacks: ['stacks/prod/vpc'], reason: 'check `policy` failed' },
      ],
    };
    renderWithApp(page, { url, handler: (c) => (c.path === `/v1/runs/${ids.run}` ? json(broke) : undefined) });
    const section = await screen.findByRole('region', { name: 'Break-glass apply' });
    expect(section).toHaveTextContent('alice started this apply with stackorder break-glass past the apply gate failures below.');
    expect(section.querySelector('blockquote')?.textContent).toBe('INC-42: NAT gateway down.\nThe on-call engineer is the only reviewer.');
    expect(within(section).getAllByRole('listitem').map((li) => li.textContent)).toEqual([
      'Layer 2, four eyes: alice opened this pull request',
      'Layer 4 (stacks/prod/vpc): check `policy` failed',
    ]);
  });

  it('shows who waived a failed check, and why, beside the verdict', async () => {
    const waived = clone(run);
    const eks = waived.stacks?.find((s) => s.key === 'stacks/prod/eks');
    if (!eks) throw new Error('fixture lacks stacks/prod/eks');
    eks.checks = [
      {
        name: 'policy',
        status: 'fail',
        summary: '1 violation',
        updated_at: '2026-09-28T08:41:12Z',
        waiver: { waived_by: 'alice', reason: 'SEC-7: temporary rule', summary: '1 violation', waived_at: '2026-09-28T09:00:00Z' },
      },
      { name: 'cost', status: 'fail', summary: 'over budget', updated_at: '2026-09-28T08:41:12Z' },
    ];
    renderWithApp(page, { url, handler: (c) => (c.path === `/v1/runs/${ids.run}` ? json(waived) : undefined) });
    fireEvent.click(await screen.findByRole('button', { name: 'Details of stacks/prod/eks' }));
    const checks = within(screen.getByRole('dialog', { name: 'stacks/prod/eks' })).getByRole('table', { name: 'Checks on stacks/prod/eks' });
    const [policy, cost] = within(checks).getAllByRole('row').slice(1);
    expect(policy).toHaveTextContent('waived by alice');
    expect(policy).toHaveTextContent('1 violationWaived with stackorder waive: SEC-7: temporary rule');
    expect(cost).not.toHaveTextContent('waived');
  });

  it('shows no break-glass section on an ordinary run', async () => {
    renderWithApp(page, { url });
    await screen.findByRole('heading', { level: 1 });
    expect(screen.queryByRole('region', { name: 'Break-glass apply' })).not.toBeInTheDocument();
  });

  it('links the PR and commit on the GitHub host of the job logs, not the run page URL', async () => {
    const ghes = clone(run);
    for (const s of ghes.stacks ?? []) if (s.job_url) s.job_url = s.job_url.replace('https://github.com', 'https://ghe.acme.dev');
    renderWithApp(page, { url, handler: (c) => (c.path === `/v1/runs/${ids.run}` ? json(ghes) : undefined) });
    expect(await screen.findByRole('link', { name: '#42' })).toHaveAttribute('href', 'https://ghe.acme.dev/acme/infra/pull/42');
    expect(screen.getByRole('link', { name: '4f9c2d1' })).toHaveAttribute(
      'href',
      'https://ghe.acme.dev/acme/infra/commit/4f9c2d1e8b7a6c5d3e2f1a0b9c8d7e6f5a4b3c2d',
    );
    for (const a of document.querySelectorAll('a[href]')) {
      expect(a.getAttribute('href')).not.toContain('stackorder.example.com');
    }
  });

  it('lays out the three waves with per-stack results and job logs', async () => {
    renderWithApp(page, { url });
    await screen.findByRole('heading', { level: 1 });
    const wave = (n: number) => within(screen.getByRole('region', { name: `Wave ${String(n)}` }));
    expect(wave(0).getAllByRole('article').map((a) => a.querySelector('h3')?.textContent)).toEqual([
      'stacks/prod/vpc',
      'stacks/staging/vpc',
    ]);
    const eks = within(wave(1).getByRole('article', { name: 'stacks/prod/eks' }));
    expect(eks.getByText('failed')).toBeInTheDocument();
    expect(eks.getByText('0 to add, 1 to change, 0 to destroy, 1 to replace')).toBeInTheDocument();
    expect(eks.getByRole('link', { name: 'Job log' })).toHaveAttribute(
      'href',
      'https://github.com/acme/infra/actions/runs/17438203/job/48902313',
    );
    expect(eks.getByRole('link', { name: 'stacks/prod/eks' })).toHaveAttribute('href', `/stacks/${ids.stack}`);
    const apps = within(wave(2).getByRole('article', { name: 'stacks/prod/apps' }));
    expect(apps.getByText('blocked')).toHaveClass('badge--warning');
    expect(apps.getByText('No changes')).toBeInTheDocument();
    expect(apps.queryByRole('link', { name: 'Job log' })).not.toBeInTheDocument();
    expect(apps.getByText('production · reads state')).toBeInTheDocument();
  });

  it('opens the details drawer with the plan, checks and resources', async () => {
    renderWithApp(page, { url });
    fireEvent.click(await screen.findByRole('button', { name: 'Details of stacks/prod/eks' }));
    const drawer = screen.getByRole('dialog', { name: 'stacks/prod/eks' });
    const plan = within(drawer).getByLabelText('Plan output of stacks/prod/eks');
    expect(plan.tagName).toBe('PRE');
    expect(plan.textContent).toContain('Error: waiting for EKS Node Group (prod:default) update');
    expect(within(drawer).getByText('module.eks.aws_launch_template.nodes')).toBeInTheDocument();
    const checks = within(drawer).getByRole('table', { name: 'Checks on stacks/prod/eks' });
    expect(within(checks).getByText('warn')).toHaveClass('badge--warning');
    expect(within(checks).getByRole('link', { name: '+$62.40/month' })).toHaveAttribute(
      'href',
      'https://dashboard.infracost.io/org/acme/runs/7732',
    );
    expect(within(drawer).getByText('Exit code').nextElementSibling).toHaveTextContent('1');
    expect(within(drawer).getByText('Planned with').nextElementSibling).toHaveTextContent('tofu 1.10.6');
    expect(within(drawer).getByText('11m 47s')).toBeInTheDocument();
    fireEvent.click(within(drawer).getByRole('button', { name: 'Close' }));
    await waitFor(() => {
      expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    });
  });

  it('shows the instance and workspace of a stack in the details drawer', async () => {
    const withInstance: Run = clone(run);
    const eks = withInstance.stacks?.find((s) => s.key === 'stacks/prod/eks');
    if (eks) {
      eks.instance = 'blue';
      eks.workspace = 'blue-ws';
    }
    renderWithApp(page, { url, handler: (c) => (c.path === `/v1/runs/${ids.run}` ? json(withInstance) : undefined) });
    fireEvent.click(await screen.findByRole('button', { name: 'Details of stacks/prod/eks' }));
    const drawer = screen.getByRole('dialog', { name: 'stacks/prod/eks' });
    expect(within(drawer).getByText('Instance').nextElementSibling).toHaveTextContent('blue');
    expect(within(drawer).getByText('Workspace').nextElementSibling).toHaveTextContent('blue-ws');
  });

  it('lists the resources a stack forgets in the details drawer', async () => {
    const withForget: Run = clone(run);
    const eks = withForget.stacks?.find((s) => s.key === 'stacks/prod/eks');
    if (eks) eks.summary = { adds: 0, changes: 0, destroys: 0, replaces: 0, forgets: 1, forgotten: ['aws_cloudwatch_log_group.old'] };
    renderWithApp(page, { url, handler: (c) => (c.path === `/v1/runs/${ids.run}` ? json(withForget) : undefined) });
    fireEvent.click(await screen.findByRole('button', { name: 'Details of stacks/prod/eks' }));
    const drawer = screen.getByRole('dialog', { name: 'stacks/prod/eks' });
    expect(within(drawer).getByText('Forgotten').nextElementSibling).toHaveTextContent('aws_cloudwatch_log_group.old');
  });

  it('leaves out the instance and workspace of a stack that has neither', async () => {
    renderWithApp(page, { url });
    fireEvent.click(await screen.findByRole('button', { name: 'Details of stacks/prod/eks' }));
    const drawer = screen.getByRole('dialog', { name: 'stacks/prod/eks' });
    expect(within(drawer).queryByText('Instance')).not.toBeInTheDocument();
    expect(within(drawer).queryByText('Workspace')).not.toBeInTheDocument();
  });

  it('leaves out the tool of a stack whose plan recorded no version', async () => {
    const withoutVersion: Run = clone(run);
    const eks = withoutVersion.stacks?.find((s) => s.key === 'stacks/prod/eks');
    if (eks) {
      delete eks.tool;
      delete eks.tool_version;
    }
    renderWithApp(page, { url, handler: (c) => (c.path === `/v1/runs/${ids.run}` ? json(withoutVersion) : undefined) });
    fireEvent.click(await screen.findByRole('button', { name: 'Details of stacks/prod/eks' }));
    const drawer = screen.getByRole('dialog', { name: 'stacks/prod/eks' });
    expect(within(drawer).queryByText('Planned with')).not.toBeInTheDocument();
  });

  it('does not name a tool the plan did not record', async () => {
    const versionOnly: Run = clone(run);
    const eks = versionOnly.stacks?.find((s) => s.key === 'stacks/prod/eks');
    if (eks) {
      delete eks.tool;
    }
    renderWithApp(page, { url, handler: (c) => (c.path === `/v1/runs/${ids.run}` ? json(versionOnly) : undefined) });
    fireEvent.click(await screen.findByRole('button', { name: 'Details of stacks/prod/eks' }));
    const drawer = screen.getByRole('dialog', { name: 'stacks/prod/eks' });
    expect(within(drawer).getByText('Planned with').nextElementSibling).toHaveTextContent(/^1\.10\.6$/);
  });

  it('says which plans skipped refresh', async () => {
    const withoutRefresh: Run = clone(run);
    const eks = withoutRefresh.stacks?.find((s) => s.key === 'stacks/prod/eks');
    if (eks) eks.no_refresh = true;
    renderWithApp(page, { url, handler: (c) => (c.path === `/v1/runs/${ids.run}` ? json(withoutRefresh) : undefined) });
    const card = (await screen.findByRole('heading', { name: 'stacks/prod/eks' })).closest('article');
    const vpc = screen.getByRole('heading', { name: 'stacks/prod/vpc' }).closest('article');
    if (!card || !vpc) throw new Error('stack cards not found');
    expect(within(card).getByText(/without refresh/)).toBeInTheDocument();
    expect(within(vpc).queryByText(/without refresh/)).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Details of stacks/prod/eks' }));
    const drawer = screen.getByRole('dialog', { name: 'stacks/prod/eks' });
    expect(within(drawer).getByText(/Planned without refresh/)).toBeInTheDocument();
  });

  it('explains a plan that failed on a held state lock, with its probable holder and error', async () => {
    const locked: Run = clone(run);
    const eks = locked.stacks?.find((s) => s.key === 'stacks/prod/eks');
    if (!eks) throw new Error('fixture stack missing');
    eks.status = 'failed';
    eks.error_text = 'terraform plan exited with code 1: Error: Error acquiring the state lock';
    eks.state_lock = {
      id: '5f1c0d2e',
      path: 'acme-state/prod/eks.tfstate',
      operation: 'OperationTypePlan',
      who: 'runner@fv-az1234-567',
      version: '1.10.5',
      created: '2026-09-28T06:00:00Z',
      tool: 'tofu',
      holder: { run_id: ids.planRun, mode: 'plan', status: 'unknown', job_url: 'https://github.com/acme/infra/actions/runs/9/job/1' },
    };
    renderWithApp(page, { url, handler: (c) => (c.path === `/v1/runs/${ids.run}` ? json(locked) : undefined) });
    const card = (await screen.findByRole('heading', { name: 'stacks/prod/eks' })).closest('article');
    const vpc = screen.getByRole('heading', { name: 'stacks/prod/vpc' }).closest('article');
    if (!card || !vpc) throw new Error('stack cards not found');
    expect(within(card).getByText(/state lock held/)).toBeInTheDocument();
    expect(within(vpc).queryByText(/state lock held/)).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Details of stacks/prod/eks' }));
    const drawer = screen.getByRole('dialog', { name: 'stacks/prod/eks' });
    const note = within(drawer).getByRole('note', { name: 'State lock held' });
    expect(within(note).getByText('5f1c0d2e')).toBeInTheDocument();
    expect(within(note).getByText('runner@fv-az1234-567')).toBeInTheDocument();
    expect(within(note).getByText('tofu force-unlock 5f1c0d2e')).toBeInTheDocument();
    expect(note).toHaveTextContent(
      "tofu force-unlock 5f1c0d2e from the stack's directory, initialized with the backend configuration and the workspace its job used, then retry.",
    );
    expect(within(note).getByRole('link', { name: '2c4e6a80' })).toHaveAttribute('href', `/runs/${ids.planRun}`);
    expect(within(note).getByRole('link', { name: 'job log' })).toHaveAttribute('href', 'https://github.com/acme/infra/actions/runs/9/job/1');
    expect(within(note).getByRole('link', { name: 'State lock held' })).toHaveAttribute(
      'href',
      'https://docs.stackorder.io/operations/troubleshooting#state-lock-held',
    );
    expect(within(drawer).getByLabelText('Error of stacks/prod/eks')).toHaveTextContent('Error acquiring the state lock');
  });

  it('names both tools when the lock does not say which one failed', async () => {
    const locked: Run = clone(run);
    const eks = locked.stacks?.find((s) => s.key === 'stacks/prod/eks');
    if (!eks) throw new Error('fixture stack missing');
    eks.status = 'failed';
    eks.state_lock = { id: 'abc' };
    renderWithApp(page, { url, handler: (c) => (c.path === `/v1/runs/${ids.run}` ? json(locked) : undefined) });
    fireEvent.click(await screen.findByRole('button', { name: 'Details of stacks/prod/eks' }));
    const note = within(screen.getByRole('dialog', { name: 'stacks/prod/eks' })).getByRole('note', { name: 'State lock held' });
    expect(within(note).getByText('terraform force-unlock abc')).toBeInTheDocument();
    expect(within(note).getByText('tofu force-unlock abc')).toBeInTheDocument();
    expect(within(note).queryByText('Probably held by')).not.toBeInTheDocument();
  });

  it('quotes a lock id the shell would interpret in the unlock command', async () => {
    const locked: Run = clone(run);
    const eks = locked.stacks?.find((s) => s.key === 'stacks/prod/eks');
    if (!eks) throw new Error('fixture stack missing');
    eks.status = 'failed';
    eks.state_lock = { id: "$(id)'x", tool: 'tofu' };
    renderWithApp(page, { url, handler: (c) => (c.path === `/v1/runs/${ids.run}` ? json(locked) : undefined) });
    fireEvent.click(await screen.findByRole('button', { name: 'Details of stacks/prod/eks' }));
    const note = within(screen.getByRole('dialog', { name: 'stacks/prod/eks' })).getByRole('note', { name: 'State lock held' });
    expect(within(note).getByText("tofu force-unlock '$(id)'\\''x'")).toBeInTheDocument();
  });

  it('says which drift checks skipped refresh', async () => {
    const drift: Run = clone(run);
    drift.mode = 'drift';
    const eks = drift.stacks?.find((s) => s.key === 'stacks/prod/eks');
    if (eks) eks.no_refresh = true;
    renderWithApp(page, { url, handler: (c) => (c.path === `/v1/runs/${ids.run}` ? json(drift) : undefined) });
    fireEvent.click(await screen.findByRole('button', { name: 'Details of stacks/prod/eks' }));
    const drawer = screen.getByRole('dialog', { name: 'stacks/prod/eks' });
    expect(within(drawer).getByText(/Checked without refresh/)).toHaveTextContent(/TF_CLI_ARGS or TF_CLI_ARGS_plan made/);
  });

  it('marks a requested replacement and names what the plan does not replace', async () => {
    const replaced: Run = clone(run);
    const eks = replaced.stacks?.find((s) => s.key === 'stacks/prod/eks');
    if (!eks) throw new Error('stack not found');
    eks.variant = { replace: ['aws_instance.web', 'aws_instance.gone'], requested_by: 'alice' };
    eks.summary = { adds: 0, changes: 0, destroys: 0, replaces: 1, replaced: ['aws_instance.web'] };
    renderWithApp(page, { url, handler: (c) => (c.path === `/v1/runs/${ids.run}` ? json(replaced) : undefined) });
    const card = (await screen.findByRole('heading', { name: 'stacks/prod/eks' })).closest('article');
    const vpc = screen.getByRole('heading', { name: 'stacks/prod/vpc' }).closest('article');
    if (!card || !vpc) throw new Error('stack cards not found');
    expect(within(card).getByText(/replacement requested/)).toBeInTheDocument();
    expect(within(vpc).queryByText(/replacement requested/)).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Details of stacks/prod/eks' }));
    const drawer = screen.getByRole('dialog', { name: 'stacks/prod/eks' });
    expect(within(drawer).getByText(/Replacement requested by alice/)).toBeInTheDocument();
    const items = within(drawer)
      .getAllByRole('listitem')
      .map((li) => li.textContent);
    expect(items).toContain('aws_instance.web');
    expect(items).toContain('aws_instance.gone (not replaced by this plan)');
  });

  it('marks a refresh-only plan and counts what changed outside Terraform', async () => {
    const refreshed: Run = clone(run);
    const eks = refreshed.stacks?.find((s) => s.key === 'stacks/prod/eks');
    if (!eks) throw new Error('stack not found');
    eks.variant = { refresh_only: true, requested_by: 'alice' };
    eks.summary = { adds: 0, changes: 0, destroys: 0, replaces: 0, drifts: 2, drifted: ['aws_s3_bucket.old', 'aws_security_group.web'] };
    renderWithApp(page, { url, handler: (c) => (c.path === `/v1/runs/${ids.run}` ? json(refreshed) : undefined) });
    const card = (await screen.findByRole('heading', { name: 'stacks/prod/eks' })).closest('article');
    if (!card) throw new Error('stack card not found');
    expect(within(card).getByText(/refresh-only/)).toBeInTheDocument();
    expect(within(card).getByText('2 changed outside')).toBeInTheDocument();
    expect(within(card).queryByText('No changes')).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Details of stacks/prod/eks' }));
    const drawer = screen.getByRole('dialog', { name: 'stacks/prod/eks' });
    expect(within(drawer).getByText(/Refresh-only plan requested by alice/)).toBeInTheDocument();
    expect(within(drawer).getByText('Changed outside Terraform or OpenTofu')).toBeInTheDocument();
    expect(within(drawer).getByText('aws_s3_bucket.old')).toBeInTheDocument();
  });

  it('says nothing about refresh for a plan that refreshed', async () => {
    renderWithApp(page, { url });
    fireEvent.click(await screen.findByRole('button', { name: 'Details of stacks/prod/eks' }));
    const drawer = screen.getByRole('dialog', { name: 'stacks/prod/eks' });
    expect(within(drawer).queryByText(/without refresh/)).not.toBeInTheDocument();
  });

  it('explains why a stack has no plan text', async () => {
    renderWithApp(page, { url });
    fireEvent.click(await screen.findByRole('button', { name: 'Details of stacks/prod/apps' }));
    const drawer = screen.getByRole('dialog', { name: 'stacks/prod/apps' });
    expect(within(drawer).getByText(/No plan text was recorded/)).toBeInTheDocument();
  });

  it('warns when the plan text was truncated', async () => {
    const truncated = clone(run);
    const first = truncated.stacks?.[0];
    if (first) first.truncated = true;
    renderWithApp(page, { url, handler: (c) => (c.path === url.replace('/runs', '/v1/runs') ? json(truncated) : undefined) });
    fireEvent.click(await screen.findByRole('button', { name: 'Details of stacks/prod/vpc' }));
    expect(screen.getByText(/truncated at 256 KB/)).toBeInTheDocument();
    expect(screen.getByRole('link', { name: 'The job log has the full plan.' })).toBeInTheDocument();
  });

  it('loads the full plan from the artifact bucket when the stored text was cut', async () => {
    const { calls } = renderWithApp(page, { url });
    fireEvent.click(await screen.findByRole('button', { name: `Details of ${truncatedPlanStack}` }));
    const drawer = screen.getByRole('dialog', { name: truncatedPlanStack });
    expect(await within(drawer).findByText("The full plan, from the server's artifact bucket.")).toBeInTheDocument();
    expect(within(drawer).getByLabelText(`Plan output of ${truncatedPlanStack}`).textContent).toBe(fullPlanText);
    expect(within(drawer).queryByText(/truncated at 256 KB/)).not.toBeInTheDocument();
    const planPath = `/v1/runs/${ids.run}/stacks/${encodeURIComponent(truncatedPlanStack)}/plan`;
    expect(calls.filter((c) => c.path === planPath)).toHaveLength(1);

    fireEvent.click(within(drawer).getByRole('button', { name: 'Close' }));
    fireEvent.click(screen.getByRole('button', { name: 'Details of stacks/prod/vpc' }));
    const vpcDrawer = screen.getByRole('dialog', { name: 'stacks/prod/vpc' });
    expect(within(vpcDrawer).getByLabelText('Plan output of stacks/prod/vpc')).toHaveTextContent('Plan: 0 to add, 2 to change, 0 to destroy.');
    expect(calls.filter((c) => c.path.endsWith('/plan'))).toHaveLength(1);
  });

  it('keeps the stored beginning when the full plan cannot be loaded', async () => {
    const message = `the full plan text of ${truncatedPlanStack} in run ${ids.run} is no longer in the artifact bucket`;
    renderWithApp(page, {
      url,
      handler: (c) => (c.path.endsWith('/plan') ? json({ code: 'not_found', message }, 404) : undefined),
    });
    fireEvent.click(await screen.findByRole('button', { name: `Details of ${truncatedPlanStack}` }));
    const drawer = screen.getByRole('dialog', { name: truncatedPlanStack });
    expect(await within(drawer).findByText(/the full plan could not be loaded/)).toHaveTextContent(message);
    expect(within(drawer).getByRole('link', { name: 'The job log has the full plan.' })).toBeInTheDocument();
    expect(within(drawer).getByLabelText(`Plan output of ${truncatedPlanStack}`).textContent).not.toContain('Plan: 0 to add');
  });

  it('loads the full plan when Postgres no longer keeps its beginning', async () => {
    const pruned = clone(run);
    const cut = pruned.stacks?.find((s) => s.key === truncatedPlanStack);
    if (cut) delete cut.plan_text;
    renderWithApp(page, { url, handler: (c) => (c.path === `/v1/runs/${ids.run}` ? json(pruned) : undefined) });
    fireEvent.click(await screen.findByRole('button', { name: `Details of ${truncatedPlanStack}` }));
    const drawer = screen.getByRole('dialog', { name: truncatedPlanStack });
    expect(within(drawer).getByRole('status')).toHaveTextContent("Loading the full plan from the server's artifact bucket");
    expect(within(drawer).queryByText(/No plan text was recorded/)).not.toBeInTheDocument();
    expect(await within(drawer).findByLabelText(`Plan output of ${truncatedPlanStack}`)).toHaveTextContent(
      'Plan: 0 to add, 1 to change, 0 to destroy.',
    );
    expect(within(drawer).queryByRole('status')).not.toBeInTheDocument();
  });

  it('says why nothing is shown when neither Postgres nor the bucket has the plan', async () => {
    const pruned = clone(run);
    const cut = pruned.stacks?.find((s) => s.key === truncatedPlanStack);
    if (cut) delete cut.plan_text;
    renderWithApp(page, {
      url,
      handler: (c) => {
        if (c.path === `/v1/runs/${ids.run}`) return json(pruned);
        return c.path.endsWith('/plan') ? json({ code: 'not_found', message: 'no longer in the artifact bucket' }, 404) : undefined;
      },
    });
    fireEvent.click(await screen.findByRole('button', { name: `Details of ${truncatedPlanStack}` }));
    const drawer = screen.getByRole('dialog', { name: truncatedPlanStack });
    expect(await within(drawer).findByText(/^The full plan could not be loaded/)).toHaveTextContent(
      'The full plan could not be loaded (no longer in the artifact bucket).',
    );
    expect(within(drawer).queryByLabelText(`Plan output of ${truncatedPlanStack}`)).not.toBeInTheDocument();
    expect(within(drawer).queryByText(/No plan text was recorded/)).not.toBeInTheDocument();
  });

  it('reads the full plan once while an in-flight run refreshes', async () => {
    const setIntervalSpy = vi.spyOn(globalThis, 'setInterval');
    const live = clone(run);
    live.status = 'applying';
    live.current_wave = 1;
    const later = clone(live);
    later.current_wave = 2;
    let refreshed = false;
    const { calls } = renderWithApp(page, {
      url,
      handler: (c) => (c.path === `/v1/runs/${ids.run}` ? json(refreshed ? later : live) : undefined),
    });
    fireEvent.click(await screen.findByRole('button', { name: `Details of ${truncatedPlanStack}` }));
    const drawer = screen.getByRole('dialog', { name: truncatedPlanStack });
    expect(await within(drawer).findByText("The full plan, from the server's artifact bucket.")).toBeInTheDocument();
    await waitFor(() => {
      expect(setIntervalSpy.mock.calls.some(([, ms]) => ms === REFRESH_MS)).toBe(true);
    });
    const tick = setIntervalSpy.mock.calls.find(([, ms]) => ms === REFRESH_MS)?.[0] as () => void;
    refreshed = true;
    tick();
    expect(await within(screen.getByRole('region', { name: /Wave 2/ })).findByText('current')).toBeInTheDocument();
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(within(screen.getByRole('dialog', { name: truncatedPlanStack })).getByLabelText(`Plan output of ${truncatedPlanStack}`).textContent).toBe(
      fullPlanText,
    );
    expect(calls.filter((c) => c.path.endsWith('/plan'))).toHaveLength(1);
  });

  it('never turns a runner-reported URL with another scheme into a link', async () => {
    const hostile = clone(run);
    hostile.html_url = 'javascript:alert(1)';
    for (const s of hostile.stacks ?? []) {
      s.job_url = 'javascript:alert(2)';
      for (const c of s.checks ?? []) if (c.details_url) c.details_url = ' javascript:alert(document.cookie)';
    }
    renderWithApp(page, { url, handler: (c) => (c.path === `/v1/runs/${ids.run}` ? json(hostile) : undefined) });
    fireEvent.click(await screen.findByRole('button', { name: 'Details of stacks/prod/eks' }));
    const drawer = screen.getByRole('dialog', { name: 'stacks/prod/eks' });
    expect(within(drawer).getByText('+$62.40/month')).not.toHaveAttribute('href');
    expect(screen.queryByRole('link', { name: 'Open on GitHub' })).not.toBeInTheDocument();
    expect(screen.queryAllByRole('link', { name: 'Job log' })).toHaveLength(0);
    for (const a of document.querySelectorAll('a[href]')) {
      expect(a.getAttribute('href')).toMatch(/^(\/|https?:\/\/)/);
    }
  });

  it('re-runs and moves to the new run', async () => {
    const created = '0d1e2f3a-4b5c-4d6e-8f70-8192a3b4c5d6';
    const { calls } = renderWithApp(page, {
      url,
      handler: (c) =>
        c.method === 'POST' ? json({ run_id: created, status: 'pending', existing: false }) : undefined,
    });
    fireEvent.click(await screen.findByRole('button', { name: 'Re-run' }));
    await waitFor(() => {
      expect(window.location.pathname).toBe(`/runs/${created}`);
    });
    expect(calls.find((c) => c.method === 'POST')).toMatchObject({ path: `/v1/runs/${ids.run}/rerun`, body: {} });
  });

  it('cancels a run in flight and shows who cancelled it', async () => {
    const live = clone(run);
    live.status = 'applying';
    let cancelled = false;
    const { calls } = renderWithApp(page, {
      url,
      handler: (c) => {
        if (c.method === 'POST') {
          cancelled = true;
          return json({ ...live, status: 'cancelled', cancelled_by: 'octocat' });
        }
        if (c.path === `/v1/runs/${ids.run}`) return json(cancelled ? { ...live, status: 'cancelled', cancelled_by: 'octocat' } : live);
        return undefined;
      },
    });
    fireEvent.click(await screen.findByRole('button', { name: 'Cancel run' }));
    expect(await screen.findByText('cancelled', { selector: 'h1 .badge' })).toBeInTheDocument();
    expect(calls.find((c) => c.method === 'POST')).toMatchObject({ path: `/v1/runs/${ids.run}/cancel`, body: {} });
    expect(screen.getByText('Cancelled by').nextElementSibling).toHaveTextContent('octocat');
    expect(screen.queryByRole('button', { name: 'Cancel run' })).not.toBeInTheDocument();
  });

  it('keeps refreshing a cancelled apply until the stacks it left applying have finished', async () => {
    const setIntervalSpy = vi.spyOn(globalThis, 'setInterval');
    const clearIntervalSpy = vi.spyOn(globalThis, 'clearInterval');
    const cancelling = clone(run);
    cancelling.status = 'cancelled';
    const eks = cancelling.stacks?.find((s) => s.key === 'stacks/prod/eks');
    if (eks) eks.status = 'applying';
    let settled = false;
    renderWithApp(page, {
      url,
      handler: (c) => {
        if (c.path !== `/v1/runs/${ids.run}`) return undefined;
        const body = clone(cancelling);
        if (settled) for (const s of body.stacks ?? []) if (s.status === 'applying') s.status = 'applied';
        return json(body);
      },
    });
    expect(await screen.findByText('Refreshing every 10 s')).toBeInTheDocument();
    await waitFor(() => {
      expect(setIntervalSpy.mock.calls.some(([, ms]) => ms === REFRESH_MS)).toBe(true);
    });
    const index = setIntervalSpy.mock.calls.findIndex(([, ms]) => ms === REFRESH_MS);
    const tick = setIntervalSpy.mock.calls[index]?.[0] as () => void;
    const timer: unknown = setIntervalSpy.mock.results[index]?.value;

    settled = true;
    tick();
    await waitFor(() => {
      expect(clearIntervalSpy).toHaveBeenCalledWith(timer);
    });
    expect(screen.queryByText('Refreshing every 10 s')).not.toBeInTheDocument();
  });

  it('offers no cancel for a finished run or a plan that has planned', async () => {
    const planned = clone(run);
    planned.mode = 'plan';
    planned.status = 'planned';
    renderWithApp(page, { url, handler: (c) => (c.path === `/v1/runs/${ids.run}` ? json(planned) : undefined) });
    await screen.findByRole('button', { name: 'Re-run' });
    expect(screen.queryByRole('button', { name: 'Cancel run' })).not.toBeInTheDocument();
  });

  it('reports a refused cancel', async () => {
    const live = clone(run);
    live.status = 'applying';
    renderWithApp(page, {
      url,
      handler: (c) => {
        if (c.method === 'POST') return json({ code: 'conflict', message: 'run is applied and has finished' }, 409);
        return c.path === `/v1/runs/${ids.run}` ? json(live) : undefined;
      },
    });
    fireEvent.click(await screen.findByRole('button', { name: 'Cancel run' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('Cancel failed: run is applied and has finished');
  });

  it('reports a refused re-run', async () => {
    renderWithApp(page, {
      url,
      handler: (c) => (c.method === 'POST' ? json({ code: 'conflict', message: 'a newer run exists for PR #42' }, 409) : undefined),
    });
    fireEvent.click(await screen.findByRole('button', { name: 'Re-run' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('Re-run failed: a newer run exists for PR #42');
  });

  it('refreshes every 10 s while the run is in flight and stops once it is terminal', async () => {
    const setIntervalSpy = vi.spyOn(globalThis, 'setInterval');
    const clearIntervalSpy = vi.spyOn(globalThis, 'clearInterval');
    const live = clone(run);
    live.status = 'applying';
    live.current_wave = 1;
    let terminal = false;
    const { calls } = renderWithApp(page, {
      url,
      handler: (c) => (c.path === `/v1/runs/${ids.run}` ? json(terminal ? run : live) : undefined),
    });
    expect(await screen.findByText('Refreshing every 10 s')).toBeInTheDocument();
    expect(within(screen.getByRole('region', { name: /Wave 1/ })).getByText('current')).toBeInTheDocument();
    const gets = () => calls.filter((c) => c.path === `/v1/runs/${ids.run}`).length;
    const refreshes = () => setIntervalSpy.mock.calls.filter(([, ms]) => ms === REFRESH_MS);
    await waitFor(() => {
      expect(refreshes()).toHaveLength(1);
    });
    const index = setIntervalSpy.mock.calls.findIndex(([, ms]) => ms === REFRESH_MS);
    const tick = setIntervalSpy.mock.calls[index]?.[0] as () => void;
    const timer: unknown = setIntervalSpy.mock.results[index]?.value;
    expect(gets()).toBe(1);

    tick();
    await waitFor(() => {
      expect(gets()).toBe(2);
    });
    terminal = true;
    tick();
    await waitFor(() => {
      expect(gets()).toBe(3);
    });
    await screen.findByText('failed', { selector: 'h1 .badge' });
    await waitFor(() => {
      expect(clearIntervalSpy).toHaveBeenCalledWith(timer);
    });
    expect(screen.queryByText('Refreshing every 10 s')).not.toBeInTheDocument();
    expect(refreshes()).toHaveLength(1);
  });

  it('starts clean on the next run after going back in history', async () => {
    renderWithApp(<Routes />, {
      url: `/runs/${ids.planRun}`,
      handler: (c) => (c.method === 'POST' ? new Response(null, { status: 202 }) : undefined),
    });
    fireEvent.click(await screen.findByRole('button', { name: 'Re-run' }));
    expect(await screen.findByText('Re-run requested.')).toBeInTheDocument();
    window.history.pushState(null, '', url);
    window.dispatchEvent(new PopStateEvent('popstate'));
    expect(await screen.findByRole('heading', { level: 1, name: /^Run 7d9f1b3c/ })).toHaveTextContent('failed');
    fireEvent.click(screen.getByRole('button', { name: 'Details of stacks/prod/eks' }));
    expect(screen.getByRole('dialog', { name: 'stacks/prod/eks' })).toBeInTheDocument();
    expect(screen.queryByText('Re-run requested.')).not.toBeInTheDocument();

    window.history.back();
    await waitFor(() => {
      expect(window.location.pathname).toBe(`/runs/${ids.planRun}`);
    });
    expect(await screen.findByRole('heading', { level: 1, name: /^Run 2c4e6a80/ })).toHaveTextContent('planned');
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
  });

  it('stops refreshing once the session has ended and offers to sign in again', async () => {
    const setIntervalSpy = vi.spyOn(globalThis, 'setInterval');
    const clearIntervalSpy = vi.spyOn(globalThis, 'clearInterval');
    const live = clone(run);
    live.status = 'applying';
    let expired = false;
    renderWithApp(page, {
      url,
      handler: (c) =>
        c.path === `/v1/runs/${ids.run}`
          ? expired
            ? json({ code: 'unauthorized', message: 'session expired' }, 401)
            : json(live)
          : undefined,
    });
    expect(await screen.findByText('Refreshing every 10 s')).toBeInTheDocument();
    await waitFor(() => {
      expect(setIntervalSpy.mock.calls.some(([, ms]) => ms === REFRESH_MS)).toBe(true);
    });
    const index = setIntervalSpy.mock.calls.findIndex(([, ms]) => ms === REFRESH_MS);
    const tick = setIntervalSpy.mock.calls[index]?.[0] as () => void;
    const timer: unknown = setIntervalSpy.mock.results[index]?.value;

    expired = true;
    tick();
    expect(await screen.findByText(/Refresh failed: session expired/)).toBeInTheDocument();
    await waitFor(() => {
      expect(clearIntervalSpy).toHaveBeenCalledWith(timer);
    });
    expect(screen.queryByText('Refreshing every 10 s')).not.toBeInTheDocument();
    expect(screen.getByRole('link', { name: 'Sign in again' })).toHaveAttribute('href', '/auth/login');
    expect(setIntervalSpy.mock.calls.filter(([, ms]) => ms === REFRESH_MS)).toHaveLength(1);
  });

  it('keeps refreshing through a transient failure', async () => {
    const setIntervalSpy = vi.spyOn(globalThis, 'setInterval');
    const live = clone(run);
    live.status = 'applying';
    let down = false;
    renderWithApp(page, {
      url,
      handler: (c) =>
        c.path === `/v1/runs/${ids.run}` ? (down ? json({ code: 'internal', message: 'database unavailable' }, 503) : json(live)) : undefined,
    });
    expect(await screen.findByText('Refreshing every 10 s')).toBeInTheDocument();
    await waitFor(() => {
      expect(setIntervalSpy.mock.calls.some(([, ms]) => ms === REFRESH_MS)).toBe(true);
    });
    const tick = setIntervalSpy.mock.calls.find(([, ms]) => ms === REFRESH_MS)?.[0] as () => void;
    down = true;
    tick();
    expect(await screen.findByText(/Refresh failed: database unavailable/)).toBeInTheDocument();
    expect(screen.getByText('Refreshing every 10 s')).toBeInTheDocument();
    down = false;
    tick();
    await waitFor(() => {
      expect(screen.queryByText(/Refresh failed/)).not.toBeInTheDocument();
    });
  });

  it('shows not found for an unknown run', async () => {
    renderWithApp(<RunPage id="00000000-0000-4000-8000-000000000000" />, { url: '/runs/00000000-0000-4000-8000-000000000000' });
    expect(await screen.findByText('This run does not exist or you do not have access to it.')).toBeInTheDocument();
  });
});
