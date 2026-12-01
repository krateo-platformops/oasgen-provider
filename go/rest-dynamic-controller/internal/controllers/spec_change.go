// Spec edits a kind cannot apply (#1050).
//
// A kind that declares no update verb, or whose compareScope does not cover an edited field and whose update
// body does not carry it, used to report Ready=True/Available after a spec edit that was never sent to the
// vendor: the comparison did not look at the field (so no drift), and the runtime's UpdateNotDeclared is
// gated on drift. Nothing said the edit was dropped, and the observedGeneration stamp claimed convergence at a
// generation whose change was never sent.
//
// WHY A DIGEST AND NOT GENERATION. Generation only ever advances: a revert is generation+1, never a return to
// an earlier value, so no generation comparison can tell "reverted" from "edited again". Nothing else records
// the spec as it was last applied (measured: GetGeneration() has four call sites here, all building drift
// signatures). So this records, at each write that sent the spec, a digest of what was sent, and compares it
// on every observe. Equal means the spec matches what was applied and the condition must clear.
//
// WHAT IS RECORDED: one short SHA-256 prefix per TOP-LEVEL spec field, as a JSON object in one annotation,
// never a value. One digest for the whole spec would detect an edit but could not NAME the field, and the
// message must name it: it is the only guidance an operator sees when a composition goes red. Per-field
// digests are still digests -- the spec is itself readable by anyone who can `get` the CR, so what this adds
// is only the PREVIOUS applied value, and only as a hash (#598's reasoning: a readable salt is not a salt, so
// none is pretended; a low-entropy previous value such as a boolean is recoverable, which is accepted because
// the spec being compared against is already public to the same readers).
//
// ADOPTION, AND ITS STATED LIMITATION. A kind with no update verb never writes again after its create, so a CR
// that predates this version would never acquire a digest and the condition could never fire for it -- the
// fix would miss exactly the population it was built for. So the first observe that finds no digest records the
// baseline, treating the CURRENT spec as applied, and reports nothing.
//
// LIMITATION: AN EDIT DROPPED BEFORE THE UPGRADE IS INVISIBLE. Its spec becomes the baseline, so it reads as
// applied. Only edits made after the baseline are detected. This is deliberate and not worked around: nothing
// records what was applied before this version, so any workaround would be a guess.
package restResources

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"strings"

	"github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/apiaction"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/pathparsing"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// annotationAppliedSpecDigest holds {"<top-level spec field>": "<12 hex>"} for the spec as last APPLIED
// (sent by a create or an update that carries the field). Digests only: see the file comment.
const annotationAppliedSpecDigest = "krateo.io/applied-spec-digest"

// specFieldDigests digests each top-level field of spec. json.Marshal sorts map keys, so the digest is stable
// across processes and across the apiserver's re-ordering of an object.
func specFieldDigests(mg *unstructured.Unstructured) map[string]string {
	out := map[string]string{}
	if mg == nil {
		return out
	}
	spec, _, _ := unstructured.NestedMap(mg.Object, "spec")
	for k, v := range spec {
		raw, err := json.Marshal(v)
		if err != nil {
			continue
		}
		sum := sha256.Sum256(raw)
		out[k] = hex.EncodeToString(sum[:])[:12]
	}
	return out
}

// recordedSpecDigests reads the annotation. ok is false for absent, empty or unparseable, all of which mean
// "no baseline" and are re-baselined rather than read as "everything changed".
func recordedSpecDigests(mg *unstructured.Unstructured) (map[string]string, bool) {
	raw := mg.GetAnnotations()[annotationAppliedSpecDigest]
	if raw == "" {
		return nil, false
	}
	var out map[string]string
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return nil, false
	}
	return out, true
}

func encodeSpecDigests(m map[string]string) string {
	raw, _ := json.Marshal(m) // map[string]string cannot fail to marshal
	return string(raw)
}

