import { useLocation } from 'preact-iso';
import { useState } from 'preact/hooks';

import { useApi } from '../api/context';
import {
  splitQualifiedStackKey,
  type DriftStatus,
  type ResourceAction,
  type RunMode,
  type RunStackRef,
  type StackDetail,
  type StackResource,
  type StackResources,
  type UnlockResponse,
} from '../api/types';
import { useResource } from '../api/useResource';
import { ErrorState } from '../components/ErrorState';
import { Loading } from '../components/Loading';
import { RunLink } from '../components/RunLink';
import { StateLockNote } from '../components/StateLockNote';
import { Badge, StatusBadge } from '../components/StatusBadge';
import { SummaryCounts } from '../components/SummaryCounts';
import { type Column, Table } from '../components/Table';
import { TimeAgo } from '../components/TimeAgo';
import { UnlockDialog } from '../components/UnlockDialog';
import {
  commitUrl,
  githubOrigin,
  issueUrl,
  moduleBaseKey,
  plural,
  pullUrl,
  repoPath,
  s3ConsoleUrl,
  safeUrl,
  shortId,
  shortSha,
  splitRepo,
  stateUri,
} from '../format';
import { usePageTitle } from '../usePageTitle';

interface Links {
  repo: string;
  origin: string;
  stackHref: (key: string) => string;
}

function RefCard({
  title,
  mode,
  stackRef,
  links,
  empty,
}: {
  title: string;
  mode: RunMode;
  stackRef?: RunStackRef;
  links: Links;
  empty: string;
}) {
  const id = `card-${title.toLowerCase().replace(/\W+/g, '-')}`;
  const jobUrl = safeUrl(stackRef?.job_url);
  return (
    <section class="card" aria-labelledby={id}>
      <h2 id={id}>{title}</h2>
      {!stackRef ? (
        <p class="empty">{empty}</p>
      ) : (
        <>
          <p class="card__headline">
            <StatusBadge status={stackRef.status} /> <SummaryCounts summary={stackRef.summary} />
          </p>
          {stackRef.status === 'failed' && stackRef.state_lock && <StateLockNote lock={stackRef.state_lock} mode={mode} />}
          <dl class="kv">
            <dt>Run</dt>
            <dd>
              <RunLink id={stackRef.run_id} />
            </dd>
            <dt>Commit</dt>
            <dd>
              <a class="mono" href={commitUrl(links.repo, stackRef.sha, links.origin)}>
                {shortSha(stackRef.sha)}
              </a>
            </dd>
            {stackRef.pr_number ? (
              <>
                <dt>Pull request</dt>
                <dd>
                  <a href={pullUrl(links.repo, stackRef.pr_number, links.origin)}>#{stackRef.pr_number}</a>
                </dd>
              </>
            ) : null}
            <dt>Finished</dt>
            <dd>
              <TimeAgo value={stackRef.finished_at} />
            </dd>
          </dl>
          {jobUrl && (
            <a class="card__link" href={jobUrl}>
              Job log
            </a>
          )}
        </>
      )}
    </section>
  );
}

/** The latest drift check if it failed on a held state lock and no later check recorded an observation. */
export function driftStateLock(stack: StackDetail): RunStackRef | undefined {
  const last = stack.last_drift;
  if (last?.status !== 'failed' || !last.state_lock) return undefined;
  const checked = stack.drift ? Date.parse(stack.drift.checked_at) : NaN;
  const finished = last.finished_at ? Date.parse(last.finished_at) : NaN;
  return Number.isNaN(checked) || Number.isNaN(finished) || finished > checked ? last : undefined;
}

