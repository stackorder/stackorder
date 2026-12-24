package runs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/principal"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
)

const (
	serverFreezeTarget = "server"
	auditApplyFrozen   = "apply_frozen"
)

var errFrozen = errors.New("runs: applies are frozen")

type frozenError struct {
	freeze store.Freeze
}

func (e *frozenError) Error() string { return "runs: applies are frozen: " + e.freeze.Reason }

// SetFreeze freezes applies of repo, or of every repository when repo is
// nil, until the freeze is lifted or reaches req.ExpiresAt, and audits it
// as freeze_set in the same transaction. The caller authorizes actor. A scope already frozen is a
// conflict. The comments and checks of the applies the freeze holds back
// are rendered again so they show it.
func (s *Service) SetFreeze(ctx context.Context, actor string, repo *store.Repo, req v1.CreateFreezeRequest) (v1.Freeze, error) {
	reason := strings.TrimSpace(req.Reason)
	switch {
	case reason == "":
		return v1.Freeze{}, &principal.InvalidError{Field: "reason", Reason: "is required"}
	case utf8.RuneCountInString(reason) > v1.MaxFreezeReason:
		return v1.Freeze{}, &principal.InvalidError{Field: "reason", Reason: fmt.Sprintf("must be at most %d characters", v1.MaxFreezeReason)}
	case !utf8.ValidString(reason) || strings.ContainsRune(reason, 0):
		return v1.Freeze{}, &principal.InvalidError{Field: "reason", Reason: "must be valid UTF-8 text"}
	}
	now := s.now()
	n := store.NewFreeze{Reason: reason, IncludeDrift: req.IncludeDrift, CreatedBy: actor, At: now}
	if req.ExpiresAt != nil {
		if !req.ExpiresAt.After(now) {
			return v1.Freeze{}, &principal.InvalidError{Field: "expires_at", Reason: "must be in the future"}
		}
		exp := req.ExpiresAt.UTC()
		n.ExpiresAt = &exp
	}
	scope, target := "the server", serverFreezeTarget
	if repo != nil {
		n.RepoID = &repo.ID
		scope, target = repo.FullName, repo.FullName
	}
	if err := s.expireFreezes(ctx, now); err != nil {
		return v1.Freeze{}, err
	}
	var f store.Freeze
	err := s.st.InTx(ctx, func(tx *store.Store) error {
		var err error
		if f, err = tx.CreateFreeze(ctx, n); err != nil {
			return err
		}
		return auditIn(ctx, tx, actor, "freeze_set", target, freezeDetails(f))
	})
	if errors.Is(err, store.ErrConflict) {
		return v1.Freeze{}, principal.Wrap(principal.ErrConflict, "%s is already frozen; lift that freeze before setting another", scope)
	}
	if err != nil {
		return v1.Freeze{}, storeErr(err, "freeze %s", scope)
	}
	s.refreshFreezeGauge(ctx)
	s.eachInFlightApply(ctx, f, func(run store.Run, _ []store.RunStack) {
		s.renderQuiet(ctx, run.ID, renderOpts{})
	})
	return f.ToV1(), nil
}

// LiftFreeze lifts a freeze that is not lifted yet and, in the same
// transaction, audits it as freeze_lifted and restarts the timeout of the
// unsent dispatches it held back. It then dispatches the next wave of every
// apply it held back, unless another freeze still covers its repository or
// the apply never dispatched a wave, which the reconcile pass dispatches
// only while its plans are current; the comments and checks of the other
// applies in its scope are rendered again. The caller authorizes actor.
func (s *Service) LiftFreeze(ctx context.Context, actor string, id uuid.UUID) (v1.Freeze, error) {
	now := s.now()
	var f store.Freeze
	err := s.st.InTx(ctx, func(tx *store.Store) error {
		var err error
		if f, err = tx.LiftFreeze(ctx, id, actor, now); err != nil {
			return err
		}
		return liftedIn(ctx, tx, actor, f, now, false)
	})
	if errors.Is(err, store.ErrNotFound) {
		return v1.Freeze{}, principal.Wrap(principal.ErrNotFound, "freeze %s is not active", id)
	}
	if err != nil {
		return v1.Freeze{}, storeErr(err, "lift freeze %s", id)
	}
	s.lifted(ctx, f)
	return f.ToV1(), nil
}

