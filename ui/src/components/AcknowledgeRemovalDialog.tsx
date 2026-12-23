import { useState } from 'preact/hooks';

import { useApi } from '../api/context';
import type { StackDetail } from '../api/types';
import { Dialog } from './Dialog';

/** Props of AcknowledgeRemovalDialog. */
export interface AcknowledgeRemovalDialogProps {
  open: boolean;
  stackId: string;
  stackKey: string;
  removedAt?: string;
  onClose: () => void;
  onAcknowledged: (stack: StackDetail) => void;
}

/** Asks for a reason and clears a removed stack's resources-left flag through the API. */
export function AcknowledgeRemovalDialog({ open, stackId, stackKey, removedAt, onClose, onAcknowledged }: AcknowledgeRemovalDialogProps) {
  const api = useApi();
  const [reason, setReason] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();

  const close = () => {
    setReason('');
    setError(undefined);
    setBusy(false);
    onClose();
  };

  const submit = async (e: Event) => {
    e.preventDefault();
    const trimmed = reason.trim();
    if (!trimmed) {
      setError('Say what happened to the resources; it is recorded in the audit log.');
      return;
    }
    setBusy(true);
    setError(undefined);
    try {
      const res = await api.acknowledgeRemoval(stackId, { reason: trimmed, removed_at: removedAt });
      setReason('');
      setBusy(false);
      onAcknowledged(res);
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
      setBusy(false);
    }
  };

  return (
    <Dialog open={open} onClose={close} labelledBy="acknowledge-removal-title">
      <form class="dialog__body" onSubmit={(e) => void submit(e)} noValidate>
        <h2 id="acknowledge-removal-title">Acknowledge the removal of {stackKey}</h2>
        <p>
          Stackorder destroys nothing when a stack's directory is deleted. Acknowledge the removal once its resources
          are destroyed or moved to another stack, and the stack leaves this list. The acknowledgement and its reason
          are audited.
        </p>
        <label for="acknowledge-removal-reason">Reason</label>
        <textarea
          id="acknowledge-removal-reason"
          name="reason"
          rows={3}
          required
          value={reason}
          aria-invalid={error ? true : undefined}
          aria-describedby={error ? 'acknowledge-removal-error' : undefined}
          onInput={(e) => {
            setReason(e.currentTarget.value);
            setError(undefined);
          }}
        />
        {error && (
          <p id="acknowledge-removal-error" class="form-error" role="alert">
            {error}
          </p>
        )}
        <div class="dialog__actions">
          <button type="button" class="button" onClick={close}>
            Cancel
          </button>
          <button type="submit" class="button" disabled={busy}>
            {busy ? 'Acknowledging…' : 'Acknowledge'}
          </button>
        </div>
      </form>
    </Dialog>
  );
}