function DriftCard({ stack, links }: { stack: StackDetail; links: Links }) {
  const drift = stack.drift;
  const issueHref =
    safeUrl(drift?.issue_url) ?? (drift?.issue_number ? issueUrl(links.repo, drift.issue_number, links.origin) : undefined);
  const failed = driftStateLock(stack);
  return (
    <section class="card" aria-labelledby="card-drift">
      <h2 id="card-drift">Drift</h2>
      {failed?.state_lock && (
        <>
          <p class="card__headline">
            <StatusBadge status="failed" /> latest check, run <RunLink id={failed.run_id} />, <TimeAgo value={failed.finished_at} />
            {drift && '; the observation below is from an earlier check'}
          </p>
          <StateLockNote lock={failed.state_lock} mode="drift" />
        </>
      )}
      {!drift ? (
        !failed && <p class="empty">No drift check has run yet.</p>
      ) : (
        <>
          <p class="card__headline">
            {drift.drifted ? <Badge tone="warning">drifted</Badge> : <Badge tone="success">in sync</Badge>}{' '}
            {drift.drifted && <SummaryCounts summary={drift.summary} />}
          </p>
          <dl class="kv">
            <dt>Checked</dt>
            <dd>
              <TimeAgo value={drift.checked_at} />
            </dd>
            {issueHref ? (
              <>
                <dt>Issue</dt>
                <dd>
                  <a href={issueHref}>
                    {drift.issue_number ? `#${String(drift.issue_number)}` : 'Drift issue'}
                  </a>
                </dd>
              </>
            ) : null}
          </dl>
        </>
      )}
    </section>
  );
}

function LockCard({ stack, links, onUnlock, flash }: { stack: StackDetail; links: Links; onUnlock: () => void; flash?: string }) {
  const lock = stack.lock;
  return (
    <section class="card" aria-labelledby="card-lock">
      <h2 id="card-lock">Lock</h2>
      {flash && (
        <p class="flash" role="status">
          {flash}
        </p>
      )}
      {!lock ? (
        <p class="empty">Not locked.</p>
      ) : (
        <>
          <p class="card__headline">
            <Badge tone="running">locked</Badge>{' '}
            {lock.pr_number ? (
              <>
                by <a href={pullUrl(links.repo, lock.pr_number, links.origin)}>PR #{lock.pr_number}</a>
              </>
            ) : (
              'by a manual run'
            )}
          </p>
          <dl class="kv">
            <dt>Run</dt>
            <dd>
              <RunLink id={lock.run_id} />
            </dd>
            <dt>Taken</dt>
            <dd>
              <TimeAgo value={lock.taken_at} />
            </dd>
            {lock.reason && (
              <>
                <dt>Reason</dt>
                <dd>{lock.reason}</dd>
              </>
            )}
          </dl>
          <button type="button" class="button button--danger" onClick={onUnlock}>
            Unlock…
          </button>
        </>
      )}
    </section>
  );
}

function StackList({ title, keys, links, empty }: { title: string; keys: string[] | undefined; links: Links; empty: string }) {
  const id = `list-${title.toLowerCase().replace(/\W+/g, '-')}`;
  return (
    <section class="card" aria-labelledby={id}>
      <h2 id={id}>{title}</h2>
      {!keys?.length ? (
        <p class="empty">{empty}</p>
      ) : (
        <ul class="plain-list">
          {keys.map((key) => (
            <li key={key}>
              <a href={links.stackHref(key)}>{key}</a>
            </li>
          ))}
        </ul>
      )}
    </section>
  );
}

function unlockedMessage(res: UnlockResponse | undefined): string {
  if (!res) return 'Lock released.';
  const released = res.released ?? [];
  if (released.length === 0) return 'The lock was already released.';
  const first = released[0];
  const from = first?.pr_number ? `PR #${String(first.pr_number)}` : first ? `run ${shortId(first.run_id)}` : '';
  return `Released ${plural(released.length, 'lock')}${from ? ` held by ${from}` : ''}.`;
}

/** Whether a resource matches a free-text filter on its address. */
export function matchesResource(r: Pick<StackResource, 'address'>, filter: string): boolean {
  const q = filter.trim().toLowerCase();
  return !q || r.address.toLowerCase().includes(q);
}

/** A resource's address relative to the module that holds it. */
export function relativeAddress(r: Pick<StackResource, 'address' | 'module'>): string {
  const prefix = r.module ? `${r.module}.` : '';
  return prefix && r.address.startsWith(prefix) ? r.address.slice(prefix.length) : r.address;
}