// liftedIn records, in the transaction that lifts a freeze, its
// freeze_lifted audit and the restart of the timeouts it held back.
func liftedIn(ctx context.Context, tx *store.Store, actor string, f store.Freeze, now time.Time, expired bool) error {
	if _, err := tx.RestartHeldDispatches(ctx, f.RepoID, f.IncludeDrift, now); err != nil {
		return err
	}
	details := freezeDetails(f)
	if expired {
		details["expired"] = true
	}
	return auditIn(ctx, tx, actor, "freeze_lifted", freezeTarget(f), details)
}

func auditIn(ctx context.Context, tx *store.Store, actor, action, target string, details map[string]any) error {
	_, err := tx.RecordAudit(ctx, store.AuditEntry{Actor: actor, Action: action, Target: target, Details: details})
	return err
}

func (s *Service) lifted(ctx context.Context, f store.Freeze) {
	s.refreshFreezeGauge(ctx)
	s.eachInFlightApply(ctx, f, func(run store.Run, rows []store.RunStack) {
		still, err := s.activeFreeze(ctx, s.st, run.RepoID)
		if err != nil {
			s.log.WarnContext(ctx, "freeze of an apply a lifted freeze held back", "run_id", run.ID, "error", err)
			return
		}
		wave, ok := heldWave(run, rows)
		if still != nil || !ok {
			s.renderQuiet(ctx, run.ID, renderOpts{})
			return
		}
		if never, err := s.neverDispatched(ctx, run); err != nil || never {
			if err != nil {
				s.log.WarnContext(ctx, "dispatches of an apply a lifted freeze held back", "run_id", run.ID, "error", err)
			}
			s.renderQuiet(ctx, run.ID, renderOpts{})
			return
		}
		err = s.later(ctx, JobDispatchWave, DispatchWaveJob{RunID: run.ID.String(), Wave: wave},
			fmt.Sprintf("wave:%s:%d:lifted:%s", run.ID, wave, f.ID),
			func(ctx context.Context) error { return s.dispatchWave(ctx, run.ID, wave) })
		if err != nil {
			s.log.WarnContext(ctx, "dispatch an apply wave a freeze held back", "run_id", run.ID, "wave", wave, "error", err)
		}
	})
}