// changedSpecFields lists, sorted, every top-level field whose digest differs between the recorded and the
// current spec, including a field added or removed since.
func changedSpecFields(recorded, now map[string]string) []string {
	var out []string
	for k, v := range now {
		if rv, ok := recorded[k]; !ok || rv != v {
			out = append(out, k)
		}
	}
	for k := range recorded {
		if _, ok := now[k]; !ok {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// topLevelSpecField returns the first segment of a spec path, tolerating a "spec." prefix.
func topLevelSpecField(path string) string {
	path = strings.TrimPrefix(path, "spec.")
	segs, err := pathparsing.ParsePath(path)
	if err != nil || len(segs) == 0 {
		return ""
	}
	return segs[0]
}

// specChangeScope says what the kind does with an edited top-level field.
type specChangeScope struct {
	// NoUpdate: the kind declares no update verb at all. Selects the message's cause and remedy.
	NoUpdate bool
	// Covered: the drift comparison looked at this field and agreed with the vendor, so an edit to it is not
	// dropped. nil means no comparison ran this pass, so nothing is covered.
	Covered func(field string) bool
	// Carried: an update would send this field, so an edit to it is applied by the update the runtime
	// dispatches on a spec change and recorded by it. Not the observe's business to report; reporting it would
	// flag a healthy kind in the window between the edit and its update.
	Carried func(field string) bool
}

func (s specChangeScope) covered(f string) bool { return s.Covered != nil && s.Covered(f) }
func (s specChangeScope) carried(f string) bool { return s.Carried != nil && s.Carried(f) }

// specChangeMessage names the field(s) and the remedy, and tells the two causes apart because their remedies
// differ: no update verb at all versus a field the comparison never looks at.
func specChangeMessage(fields []string, generation int64, noUpdate bool) string {
	named := make([]string, len(fields))
	for i, f := range fields {
		named[i] = "spec." + f
	}
	list := strings.Join(named, ", ")
	if noUpdate {
		return fmt.Sprintf("%s changed at generation %d but this kind declares no update verb; "+
			"revert the change or declare one in the RestDefinition", list, generation)
	}
	verb := "is"
	if len(fields) > 1 {
		verb = "are"
	}
	return fmt.Sprintf("%s changed at generation %d; %s %s outside this kind's compareScope, so the change is "+
		"never compared; revert it or widen compareScope", list, generation, list, verb)
}

// assessSpecChange is Observe's one call. It returns the condition to report, or nil.
//
//   - no recorded digest: record the current spec as the baseline and report nothing (adoption).
//   - nothing differs: nothing to report.
//   - a differing field the comparison covered (and agreed on): adopted into the record, not reported.
//   - a differing field an update would carry: left alone; the update records it.
//   - anything else is dropped: reported.
//
// A failed annotation write is logged and not returned: a missed baseline is retried on the next pass, and
// failing an otherwise healthy observation for bookkeeping would turn this detector into the outage.
//
// THE ANNOTATION WRITE REBINDS mg to the apiserver's copy, so callers must have persisted any in-memory
// status change first, and must call this before making new ones.
func (h *handler) assessSpecChange(ctx context.Context, mg *unstructured.Unstructured, sc specChangeScope, log logging.Logger) *metav1.Condition {
	now := specFieldDigests(mg)
	rec, ok := recordedSpecDigests(mg)
	if !ok {
		if err := h.patchAnnotations(ctx, mg, map[string]interface{}{annotationAppliedSpecDigest: encodeSpecDigests(now)}); err != nil {
			log.Error(err, "Recording the applied-spec baseline; it will be retried on the next pass")
		}
		return nil
	}
	changed := changedSpecFields(rec, now)
	if len(changed) == 0 {
		return nil
	}
	var dropped []string
	adopted := maps.Clone(rec)
	for _, f := range changed {
		switch {
		case sc.covered(f):
			if v, present := now[f]; present {
				adopted[f] = v
			} else {
				delete(adopted, f)
			}
		case sc.carried(f):
		default:
			dropped = append(dropped, f)
		}
	}
	if enc := encodeSpecDigests(adopted); enc != mg.GetAnnotations()[annotationAppliedSpecDigest] {
		if err := h.patchAnnotations(ctx, mg, map[string]interface{}{annotationAppliedSpecDigest: enc}); err != nil {
			log.Error(err, "Recording the covered spec change")
		}
	}
	if len(dropped) == 0 {
		return nil
	}
	msg := specChangeMessage(dropped, mg.GetGeneration(), sc.NoUpdate)
	c := condition.SpecChangeOutsideCompareScope(msg)
	if sc.NoUpdate {
		c = condition.SpecChangeNoUpdateVerb(msg)
	}
	return &c
}

// recordAppliedSpec records what a write that SENT the spec carried. carried nil means the whole spec (a
// create, or an update delegated to a RESTAction that forwards it all). Otherwise only the fields the update
// body carries advance; a field it cannot carry keeps its recorded digest, so the edit stays visible.
//
// Called AFTER the write's status update, because the annotation patch rebinds mg. A failure is logged and
// not returned: the write already landed, and failing would make the runtime repeat it.
func (h *handler) recordAppliedSpec(ctx context.Context, mg *unstructured.Unstructured, carried func(string) bool, log logging.Logger) {
	now := specFieldDigests(mg)
	base := now
	if carried != nil {
		rec, ok := recordedSpecDigests(mg)
		if !ok {
			rec = now // no baseline yet: the current spec is taken as applied (see the file comment)
		}
		base = maps.Clone(rec)
		for f := range now {
			if carried(f) {
				base[f] = now[f]
			}
		}
		for f := range rec {
			if _, present := now[f]; !present && carried(f) {
				delete(base, f)
			}
		}
	}
	enc := encodeSpecDigests(base)
	if enc == mg.GetAnnotations()[annotationAppliedSpecDigest] {
		return
	}
	if err := h.patchAnnotations(ctx, mg, map[string]interface{}{annotationAppliedSpecDigest: enc}); err != nil {
		log.Error(err, "Recording the applied spec digest", "kind", mg.GetKind())
	}
}

// declaresUpdate reports whether the kind has any way to apply an update: a RESTAction, or an update verb.
func declaresUpdate(res *getter.Resource) bool {
	if res.UpdateApiRef != nil {
		return true
	}
	for _, v := range res.VerbsDescription {
		if strings.EqualFold(v.Action, string(apiaction.Update)) {
			return true
		}
	}
	return false
}

// updateCarriedField builds the "would an update send this field" predicate. Unknown reads as CARRIED, because
// this feature's failure must be silence and never a false red on a healthy kind: a document that cannot be
// introspected, or a RESTAction update (which forwards the whole spec), says nothing here.
func (h *handler) updateCarriedField(ctx context.Context, cs *clientSet, res *getter.Resource) func(string) bool {
	if res.UpdateApiRef != nil {
		return func(string) bool { return true }
	}
	for i := range res.VerbsDescription {
		v := &res.VerbsDescription[i]
		if !strings.EqualFold(v.Action, string(apiaction.Update)) {
			continue
		}
		ucli, err := cs.For(ctx, string(apiaction.Update))
		if err != nil {
			return func(string) bool { return true }
		}
		paths, err := ucli.UpdatableBodyPaths(v.Method, v.Path)
		if err != nil {
			return func(string) bool { return true }
		}
		set := map[string]bool{}
		for _, p := range paths {
			if f := topLevelSpecField(p); f != "" {
				set[f] = true
			}
		}
		// A field mapped into the request is carried even where the body names it differently.
		for _, m := range v.RequestFieldMapping {
			if f := topLevelSpecField(m.InCustomResource); f != "" {
				set[f] = true
			}
		}
		for _, m := range v.FieldMapping {
			if f := topLevelSpecField(m.InCustomResource); f != "" {
				set[f] = true
			}
		}
		return func(f string) bool { return set[f] }
	}
	return func(string) bool { return false }
}

// compareCoveredField builds "does the drift comparison look at this top-level field" for the kind's scope.
func compareCoveredField(res *getter.Resource, carried func(string) bool) func(string) bool {
	switch res.CompareScope {
	case compareScopeIdentifiersAndStatus:
		set := map[string]bool{}
		for _, p := range res.Identifiers {
			set[topLevelSpecField(p)] = true
		}
		for _, p := range res.AdditionalStatusFields {
			set[topLevelSpecField(p)] = true
		}
		return func(f string) bool { return set[f] }
	case compareScopeUpdatable:
		// The comparison is projected onto the update body's paths, which is what carried computes.
		return carried
	default:
		return func(string) bool { return true }
	}
}

// specChangeScopeFor assembles the scope for one observe. comparisonRan is false when this pass never reached
// the drift comparison, in which case nothing counts as covered.
//
// A kind whose runtime declared verb set omits update withholds Update whatever the RestDefinition's
// verbsDescription says, so nothing is carried there.
func (h *handler) specChangeScopeFor(ctx context.Context, cs *clientSet, res *getter.Resource, comparisonRan bool) specChangeScope {
	noUpdate := h.updateNotDeclared() || !declaresUpdate(res)
	sc := specChangeScope{NoUpdate: noUpdate}
	carried := func(string) bool { return false }
	if !noUpdate {
		carried = h.updateCarriedField(ctx, cs, res)
		sc.Carried = carried
	}
	if comparisonRan {
		sc.Covered = compareCoveredField(res, carried)
	}
	return sc
}