/** The resources of one module; module is empty for the root module. */
export interface ResourceGroup {
  module: string;
  items: StackResource[];
}

/** Groups resources by module, the root module first and then module addresses in order, keeping each group's order. */
export function groupResources(items: readonly StackResource[]): ResourceGroup[] {
  const byModule = new Map<string, StackResource[]>();
  for (const r of items) {
    const module = r.module ?? '';
    const group = byModule.get(module);
    if (group) group.push(r);
    else byModule.set(module, [r]);
  }
  return [...byModule.entries()]
    .sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0))
    .map(([module, group]) => ({ module, items: group }));
}

/** The addresses the latest drift check found changed; empty when it found no drift. */
export function driftedAddresses(drift: DriftStatus | undefined): Set<string> {
  if (!drift?.drifted) return new Set();
  const s = drift.summary;
  return new Set([...(s?.added ?? []), ...(s?.changed ?? []), ...(s?.replaced ?? []), ...(s?.destroyed ?? []), ...(s?.forgotten ?? [])]);
}

/** How many resources of a list are drifted, tainted or deposed. */
export interface ResourceFlagCounts {
  drifted: number;
  tainted: number;
  deposed: number;
}

/** Counts the drifted, tainted and deposed resources of a list. */
export function resourceFlagCounts(items: readonly StackResource[], drifted: ReadonlySet<string>): ResourceFlagCounts {
  const counts = { drifted: 0, tainted: 0, deposed: 0 };
  for (const r of items) {
    if (drifted.has(r.address)) counts.drifted++;
    if (r.tainted) counts.tainted++;
    if (r.deposed) counts.deposed++;
  }
  return counts;
}

/** Most rows the resource groups show open at once before only flagged groups start open. */
export const OPEN_RESOURCE_ROWS = 50;

/** Whether a resource group starts open: when it has a flagged row, a filter is active, or few rows are shown. */
export function groupStartsOpen(flags: ResourceFlagCounts, filtering: boolean, shownRows: number): boolean {
  return flags.drifted + flags.tainted + flags.deposed > 0 || filtering || shownRows <= OPEN_RESOURCE_ROWS;
}

const actionWords: Record<ResourceAction, string> = { create: 'created', update: 'updated', replace: 'replaced' };

function ResourceBadges({ r, drifted }: { r: StackResource; drifted: ReadonlySet<string> }) {
  return (
    <>
      {drifted.has(r.address) && (
        <>
          {' '}
          <Badge tone="warning">drifted</Badge>
        </>
      )}
      {r.tainted && (
        <>
          {' '}
          <Badge tone="danger">tainted</Badge>
        </>
      )}
      {r.deposed && (
        <>
          {' '}
          <Badge tone="warning">deposed</Badge>
        </>
      )}
    </>
  );
}

function FlagBadges({ flags }: { flags: ResourceFlagCounts }) {
  return (
    <>
      {flags.drifted > 0 && (
        <>
          {' '}
          <Badge tone="warning">{flags.drifted} drifted</Badge>
        </>
      )}
      {flags.tainted > 0 && (
        <>
          {' '}
          <Badge tone="danger">{flags.tainted} tainted</Badge>
        </>
      )}
      {flags.deposed > 0 && (
        <>
          {' '}
          <Badge tone="warning">{flags.deposed} deposed</Badge>
        </>
      )}
    </>
  );
}

