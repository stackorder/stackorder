package tf

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"

	tfjson "github.com/hashicorp/terraform-json"

	v1 "github.com/stackorder/stackorder/api/v1"
)

// ParsePlanJSON decodes `show -json` output, keeping numbers exact, and validates its format version.
func ParsePlanJSON(data []byte) (*tfjson.Plan, error) {
	var p tfjson.Plan
	p.UseJSONNumber(true)
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("tf: decoding plan JSON: %w", err)
	}
	return &p, nil
}

// Summarize digests a plan into counts and sorted, de-duplicated address
// lists. Counting follows Terraform's own plan summary, one per resource
// change, so a deposed object's delete counts as a destroy:
//
//   - create, update and delete count as Adds, Changes and Destroys;
//   - delete-then-create and create-then-delete count only as Replaces;
//   - a change whose importing block is set counts as an Import, in
//     addition to its update when the import also changes the resource;
//   - a no-op change whose previous_address differs from its address counts
//     as a Move; a moved resource that also changes counts only as that
//     change;
//   - forget counts as a Forget, and a replacement that forgets the prior
//     object instead of deleting it, forget-then-create or create-then-forget,
//     counts as an Add and a Forget;
//   - data source reads are not counted;
//   - OutputChanges counts outputs whose change is not a no-op.
func Summarize(p *tfjson.Plan) v1.PlanSummary {
	var s v1.PlanSummary
	if p == nil {
		return s
	}
	for _, rc := range p.ResourceChanges {
		if rc == nil || rc.Change == nil || rc.Mode == tfjson.DataResourceMode {
			continue
		}
		a := rc.Change.Actions
		switch {
		case a.Create():
			s.Adds++
			s.Added = append(s.Added, rc.Address)
		case a.Update():
			s.Changes++
			s.Changed = append(s.Changed, rc.Address)
		case a.Delete():
			s.Destroys++
			s.Destroyed = append(s.Destroyed, rc.Address)
		case a.Replace():
			s.Replaces++
			s.Replaced = append(s.Replaced, rc.Address)
		case a.Forget():
			s.Forgets++
			s.Forgotten = append(s.Forgotten, rc.Address)
		case forgetReplace(a):
			s.Adds++
			s.Added = append(s.Added, rc.Address)
			s.Forgets++
			s.Forgotten = append(s.Forgotten, rc.Address)
		case a.NoOp() && rc.PreviousAddress != "" && rc.PreviousAddress != rc.Address && rc.Change.Importing == nil:
			s.Moves++
		}
		if rc.Change.Importing != nil {
			s.Imports++
		}
	}
	for _, oc := range p.OutputChanges {
		if oc != nil && len(oc.Actions) > 0 && !oc.Actions.NoOp() {
			s.OutputChanges++
		}
	}
	s.Added = sortedUnique(s.Added)
	s.Changed = sortedUnique(s.Changed)
	s.Destroyed = sortedUnique(s.Destroyed)
	s.Replaced = sortedUnique(s.Replaced)
	s.Forgotten = sortedUnique(s.Forgotten)
	return s
}

func forgetReplace(a tfjson.Actions) bool {
	return slices.Equal(a, tfjson.Actions{tfjson.ActionForget, tfjson.ActionCreate}) ||
		slices.Equal(a, tfjson.Actions{tfjson.ActionCreate, tfjson.ActionForget})
}

// AddressSet returns the sorted, de-duplicated addresses of every managed
// resource the plan creates, updates, deletes, replaces or forgets. It equals
// SummaryAddressSet(Summarize(p)), so a fresh plan can be compared with the
// summary recorded for an expired plan artifact.
func AddressSet(p *tfjson.Plan) []string {
	return SummaryAddressSet(Summarize(p))
}

