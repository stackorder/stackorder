package runs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/config"
	"github.com/stackorder/stackorder/internal/principal"
	"github.com/stackorder/stackorder/internal/store"
)

const (
	removalRefusalPrefix   = "this pull request removes a stack that a stack left in the graph still depends on: "
	removalUncheckedPrefix = "the server could not check whether this pull request removes a stack that a stack left in the graph still depends on: "
)

func (s *Service) removedStacks(ctx context.Context, repo store.Repo, sha string, head *v1.Graph, changed []string) ([]v1.RemovedStack, *v1.Graph, error) {
	def, _, err := s.st.GetDefaultGraph(ctx, repo.ID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, nil, nil
	case err != nil:
		return nil, nil, storeErr(err, "default graph of %s", repo.FullName)
	}
	present := make(map[string]bool, len(head.Stacks))
	for _, st := range head.Stacks {
		present[st.Key] = true
	}
	rootChanged := slices.ContainsFunc(changed, func(p string) bool { return strings.TrimPrefix(p, "./") == config.RootFile })
	exists := map[string]bool{}
	var out []v1.RemovedStack
	for _, st := range def.Stacks {
		if present[st.Key] || !localTo(def, st) {
			continue
		}
		if dir := stackDir(st); !changesUnder(changed, dir) {
			if !rootChanged {
				continue
			}
			ok, checked := exists[dir]
			if !checked {
				if ok, err = s.pathAt(ctx, repo, sha, dir); err != nil {
					return nil, nil, err
				}
				exists[dir] = ok
			}
			if !ok {
				continue
			}
		}
		r, err := s.removedStack(ctx, repo, st)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b v1.RemovedStack) int { return strings.Compare(a.Key, b.Key) })
	return out, def, nil
}

func (s *Service) pathAt(ctx context.Context, repo store.Repo, sha, dir string) (bool, error) {
	c, err := s.client(ctx, repo)
	if err != nil {
		return false, err
	}
	ok, err := c.DirExists(ctx, repo.FullName, dir, sha)
	if err != nil {
		return false, fmt.Errorf("runs: %s of %s at %s: %w", dir, repo.FullName, shortSHA(sha), err)
	}
	return ok, nil
}

func changesUnder(changed []string, dir string) bool {
	for _, p := range changed {
		p = strings.TrimPrefix(p, "./")
		if dir == "" || strings.HasPrefix(p, dir+"/") || strings.HasPrefix(dir+"/", p+"/") {
			return true
		}
	}
	return false
}

func (s *Service) removedStack(ctx context.Context, repo store.Repo, st v1.Stack) (v1.RemovedStack, error) {
	out := v1.RemovedStack{Key: st.Key, Path: stackDir(st)}
	row, err := s.st.GetStackByKey(ctx, repo.ID, st.Key)
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		return out, storeErr(err, "stack %s", st.Key)
	default:
		if row.StateObject != nil {
			obj := *row.StateObject
			out.State = &obj
		}
		res, err := s.st.GetStackResources(ctx, row.ID)
		switch {
		case errors.Is(err, store.ErrNotFound):
		case err != nil:
			return out, storeErr(err, "resources of %s", st.Key)
		default:
			n := res.Total
			out.Resources = &n
		}
	}
	if out.State == nil {
		out.State = backendObject(st)
	}
	return out, nil
}

func backendObject(st v1.Stack) *v1.StateObject {
	be := st.Backend
	if be == nil || be.Type != "s3" || be.Bucket == "" || be.Key == "" {
		return nil
	}
	return &v1.StateObject{
		Bucket:   be.Bucket,
		Key:      config.StateObjectKey(be.WorkspaceKeyPrefix, st.Workspace, be.Key),
		Region:   be.Region,
		Endpoint: be.Endpoint,
	}
}

