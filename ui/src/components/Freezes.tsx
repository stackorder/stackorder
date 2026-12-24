import { useEffect, useState } from 'preact/hooks';

import { useApi } from '../api/context';
import type { Freeze } from '../api/types';
import { useResource } from '../api/useResource';
import { Dialog } from './Dialog';
import { TimeAgo } from './TimeAgo';

const MAX_REASON = 500;
const EXPIRY_SLACK_MS = 1000;
const MAX_TIMEOUT_MS = 2 ** 31 - 1;

/** Props of FreezeDialog. */
export interface FreezeDialogProps {
  open: boolean;
  repo?: string;
  onClose: () => void;
  onFrozen: (f: Freeze) => void;
}

/** Asks for a reason, whether drift checks stop too and an optional expiry, and sets a freeze through the API. */
export function FreezeDialog({ open, repo, onClose, onFrozen }: FreezeDialogProps) {
  const api = useApi();
  const [reason, setReason] = useState('');
  const [drift, setDrift] = useState(false);
  const [expires, setExpires] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();
  const scope = repo ?? 'every repository';

  const close = () => {
    setReason('');
    setDrift(false);
    setExpires('');
    setError(undefined);
    setBusy(false);
    onClose();
  };

  const submit = async (e: Event) => {
    e.preventDefault();
    const trimmed = reason.trim();
    if (!trimmed) {
      setError('Give a reason; it is shown wherever an apply is refused.');
      return;
    }
    let expiresAt: string | undefined;
    if (expires) {
      const at = new Date(expires);
      if (Number.isNaN(at.getTime()) || at.getTime() <= Date.now()) {
        setError('The expiry must be in the future.');
        return;
      }
      expiresAt = at.toISOString();
    }
    setBusy(true);
    setError(undefined);
    try {
      const f = await api.setFreeze({ repo, reason: trimmed, include_drift: drift, expires_at: expiresAt });
      setReason('');
      setDrift(false);
      setExpires('');
      setBusy(false);
      onFrozen(f);
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
      setBusy(false);
    }
  };

  return (
    <Dialog open={open} onClose={close} labelledBy="freeze-title">
      <form class="dialog__body" onSubmit={(e) => void submit(e)} noValidate>
        <h2 id="freeze-title">Freeze applies of {scope}</h2>
        <p>
          While the freeze holds, every new apply is refused with its reason, and an apply already running dispatches
          no further wave until the freeze is lifted. Plans, unlocks and cancels keep working. Setting and lifting it
          are audited.
        </p>
        <label for="freeze-reason">Reason</label>
        <textarea
          id="freeze-reason"
          name="reason"
          rows={3}
          required
          maxLength={MAX_REASON}
          value={reason}
          aria-invalid={error ? true : undefined}
          aria-describedby={error ? 'freeze-error' : undefined}
          onInput={(e) => {
            setReason(e.currentTarget.value);
          }}
        />
        <label class="checkbox">
          <input
            type="checkbox"
            name="include_drift"
            checked={drift}
            onChange={(e) => {
              setDrift(e.currentTarget.checked);
            }}
          />{' '}
          Stop scheduled drift checks too
        </label>
        <label for="freeze-expires">Lift automatically at (optional)</label>
        <input
          id="freeze-expires"
          name="expires_at"
          type="datetime-local"
          value={expires}
          onInput={(e) => {
            setExpires(e.currentTarget.value);
          }}
        />
        {error && (
          <p id="freeze-error" class="form-error" role="alert">
            {error}
          </p>
        )}
        <div class="dialog__actions">
          <button type="button" class="button" onClick={close}>
            Cancel
          </button>
          <button type="submit" class="button button--danger" disabled={busy}>
            {busy ? 'Freezing…' : 'Freeze applies'}
          </button>
        </div>
      </form>
    </Dialog>
  );
}

interface LoadErrorProps {
  error: Error;
  stale: boolean;
  loading: boolean;
  onRetry: () => void;
}

function LoadError({ error, stale, loading, onRetry }: LoadErrorProps) {
  return (
    <p class="form-error" role="alert">
      {stale ? 'Could not refresh the freezes; they may be out of date' : 'Could not load the freezes'}: {error.message}{' '}
      <button type="button" class="button" disabled={loading} onClick={onRetry}>
        Try again
      </button>
    </p>
  );
}

