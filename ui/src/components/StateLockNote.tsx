import type { RunMode, StateLockInfo } from '../api/types';
import { safeUrl } from '../format';
import { RunLink } from './RunLink';
import { TimeAgo } from './TimeAgo';

/** The troubleshooting section for a job that failed on a held state lock. */
export const STATE_LOCK_HELD_DOCS = 'https://docs.stackorder.io/operations/troubleshooting#state-lock-held';

const nouns: Record<RunMode, string> = { plan: 'plan', apply: 'apply', drift: 'drift check' };

/** Quotes a value as one POSIX shell argument unless it has no character the shell interprets. */
export function shellArg(value: string): string {
  if (/^[A-Za-z0-9._:/@%+=,-]+$/.test(value)) return value;
  return `'${value.replaceAll("'", `'\\''`)}'`;
}

/** The command that releases the lock with the given tool. */
export function forceUnlockCommand(lock: StateLockInfo, tool: string): string {
  return `${tool} force-unlock ${shellArg(lock.id)}`;
}

/** Explains a job that failed because its stack's state lock was held. */
export function StateLockNote({ lock, mode }: { lock: StateLockInfo; mode?: RunMode }) {
  const holder = lock.holder;
  const holderJob = safeUrl(holder?.job_url);
  return (
    <div class="text-warning" role="note" aria-label="State lock held">
      <p>
        State lock held: the {nouns[mode ?? 'plan']} could not take the stack's state lock within its lock timeout,
        because another operation holds it.
      </p>
      <dl class="kv">
        <dt>Lock ID</dt>
        <dd class="mono">{lock.id}</dd>
        {lock.path && (
          <>
            <dt>Path</dt>
            <dd class="mono">{lock.path}</dd>
          </>
        )}
        {lock.operation && (
          <>
            <dt>Operation</dt>
            <dd class="mono">{lock.operation}</dd>
          </>
        )}
        {lock.who && (
          <>
            <dt>Who</dt>
            <dd class="mono">{lock.who}</dd>
          </>
        )}
        {lock.version && (
          <>
            <dt>Version</dt>
            <dd class="mono">{lock.version}</dd>
          </>
        )}
        {lock.created && (
          <>
            <dt>Created</dt>
            <dd>
              <TimeAgo value={lock.created} />
            </dd>
          </>
        )}
        {holder && (
          <>
            <dt>Probably held by</dt>
            <dd>
              {nouns[holder.mode ?? 'plan']} job of run <RunLink id={holder.run_id} />
              {holder.status && ` (${holder.status})`}
              {holderJob && (
                <>
                  {' · '}
                  <a href={holderJob}>job log</a>
                </>
              )}
            </dd>
          </>
        )}
      </dl>
      <p>
        If nothing holds the lock any more, release it with{' '}
        {lock.tool ? (
          <code>{forceUnlockCommand(lock, lock.tool)}</code>
        ) : (
          <>
            <code>{forceUnlockCommand(lock, 'terraform')}</code> or <code>{forceUnlockCommand(lock, 'tofu')}</code>
          </>
        )}
        {' '}
        from the stack's directory, initialized with the stack's backend configuration and with its workspace, if it
        sets one, selected, then retry. Stackorder never releases a state lock itself; see{' '}
        <a href={STATE_LOCK_HELD_DOCS}>State lock held</a>.
      </p>
    </div>
  );
}