// expireFreezes lifts the freezes whose expiry has passed, as the
// scheduler, auditing them and restarting the timeout of the unsent
// dispatches they held back in the same transaction, and resumes what they
// held back.
func (s *Service) expireFreezes(ctx context.Context, now time.Time) error {
	var expired []store.Freeze
	err := s.st.InTx(ctx, func(tx *store.Store) error {
		var err error
		if expired, err = tx.ExpireFreezes(ctx, now); err != nil {
			return err
		}
		for _, f := range expired {
			if err := liftedIn(ctx, tx, schedulerActor, f, now, true); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return storeErr(err, "expire freezes")
	}
	for _, f := range expired {
		s.lifted(ctx, f)
	}
	return nil
}

func (s *Service) reconcileFreezes(ctx context.Context, now time.Time) error {
	err := s.expireFreezes(ctx, now)
	s.refreshFreezeGauge(ctx)
	return err
}

func heldWave(run store.Run, rows []store.RunStack) (int, bool) {
	waiting := func(w int) bool {
		return slices.ContainsFunc(rows, func(rs store.RunStack) bool { return rs.Wave == w && undispatched(rs) })
	}
	switch {
	case waiting(run.CurrentWave):
		return run.CurrentWave, true
	case waveDone(rows, run.CurrentWave) && !applyBroken(rows) && waiting(run.CurrentWave+1):
		return run.CurrentWave + 1, true
	}
	return 0, false
}

func (s *Service) eachInFlightApply(ctx context.Context, f store.Freeze, fn func(store.Run, []store.RunStack)) {
	for _, status := range []v1.RunStatus{v1.RunPending, v1.RunApplying} {
		filter := store.RunFilter{Status: status, Mode: v1.ModeApply, Limit: 500}
		if f.RepoID != nil {
			filter.RepoID = *f.RepoID
		}
		for {
			runs, next, err := s.st.ListRuns(ctx, filter)
			if err != nil {
				s.log.WarnContext(ctx, "list the applies of a freeze", "freeze_id", f.ID, "status", status, "error", err)
				break
			}
			for _, run := range runs {
				if run.Trigger == v1.TriggerManual {
					continue
				}
				rows, err := s.st.GetRunStacks(ctx, run.ID)
				if err != nil {
					s.log.WarnContext(ctx, "stacks of an apply of a freeze", "run_id", run.ID, "error", err)
					continue
				}
				fn(run, rows)
			}
			if next == "" {
				break
			}
			filter.Cursor = next
		}
	}
}

func (s *Service) activeFreeze(ctx context.Context, db *store.Store, repoID int64) (*store.Freeze, error) {
	return s.activeFreezeAt(ctx, db, repoID, s.now())
}

func (s *Service) activeFreezeAt(ctx context.Context, db *store.Store, repoID int64, at time.Time) (*store.Freeze, error) {
	f, err := db.ActiveFreeze(ctx, repoID, at)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, storeErr(err, "freeze of repository %d", repoID)
	}
	return &f, nil
}

// holdFrozenWave reports whether a freeze active at at holds back a wave
// of an apply run, logging it when one does.
func (s *Service) holdFrozenWave(ctx context.Context, db *store.Store, run store.Run, wave int, at time.Time) (bool, error) {
	if run.Mode != v1.ModeApply || run.Trigger == v1.TriggerManual {
		return false, nil
	}
	f, err := s.activeFreezeAt(ctx, db, run.RepoID, at)
	if err != nil || f == nil {
		return false, err
	}
	s.log.InfoContext(ctx, "hold an apply wave while applies are frozen", "run_id", run.ID, "wave", wave, "freeze_id", f.ID)
	return true, nil
}

// dispatchFrozen reports whether a freeze active at at holds back sending
// a dispatch of a run: of an apply wave, or of a drift check under
// include_drift.
func (s *Service) dispatchFrozen(ctx context.Context, run store.Run, wave int, at time.Time) (bool, error) {
	if run.Mode == v1.ModeDrift {
		return s.driftFrozen(ctx, run.RepoID, at)
	}
	return s.holdFrozenWave(ctx, s.st, run, wave, at)
}

// holdFrozenDispatch keeps an unsent dispatch a freeze active at now, the
// time of the reconcile pass that swept expired freezes, holds back for
// after the freeze, restarting its timeout, and reports whether it did.
func (s *Service) holdFrozenDispatch(ctx context.Context, d store.Dispatch, now time.Time) (bool, error) {
	run, err := s.st.GetRun(ctx, d.RunID)
	if err != nil {
		return false, storeErr(err, "run %s", d.RunID)
	}
	if run.Status.Terminal() {
		return false, nil
	}
	frozen, err := s.dispatchFrozen(ctx, run, d.Wave, now)
	if err != nil || !frozen {
		return false, err
	}
	if _, err := s.st.RestartUnsentDispatch(ctx, d.ID, now); err != nil {
		return true, storeErr(err, "hold dispatch %s", d.ID)
	}
	return true, nil
}

func (s *Service) refreshFreezeGauge(ctx context.Context) {
	active, err := s.st.ListActiveFreezes(ctx, s.now())
	if err != nil {
		s.log.WarnContext(ctx, "count freezes", "error", err)
		return
	}
	var repos, server int
	for _, f := range active {
		if f.ServerWide() {
			server++
		} else {
			repos++
		}
	}
	s.m.SetFreezesActive(repos, server)
}

func reportFreeze(f *store.Freeze) *report.Freeze {
	if f == nil {
		return nil
	}
	return &report.Freeze{ServerWide: f.ServerWide(), Reason: f.Reason, By: f.CreatedBy, At: f.CreatedAt, ExpiresAt: f.ExpiresAt}
}

func freezeTarget(f store.Freeze) string {
	if f.ServerWide() {
		return serverFreezeTarget
	}
	return f.Repo
}

func freezeDetails(f store.Freeze) map[string]any {
	d := map[string]any{"freeze_id": f.ID.String(), "reason": f.Reason, "include_drift": f.IncludeDrift, "server_wide": f.ServerWide()}
	if !f.ServerWide() {
		d["repo"] = f.Repo
	}
	if f.ExpiresAt != nil {
		d["expires_at"] = f.ExpiresAt.UTC().Format(time.RFC3339)
	}
	return d
}

func frozenMessage(f store.Freeze) string {
	scope := f.Repo
	if f.ServerWide() {
		scope = "every repository of this server"
	}
	msg := fmt.Sprintf("applies to %s are frozen since %s by %s: %s", scope, f.CreatedAt.UTC().Format(time.RFC3339), f.CreatedBy, f.Reason)
	if f.ExpiresAt != nil {
		msg += fmt.Sprintf(" (until %s)", f.ExpiresAt.UTC().Format(time.RFC3339))
	}
	return msg
}

func frozenAPIError(f store.Freeze) error {
	return &principal.CodedError{Kind: principal.ErrLocked, Code: v1.ErrCodeFrozen, Message: frozenMessage(f),
		Details: map[string]any{"freeze": f.ToV1()}}
}