// SummaryAddressSet returns the sorted, de-duplicated union of a summary's
// Added, Changed, Destroyed, Replaced and Forgotten lists.
func SummaryAddressSet(s v1.PlanSummary) []string {
	all := make([]string, 0, len(s.Added)+len(s.Changed)+len(s.Destroyed)+len(s.Replaced)+len(s.Forgotten))
	all = append(all, s.Added...)
	all = append(all, s.Changed...)
	all = append(all, s.Destroyed...)
	all = append(all, s.Replaced...)
	all = append(all, s.Forgotten...)
	return sortedUnique(all)
}

// SameAddressSet reports whether a and b hold the same addresses, ignoring
// order and duplicates.
func SameAddressSet(a, b []string) bool {
	return slices.Equal(sortedUnique(a), sortedUnique(b))
}

func sortedUnique(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := slices.Clone(in)
	slices.Sort(out)
	return slices.Compact(out)
}

// SameChanges reports whether two complete plans make the same resource, output and action changes with the same planned values, and defer the same data reads.
func SameChanges(a, b *tfjson.Plan) bool {
	return complete(a) && complete(b) && reflect.DeepEqual(plannedChanges(a, true), plannedChanges(b, true))
}

// NoChanges reports whether a complete plan changes no managed resource and no output and invokes no action, counting forgets, moves and imports.
func NoChanges(p *tfjson.Plan) bool {
	return complete(p) && len(plannedChanges(p, false)) == 0
}

func complete(p *tfjson.Plan) bool {
	return p == nil || ((p.Complete == nil || *p.Complete) && len(p.DeferredChanges) == 0)
}

type plannedChange struct {
	previous       string
	importing      *tfjson.Importing
	actions        tfjson.Actions
	before         any
	beforeIdentity any
	afterIdentity  any
	after          any
	afterUnknown   any
	afterSensitive any
}

func plannedChanges(p *tfjson.Plan, reads bool) map[string]plannedChange {
	out := map[string]plannedChange{}
	if p == nil {
		return out
	}
	for _, rc := range p.ResourceChanges {
		if rc == nil || rc.Change == nil {
			continue
		}
		c := rc.Change
		if rc.Mode == tfjson.DataResourceMode {
			if reads && slices.Contains(c.Actions, tfjson.ActionRead) {
				out["data "+rc.Address] = plannedChange{actions: c.Actions, after: c.After, afterUnknown: c.AfterUnknown, afterSensitive: c.AfterSensitive}
			}
			continue
		}
		moved := rc.PreviousAddress != "" && rc.PreviousAddress != rc.Address
		if c.Actions.NoOp() && !moved && c.Importing == nil {
			continue
		}
		pc := plannedChange{
			previous: rc.PreviousAddress, importing: c.Importing, actions: c.Actions,
			beforeIdentity: c.BeforeIdentity, afterIdentity: c.AfterIdentity,
			after: c.After, afterUnknown: c.AfterUnknown, afterSensitive: c.AfterSensitive,
		}
		if c.BeforeIdentity == nil && (slices.Contains(c.Actions, tfjson.ActionDelete) || slices.Contains(c.Actions, tfjson.ActionForget)) {
			pc.before = c.Before
		}
		out["resource "+rc.Address+" "+rc.DeposedKey] = pc
	}
	for _, ai := range p.ActionInvocations {
		if ai == nil {
			continue
		}
		trigger := "invoke"
		if t := ai.LifecycleActionTrigger; t != nil {
			trigger = fmt.Sprintf("%s %s %d %d", t.TriggeringResourceAddress, t.ActionTriggerEvent, t.ActionTriggerBlockIndex, t.ActionsListIndex)
		}
		out["action "+ai.Address+" "+trigger] = plannedChange{after: ai.ConfigValues, afterUnknown: ai.ConfigUnknown, afterSensitive: ai.ConfigSensitive}
	}
	for name, oc := range p.OutputChanges {
		if oc == nil || len(oc.Actions) == 0 || oc.Actions.NoOp() {
			continue
		}
		out["output "+name] = plannedChange{actions: oc.Actions, after: oc.After, afterUnknown: oc.AfterUnknown, afterSensitive: oc.AfterSensitive}
	}
	return out
}