function ResourceTable({
  caption,
  rows,
  relative,
  drifted,
  showLastChange,
  links,
}: {
  caption: string;
  rows: StackResource[];
  relative: boolean;
  drifted: ReadonlySet<string>;
  showLastChange: boolean;
  links: Links;
}) {
  const columns: Column<StackResource>[] = [
    {
      key: 'resource',
      header: 'Resource',
      render: (r) => (
        <>
          <code class="wrap" title={r.address}>
            {relative ? relativeAddress(r) : r.address}
          </code>
          <ResourceBadges r={r} drifted={drifted} />
        </>
      ),
    },
  ];
  if (showLastChange) {
    columns.push({
      key: 'last-change',
      header: 'Last change',
      render: (r) => {
        const c = r.last_change;
        if (!c) return <span class="muted">—</span>;
        return (
          <span class="resource-change">
            {actionWords[c.action]} <RunLink id={c.run_id} />
            {c.pr_number ? (
              <>
                {' '}
                <a href={pullUrl(links.repo, c.pr_number, links.origin)}>#{c.pr_number}</a>
              </>
            ) : null}{' '}
            <TimeAgo value={c.finished_at} />
          </span>
        );
      },
    });
  }
  return <Table class="resource-table" caption={caption} rows={rows} rowKey={(r) => r.address} columns={columns} />;
}

function Provenance({ list, stack, history }: { list: StackResources; stack: StackDetail; history?: RunStackRef[] | null }) {
  const runId = list.run_id ?? '';
  const drift = list.mode === 'drift';
  const failed = !drift && !!runId && (history ?? []).some((r) => r.run_id === runId && r.status === 'failed');
  const source = drift ? 'at drift check' : failed ? 'after failed apply' : 'after apply';
  const last = stack.last_apply;
  const stale =
    !!last?.finished_at &&
    !!list.reported_at &&
    last.run_id !== runId &&
    Date.parse(list.reported_at) < Date.parse(last.finished_at);
  return (
    <p class="muted">
      {list.total === 0 ? 'No resources in the state' : 'From the state'} {source}
      {runId ? (
        <>
          {' '}
          <RunLink id={runId} />
        </>
      ) : null}
      ,{' '}
      <TimeAgo value={list.reported_at} />
      {stale ? ', before the last apply' : ''}.
    </p>
  );
}

function ResourceList({
  list,
  stack,
  history,
  links,
}: {
  list: StackResources;
  stack: StackDetail;
  history?: RunStackRef[] | null;
  links: Links;
}) {
  const { path, query, route } = useLocation();
  const [toggled, setToggled] = useState<ReadonlyMap<string, boolean>>(new Map());
  if (!list.reported_at) return <p class="empty">No resource list yet.</p>;

  const items = list.items ?? [];
  const filter = query.q ?? '';
  const filtering = filter.trim() !== '';
  const drifted = driftedAddresses(stack.drift);
  const showLastChange = items.some((r) => r.last_change);
  const single = groupResources(items).length <= 1;
  const shown = items.filter((r) => matchesResource(r, filter));
  const groups = groupResources(shown);

  return (
    <>
      <Provenance list={list} stack={stack} history={history} />
      {list.truncated && (
        <p class="text-warning">
          Showing the first {items.length} of {list.total} resources, by address.
        </p>
      )}
      {items.length > 0 && (
        <>
          <form
            class="controls"
            role="search"
            onSubmit={(e) => {
              e.preventDefault();
            }}
          >
            <label for="resource-filter">Filter</label>
            <input
              id="resource-filter"
              type="search"
              value={filter}
              placeholder="address"
              spellcheck={false}
              onInput={(e) => {
                const q = e.currentTarget.value;
                route(q ? `${path}?q=${encodeURIComponent(q)}` : path, true);
              }}
            />
            <span class="muted" aria-live="polite">
              {shown.length} of {items.length}
            </span>
          </form>
          {shown.length === 0 ? (
            <p class="empty">No resource matches the filter.</p>
          ) : single ? (
            <ResourceTable
              caption={`Resources of ${stack.key}`}
              rows={shown}
              relative={false}
              drifted={drifted}
              showLastChange={showLastChange}
              links={links}
            />
          ) : (
            <div class="resource-groups">
              {groups.map((g) => {
                const flags = resourceFlagCounts(g.items, drifted);
                const open = toggled.get(g.module) ?? groupStartsOpen(flags, filtering, shown.length);
                const label = g.module || 'Root module';
                return (
                  <details key={g.module} class="card resource-group" open={open}>
                    <summary
                      onClick={(e) => {
                        e.preventDefault();
                        setToggled((prev) => new Map(prev).set(g.module, !open));
                      }}
                    >
                      {g.module ? <span class="mono wrap">{g.module}</span> : label}{' '}
                      <span class="muted">{plural(g.items.length, 'resource')}</span>
                      <FlagBadges flags={flags} />
                    </summary>
                    {open && (
                      <ResourceTable
                        caption={`Resources in ${label} of ${stack.key}`}
                        rows={g.items}
                        relative
                        drifted={drifted}
                        showLastChange={showLastChange}
                        links={links}
                      />
                    )}
                  </details>
                );
              })}
            </div>
          )}
        </>
      )}
    </>
  );
}