func removalDependencies(head, def *v1.Graph, removed []v1.RemovedStack) []string {
	if len(removed) == 0 {
		return nil
	}
	gone := make(map[string]bool, len(removed))
	for _, r := range removed {
		gone[r.Key] = true
	}
	local := map[string]bool{}
	present := make(map[string]bool, len(head.Stacks))
	instance := map[string]string{}
	for _, st := range head.Stacks {
		present[st.Key] = true
		if localTo(head, st) {
			local[st.Key] = true
			instance[st.Key] = cmp.Or(st.Instance, store.KeyInstance(st.Key, st.Path))
		}
	}
	reads := map[string]map[stateObjectRef]bool{}
	for _, e := range head.Edges {
		if e.Type != v1.EdgeReadsState || e.Meta["bucket"] == "" {
			continue
		}
		if reads[e.From.Key] == nil {
			reads[e.From.Key] = map[stateObjectRef]bool{}
		}
		reads[e.From.Key][stateObjectOf(e)] = true
	}
	moved := movedStacks(head, def, gone)
	var refused []string
	for _, e := range head.Edges {
		if e.Type != v1.EdgeDependsOn || e.From.Kind != v1.NodeStack || e.To.Kind != v1.NodeStack || !local[e.From.Key] {
			continue
		}
		target := e.To.Key
		if !present[target] {
			target = defaultBranchTarget(def, instance[e.From.Key], target)
		}
		if gone[target] {
			refused = append(refused, fmt.Sprintf("stack %s depends_on stack %s", e.From.Key, target))
		}
	}
	if def != nil {
		for _, e := range def.Edges {
			if e.Type != v1.EdgeReadsState || e.From.Kind != v1.NodeStack || !gone[e.To.Key] {
				continue
			}
			if local[e.From.Key] {
				if e.Meta["bucket"] == "" || !reads[e.From.Key][stateObjectOf(e)] {
					refused = append(refused, fmt.Sprintf("stack %s reads the state of stack %s", e.From.Key, e.To.Key))
				}
				continue
			}
			for _, to := range moved[e.From.Key] {
				if e.Meta["bucket"] == "" || !reads[to][stateObjectOf(e)] {
					refused = append(refused, fmt.Sprintf("stack %s, moved from %s, reads the state of stack %s", to, e.From.Key, e.To.Key))
				}
			}
		}
	}
	return slices.Compact(slices.Sorted(slices.Values(refused)))
}

func movedStacks(head, def *v1.Graph, gone map[string]bool) map[string][]string {
	if def == nil {
		return nil
	}
	known := make(map[string]bool, len(def.Stacks))
	from := map[stateObjectRef][]string{}
	for _, st := range def.Stacks {
		known[st.Key] = true
		if obj := backendObject(st); obj != nil && gone[st.Key] && localTo(def, st) {
			ref := stateObjectRef{bucket: obj.Bucket, key: obj.Key, endpoint: obj.Endpoint}
			from[ref] = append(from[ref], st.Key)
		}
	}
	moved := map[string][]string{}
	for _, st := range head.Stacks {
		obj := backendObject(st)
		if obj == nil || known[st.Key] || !localTo(head, st) {
			continue
		}
		for _, old := range from[stateObjectRef{bucket: obj.Bucket, key: obj.Key, endpoint: obj.Endpoint}] {
			moved[old] = append(moved[old], st.Key)
		}
	}
	return moved
}

type stateObjectRef struct{ bucket, key, endpoint string }

func stateObjectOf(e v1.Edge) stateObjectRef {
	return stateObjectRef{bucket: e.Meta["bucket"], key: e.Meta["key"], endpoint: e.Meta["endpoint"]}
}

func defaultBranchTarget(def *v1.Graph, instance, target string) string {
	p, suffix := v1.SplitStackKey(target)
	if def == nil || suffix != "" {
		return target
	}
	var keys []string
	for _, st := range def.Stacks {
		if !localTo(def, st) || stackDir(st) != p {
			continue
		}
		if st.Key == target {
			return target
		}
		keys = append(keys, st.Key)
	}
	if instance != "" {
		if k := v1.StackKey(p, instance); slices.Contains(keys, k) {
			return k
		}
	}
	if len(keys) == 1 {
		return keys[0]
	}
	return target
}