function scopeOf(f: Freeze): string {
  return f.repo ? `Applies to ${f.repo} are frozen` : 'Applies to every repository are frozen';
}

/**
 * The active freezes the viewer can see, with a lift button for those the viewer may lift and a freeze button
 * for the repository, or for the server on the overview, when the viewer may set one.
 */
export function Freezes({ repo }: { repo?: string }) {
  const api = useApi();
  const res = useResource((signal) => api.freezes(repo, { signal }), [repo ?? '']);
  const [freezing, setFreezing] = useState(false);
  const [lifting, setLifting] = useState<string>();
  const [error, setError] = useState<string>();
  const [flash, setFlash] = useState<string>();
  const list = res.data;
  const { reload } = res;
  const [rearm, setRearm] = useState(0);
  const nextExpiry = Math.min(
    ...(list?.freezes ?? []).flatMap((f) => (f.expires_at ? [new Date(f.expires_at).getTime()] : [])),
  );
  useEffect(() => {
    if (!Number.isFinite(nextExpiry)) return undefined;
    const wait = Math.max(nextExpiry - Date.now(), 0) + EXPIRY_SLACK_MS;
    const timer =
      wait > MAX_TIMEOUT_MS
        ? setTimeout(() => {
            setRearm((n) => n + 1);
          }, MAX_TIMEOUT_MS)
        : setTimeout(reload, wait);
    return () => {
      clearTimeout(timer);
    };
  }, [nextExpiry, reload, rearm]);
  if (!list) {
    if (!res.error) return null;
    return (
      <section class="freeze-actions" aria-label="Freezes">
        <LoadError error={res.error} stale={false} loading={res.loading} onRetry={res.reload} />
      </section>
    );
  }
  const freezes = list.freezes ?? [];
  const mayLift = (f: Freeze) => (f.repo ? list.can_freeze === true : list.can_freeze_server);
  const scopeFrozen = freezes.some((f) => (repo ? f.repo === repo : !f.repo));
  const mayFreeze = !scopeFrozen && (repo ? list.can_freeze === true : list.can_freeze_server);
  if (freezes.length === 0 && !mayFreeze && !flash && !res.error) return null;

  const lift = async (f: Freeze) => {
    setLifting(f.id);
    setError(undefined);
    setFlash(undefined);
    try {
      await api.liftFreeze(f.id);
      setFlash(f.repo ? `Lifted the freeze of ${f.repo}.` : 'Lifted the server-wide freeze.');
      res.reload();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
      res.reload();
    } finally {
      setLifting(undefined);
    }
  };

  return (
    <section class={freezes.length > 0 ? 'freeze-banner' : 'freeze-actions'} aria-label="Freezes">
      {flash && (
        <p class="flash" role="status">
          {flash}
        </p>
      )}
      {freezes.length > 0 && (
        <ul class="freeze-banner__list">
          {freezes.map((f) => (
            <li key={f.id}>
              <strong>{scopeOf(f)}</strong>
              {f.include_drift ? ', drift checks too, ' : ' '}
              since <TimeAgo value={f.created_at} /> by {f.created_by}: {f.reason}
              {f.expires_at && (
                <>
                  {' '}
                  Lifts itself <TimeAgo value={f.expires_at} />.
                </>
              )}{' '}
              {mayLift(f) && (
                <button
                  type="button"
                  class="button"
                  disabled={lifting === f.id}
                  onClick={() => void lift(f)}
                >
                  {lifting === f.id ? 'Lifting…' : 'Lift freeze'}
                </button>
              )}
            </li>
          ))}
        </ul>
      )}
      {res.error && <LoadError error={res.error} stale loading={res.loading} onRetry={res.reload} />}
      {error && (
        <p class="form-error" role="alert">
          {error}
        </p>
      )}
      {mayFreeze && (
        <button
          type="button"
          class="button"
          onClick={() => {
            setFlash(undefined);
            setFreezing(true);
          }}
        >
          {repo ? 'Freeze applies…' : 'Freeze every repository…'}
        </button>
      )}
      <FreezeDialog
        open={freezing}
        repo={repo}
        onClose={() => {
          setFreezing(false);
        }}
        onFrozen={() => {
          setFreezing(false);
          setFlash(repo ? `Froze applies of ${repo}.` : 'Froze applies of every repository.');
          res.reload();
        }}
      />
    </section>
  );
}