/** One stack: its latest apply, plan and drift, its lock, neighbours, modules, history and resources. */
export function StackPage({ id }: { id: string }) {
  return <StackView key={id} id={id} />;
}

function StackView({ id }: { id: string }) {
  const api = useApi();
  const stack = useResource((signal) => api.stack(id, { signal }), [id]);
  const history = useResource((signal) => api.stackRuns(id, { signal }), [id]);
  const resources = useResource((signal) => api.stackResources(id, { signal }), [id]);
  const repoName = stack.data?.repo ?? '';
  const siblings = useResource(
    (signal) => {
      if (!repoName) return Promise.resolve(undefined);
      const { owner, name } = splitRepo(repoName);
      return api.repoStacks(owner, name, { signal });
    },
    [repoName],
  );
  const [unlocking, setUnlocking] = useState(false);
  const [flash, setFlash] = useState<string>();
  usePageTitle(stack.data?.key ?? 'Stack');

  if (stack.error && !stack.data) return <ErrorState error={stack.error} onRetry={stack.reload} what="stack" />;
  if (!stack.data) return <Loading />;
  const s = stack.data;

  const ids = new Map((siblings.data?.items ?? []).map((st) => [st.key, st.id]));
  const links: Links = {
    repo: s.repo,
    origin: githubOrigin([s.last_plan?.job_url, s.last_apply?.job_url, s.drift?.issue_url].find((u) => safeUrl(u))),
    stackHref: (key) => {
      const q = splitQualifiedStackKey(key);
      if (q.repo && q.repo !== s.repo) return repoPath(q.repo);
      const stackId = ids.get(q.key);
      return stackId ? `/stacks/${encodeURIComponent(stackId)}` : repoPath(s.repo);
    },
  };
  const consoleUrl = s3ConsoleUrl(s.backend, s.workspace);

  return (
    <div class="page">
      <div class="page-header">
        <p class="breadcrumb">
          <a href={repoPath(s.repo)}>{s.repo}</a>
        </p>
        <h1>{s.key}</h1>
        <dl class="meta">
          <div>
            <dt>Environment</dt>
            <dd>{s.environment ?? 'default'}</dd>
          </div>
          {s.instance && (
            <div>
              <dt>Instance</dt>
              <dd>{s.instance}</dd>
            </div>
          )}
          {s.workspace && (
            <div>
              <dt>Workspace</dt>
              <dd>{s.workspace}</dd>
            </div>
          )}
          <div>
            <dt>Tool</dt>
            <dd>{s.tool ?? 'terraform'}</dd>
          </div>
          {s.backend && (
            <div>
              <dt>State</dt>
              <dd>
                {consoleUrl ? (
                  <a href={consoleUrl} class="mono" rel="noreferrer">
                    {stateUri(s.backend, s.workspace)}
                  </a>
                ) : (
                  <span class="mono">{s.backend.type}</span>
                )}
              </dd>
            </div>
          )}
        </dl>
      </div>

      <div class="grid grid--4">
        <RefCard title="Last apply" mode="apply" stackRef={s.last_apply} links={links} empty="Never applied through Stackorder." />
        <RefCard title="Last plan" mode="plan" stackRef={s.last_plan} links={links} empty="No plan recorded yet." />
        <DriftCard stack={s} links={links} />
        <LockCard
          stack={s}
          links={links}
          flash={flash}
          onUnlock={() => {
            setFlash(undefined);
            setUnlocking(true);
          }}
        />
      </div>

      <div class="grid grid--2">
        <StackList title="Depends on" keys={s.depends_on} links={links} empty="No dependencies." />
        <StackList title="Depended on by" keys={s.dependents} links={links} empty="Nothing depends on this stack." />
      </div>

      <section aria-labelledby="stack-modules">
        <h2 id="stack-modules">Modules</h2>
        <Table
          caption={`Modules used by ${s.key}`}
          rows={s.modules ?? []}
          rowKey={(m) => m.module_key}
          empty="This stack uses no modules."
          columns={[
            {
              key: 'module',
              header: 'Module',
              render: (m) => <a href={`/modules?q=${encodeURIComponent(moduleBaseKey(m.module_key))}`}>{m.module_key}</a>,
            },
            { key: 'ref', header: 'Pinned', render: (m) => (m.ref ? <code>{m.ref}</code> : <span class="muted">local</span>) },
            { key: 'latest', header: 'Latest', render: (m) => (m.latest ? <code>{m.latest}</code> : <span class="muted">—</span>) },
            {
              key: 'behind',
              header: 'Behind',
              render: (m) =>
                m.behind ? (
                  <Badge tone="warning">{plural(m.behind, 'version')} behind</Badge>
                ) : m.latest ? (
                  <Badge tone="success">up to date</Badge>
                ) : (
                  <span class="muted">—</span>
                ),
            },
          ]}
        />
      </section>

      <section aria-labelledby="stack-history">
        <h2 id="stack-history">History</h2>
        {history.error && !history.data ? (
          <ErrorState error={history.error} onRetry={history.reload} />
        ) : !history.data ? (
          <Loading label="Loading history…" />
        ) : (
          <Table
            caption={`Run history of ${s.key}`}
            rows={history.data.items ?? []}
            rowKey={(r) => r.run_id}
            empty="No runs have touched this stack yet."
            columns={[
              { key: 'run', header: 'Run', render: (r) => <RunLink id={r.run_id} /> },
              {
                key: 'sha',
                header: 'Commit',
                render: (r) => (
                  <a class="mono" href={commitUrl(s.repo, r.sha, links.origin)}>
                    {shortSha(r.sha)}
                  </a>
                ),
              },
              {
                key: 'pr',
                header: 'PR',
                render: (r) =>
                  r.pr_number ? <a href={pullUrl(s.repo, r.pr_number, links.origin)}>#{r.pr_number}</a> : <span class="muted">—</span>,
              },
              {
                key: 'status',
                header: 'Status',
                render: (r) => (
                  <>
                    <StatusBadge status={r.status} />
                    {r.status === 'failed' && r.state_lock && <span class="text-warning"> state lock held</span>}
                  </>
                ),
              },
              { key: 'changes', header: 'Changes', render: (r) => <SummaryCounts summary={r.summary} /> },
              { key: 'finished', header: 'Finished', render: (r) => <TimeAgo value={r.finished_at} /> },
              {
                key: 'job',
                header: 'Job',
                render: (r) => {
                  const jobUrl = safeUrl(r.job_url);
                  return jobUrl ? <a href={jobUrl}>log</a> : <span class="muted">—</span>;
                },
              },
            ]}
          />
        )}
      </section>

      <section class="resources" aria-labelledby="stack-resources">
        <h2 id="stack-resources">Resources</h2>
        {resources.error && !resources.data ? (
          <ErrorState error={resources.error} onRetry={resources.reload} />
        ) : !resources.data ? (
          <Loading label="Loading resources…" />
        ) : (
          <ResourceList list={resources.data} stack={s} history={history.data?.items} links={links} />
        )}
      </section>

      <UnlockDialog
        open={unlocking}
        stackId={s.id}
        stackKey={s.key}
        onClose={() => {
          setUnlocking(false);
        }}
        onUnlocked={(res) => {
          setUnlocking(false);
          setFlash(unlockedMessage(res));
          stack.reload();
          history.reload();
        }}
      />
    </div>
  );
}