func removalRefusal(refused []string) string {
	return removalRefusalPrefix + strings.Join(refused, "; ") +
		". Deleting a stack's directory destroys nothing, and the dependent would keep running against what the removed stack left behind. " +
		"Remove each dependency in a pull request merged before this one, or keep the stack"
}

func (v planView) removalRefusal() string {
	i := slices.IndexFunc(v.runs, func(r store.Run) bool { return r.Removed != nil })
	if i < 0 || v.runs[i].Status != v1.RunFailed {
		return ""
	}
	for _, w := range v.runs[i].Warnings {
		reason, ok := strings.CutPrefix(w, resolveFailurePrefix)
		if ok && (strings.HasPrefix(reason, removalRefusalPrefix) || strings.HasPrefix(reason, removalUncheckedPrefix)) {
			return capitalizeFirst(reason) + "."
		}
	}
	return ""
}

type removalRefused string

func (r removalRefused) Error() string { return string(r) }

func removalRefusedAt(ctx context.Context, db *store.Store, repoID int64, pr int, sha string) (string, error) {
	f := store.RunFilter{RepoID: repoID, PRNumber: pr, SHA: sha, Mode: v1.ModePlan, Limit: 500}
	for {
		runs, next, err := db.ListRuns(ctx, f)
		if err != nil {
			return "", storeErr(err, "plan runs of pull request %d", pr)
		}
		for _, r := range runs {
			if r.Status != v1.RunSuperseded && r.Removed != nil {
				return planView{runs: []store.Run{r}}.removalRefusal(), nil
			}
		}
		if next == "" {
			return "", nil
		}
		f.Cursor = next
	}
}

func (v planView) removed() []v1.RemovedStack {
	for _, r := range v.runs {
		if r.Removed != nil {
			return r.Removed
		}
	}
	return nil
}

func capitalizeFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// AcknowledgeRemoval clears the removed-with-resources flag of a stack for
// a human with push permission, or for an API key, and audits it in the
// same transaction. A stack without the flag is left alone and nothing is
// audited.
func (s *Service) AcknowledgeRemoval(ctx context.Context, actor string, stackID string, req v1.AcknowledgeRemovalRequest) error {
	id, err := uuid.Parse(strings.TrimSpace(stackID))
	if err != nil {
		return &principal.InvalidError{Field: "stack_id", Reason: fmt.Sprintf("%q is not a stack id", stackID)}
	}
	stack, err := s.st.GetStack(ctx, id)
	if err != nil {
		return storeErr(err, "stack %s", stackID)
	}
	repo, err := s.st.GetRepo(ctx, stack.RepoID)
	if err != nil {
		return storeErr(err, "repository of stack %s", stackID)
	}
	if err := s.authorizeActor(ctx, actor, repo); err != nil {
		return err
	}
	var cleared bool
	err = s.st.InTx(ctx, func(tx *store.Store) error {
		var (
			removedAt *time.Time
			err       error
		)
		if cleared, removedAt, err = tx.AcknowledgeRemoval(ctx, stack.ID, req.RemovedAt); err != nil || !cleared {
			return err
		}
		details := map[string]any{"repo": repo.FullName, "stack": stack.Key, "stack_id": stack.ID.String(), "reason": req.Reason, "removed_at": *removedAt}
		_, err = tx.RecordAudit(ctx, store.AuditEntry{Actor: cmp.Or(actor, schedulerActor), Action: "acknowledge_removal",
			Target: v1.QualifiedStackKey(repo.FullName, stack.Key), Details: details})
		return err
	})
	if errors.Is(err, store.ErrConflict) {
		return principal.Wrap(principal.ErrConflict, "the removal of %s changed since it was listed; reload it and review it again", stack.Key)
	}
	if err != nil {
		return storeErr(err, "acknowledge removal of %s", stack.Key)
	}
	if !cleared {
		return nil
	}
	if err := s.refreshRemovedGauge(ctx); err != nil {
		s.log.WarnContext(ctx, "count removed stacks with resources", "error", err)
	}
	return nil
}
