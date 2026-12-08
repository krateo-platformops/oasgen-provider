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
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/comparison"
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
	// Unreturned: the scope WOULD compare this field, but this pass could not look at it -- the vendor's response
	// does not return it, it is not a required path, not a field the request is addressed by, and not declared
	// empty (#1064). Always a subset of what Covered refuses. The evidence VOID withholds verdicts on
	// exactly these fields. nil means no comparison ran.
	Unreturned func(field string) bool
	// EvidenceVoid: the scope has candidate fields and the response returned NONE of them. That is far more likely
	// a mapping or responseTransform problem (a body whose top-level keys do not line up with the spec, or one a
	// transform emptied) than N independent dropped edits, so every verdict that rests on "the response does not
	// return it" is VOID this pass: an unreadable instrument, NOT evidence about the resource (#1064).
	EvidenceVoid bool
	// Candidates is how many spec fields the scope would compare; reported when the evidence is void.
	Candidates int
	// FullSpec: the kind compares the whole spec, so "outside compareScope" would be the wrong remedy for a
	// field that is simply never returned.
	FullSpec bool
	// Carried: an update would send this field, so an edit to it is applied by the update the runtime
	// dispatches on a spec change and recorded by it. Not the observe's business to report; reporting it would
	// flag a healthy kind in the window between the edit and its update.
	Carried func(field string) bool
}

func (s specChangeScope) covered(f string) bool { return s.Covered != nil && s.Covered(f) }
func (s specChangeScope) carried(f string) bool { return s.Carried != nil && s.Carried(f) }
func (s specChangeScope) unreturned(f string) bool {
	return s.Unreturned != nil && s.Unreturned(f)
}

// specChangeMessage names the field(s) and the remedy, and tells the two causes apart because their remedies
// differ: no update verb at all versus a field the comparison never looks at.
func specChangeMessage(fields []string, generation int64, noUpdate, fullSpec bool) string {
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
	if fullSpec {
		// compareScope already covers the whole spec, so widening it is not a remedy. The field is not returned
		// by the vendor and not sent by the update, so nothing ever looks at it or applies it (#1064).
		return fmt.Sprintf("%s changed at generation %d; %s %s neither returned by the vendor's response nor sent by "+
			"this kind's update, so the change is never compared and never applied; revert it, or -- if the vendor's "+
			"update accepts this field -- declare it in the update body", list, generation, list, verb)
	}
	return fmt.Sprintf("%s changed at generation %d; %s %s outside this kind's compareScope, so the change is "+
		"never compared; revert it or widen compareScope", list, generation, list, verb)
}

// assessSpecChange is Observe's one call. It returns the condition to report, or nil.
//
//   - no recorded digest: record the current spec as the baseline and report nothing (adoption).
//   - nothing differs: nothing to report.
//   - a differing field the comparison covered (and agreed on): adopted into the record, not reported.
//   - any other differing field an update would carry: left alone, neither adopted nor reported; the update
//     records it. That includes a carried field the vendor does not return: there is no signal for it.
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
	voided := 0
	for _, f := range changed {
		// VOID: a verdict that rests on the response's silence is withheld, and the digest is left alone so the
		// next pass re-evaluates once the response is readable again.
		if sc.EvidenceVoid && sc.unreturned(f) {
			voided++
			continue
		}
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
	// A void pass that withheld NOTHING has nothing to warn about, and this message asks an operator to act:
	// an address-only kind is void on every pass (its fields are never echoed) yet every one is looked at.
	if sc.EvidenceVoid && voided > 0 {
		log.Info("The observed response returned none of the spec fields this kind compares, so a spec edit cannot be "+
			"judged this pass; this is an unreadable instrument, NOT evidence that the resource is fine -- check "+
			"responseTransform and the response fieldMapping",
			"kind", mg.GetKind(), "name", mg.GetName(), "candidateFields", sc.Candidates, "withheld", voided)
	}
	if enc := encodeSpecDigests(adopted); enc != mg.GetAnnotations()[annotationAppliedSpecDigest] {
		if err := h.patchAnnotations(ctx, mg, map[string]interface{}{annotationAppliedSpecDigest: enc}); err != nil {
			log.Error(err, "Recording the covered spec change")
		}
	}
	if len(dropped) == 0 {
		return nil
	}
	msg := specChangeMessage(dropped, mg.GetGeneration(), sc.NoUpdate, sc.FullSpec)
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

// compareEvidence is what the comparison could actually look at in this pass (#1064).
type compareEvidence struct {
	// Observed is the response body the comparer walked (after normalization). The comparer SKIPS a spec key the
	// body does not return, so a key absent here was not compared.
	Observed map[string]interface{}
	// Spec is the CR's spec, to tell a key the vendor omitted because it is EMPTY from one it dropped.
	Spec map[string]interface{}
	// Address says whether the observe request is built from this top-level field (a path parameter of the
	// observe verb). Such a field cannot drift undetectably: a drifted value addresses another object, or none.
	Address func(string) bool
}

// compareCoveredField builds, for the kind's scope, "did the drift comparison look at this top-level field"
// (covered) and "would the scope have compared it, but could not" (unreturned).
//
//	covered(f) = candidate(f) AND (returned(f) OR required(f) OR address(f) OR empty(f))
//
// The comparer skips a spec key the observed object does not return, with requirePresentFields as the one
// opt-in exception (#886), so a scope's candidate set alone overstates what was compared on EVERY scope (#1064).
// This changes what covered CLAIMS, not what the comparer does.
func compareCoveredField(res *getter.Resource, carried func(string) bool, ev compareEvidence) (covered, unreturned func(string) bool, candidates int, void bool) {
	var candidate func(string) bool
	switch res.CompareScope {
	case compareScopeIdentifiersAndStatus:
		set := map[string]bool{}
		for _, p := range res.Identifiers {
			set[topLevelSpecField(p)] = true
		}
		for _, p := range res.AdditionalStatusFields {
			set[topLevelSpecField(p)] = true
		}
		candidate = func(f string) bool { return set[f] }
	case compareScopeUpdatable:
		// The comparison is projected onto the update body's paths, which is what carried computes.
		candidate = carried
	default:
		candidate = func(string) bool { return true }
	}
	required := map[string]bool{}
	for _, p := range res.RequirePresentFields {
		required[topLevelSpecField(p)] = true
	}
	looked := func(f string) bool {
		if _, ok := ev.Observed[f]; ok {
			return true
		}
		if required[f] {
			return true // absence is drift by construction, so the comparer does look
		}
		if ev.Address != nil && ev.Address(f) {
			return true
		}
		// A key the vendor omits because it is EMPTY agrees with a declared empty value; a field removed from
		// the spec is the same state. Same predicate as the comparer's.
		if v, ok := ev.Spec[f]; !ok || comparison.DeclaredValueIsEmpty(v) {
			return true
		}
		return false
	}
	covered = func(f string) bool { return candidate(f) && looked(f) }
	unreturned = func(f string) bool { return candidate(f) && !looked(f) }
	// THE EVIDENCE GUARD. Of the spec's fields the scope would compare, did the response return any?
	// This asks about the RESPONSE, so it consults ev.Observed and nothing else: looked(f) also admits address,
	// required and empty, which are properties of the FIELD and hold on a wholly broken response, so using
	// looked here would make VOID unreachable for any kind with one required or declared-empty candidate.
	// An address-only kind (every candidate a path parameter of its get) is therefore VOID, honestly; what it
	// withholds is nothing, and assessSpecChange gates its log on that.
	returnedAny := false
	for f := range ev.Spec {
		if !candidate(f) {
			continue
		}
		candidates++
		if _, ok := ev.Observed[f]; ok {
			returnedAny = true
		}
	}
	return covered, unreturned, candidates, candidates > 0 && !returnedAny
}

// requestAddressFields returns the top-level spec fields the observe request is built from: the observe verb's
// path parameters (a spec field of the same name fills them, builder.processFields) and every inPath mapping's
// inCustomResource. Query, header and cookie parameters are deliberately NOT included: they select a
// representation or carry a credential, not the object, so a drifted one does not address another object.
//
// UNKNOWN READS AS "EVERYTHING IS AN ADDRESS", so a document that cannot be introspected silences the new
// report rather than inventing one -- the same failure direction as updateCarriedField.
func (h *handler) requestAddressFields(ctx context.Context, cs *clientSet, res *getter.Resource, observeAction string) func(string) bool {
	all := func(string) bool { return true }
	for i := range res.VerbsDescription {
		v := &res.VerbsDescription[i]
		if !strings.EqualFold(v.Action, observeAction) {
			continue
		}
		cli, err := cs.For(ctx, observeAction)
		if err != nil {
			return all
		}
		params, _, _, _, err := cli.RequestedParams(v.Method, v.Path)
		if err != nil {
			return all
		}
		set := map[string]bool{}
		for name := range params {
			set[name] = true
		}
		for _, m := range v.RequestFieldMapping {
			if m.InPath != "" {
				if f := topLevelSpecField(m.InCustomResource); f != "" {
					set[f] = true
				}
			}
		}
		for _, m := range v.FieldMapping {
			if m.InPath != "" {
				if f := topLevelSpecField(m.InCustomResource); f != "" {
					set[f] = true
				}
			}
		}
		return func(f string) bool { return set[f] }
	}
	return func(string) bool { return false }
}

// specChangeScopeFor assembles the scope for one observe. comparisonRan is false when this pass never reached
// the drift comparison, in which case nothing counts as covered.
//
// A kind whose runtime declared verb set omits update withholds Update whatever the RestDefinition's
// verbsDescription says, so nothing is carried there.
func (h *handler) specChangeScopeFor(ctx context.Context, cs *clientSet, res *getter.Resource, comparisonRan bool, mg *unstructured.Unstructured, observed map[string]interface{}, observeAction string) specChangeScope {
	noUpdate := h.updateNotDeclared() || !declaresUpdate(res)
	sc := specChangeScope{NoUpdate: noUpdate}
	carried := func(string) bool { return false }
	if !noUpdate {
		carried = h.updateCarriedField(ctx, cs, res)
		sc.Carried = carried
	}
	if comparisonRan {
		spec, _, _ := unstructured.NestedMap(mg.Object, "spec")
		sc.Covered, sc.Unreturned, sc.Candidates, sc.EvidenceVoid = compareCoveredField(res, carried, compareEvidence{
			Observed: observed,
			Spec:     spec,
			Address:  h.requestAddressFields(ctx, cs, res, observeAction),
		})
		sc.FullSpec = res.CompareScope != compareScopeIdentifiersAndStatus && res.CompareScope != compareScopeUpdatable
	}
	return sc
}

// updateCarriesNoEditedField reports whether the update that is about to run cannot carry ANY spec edit
// since the last applied digest, so the write would send a body with nothing of the edit in it (issue 1224).
//
// WHY THE PREDICATE IS "NOT CARRIED" AND NOT "OUTSIDE compareScope". The runtime dispatches a spec edit
// straight to Update, with no Observe in between, so the comparison's verdict is not available here, and
// asking Observe to run first would STOP the write of every field the vendor does not echo (a write-only
// password, a masked token): the comparison skips a key absent from the response, so such an edit reads
// "up to date" and nothing would ever send it. What an update can send is exactly what updateCarriedField
// says, so a field it does not carry cannot be applied by this write whatever the comparison thinks of it.
// A carried field, covered or not, keeps its write.
//
// ONLY WHEN THE EDIT IS THE WHOLE REASON TO WRITE. Each of these means another reason may exist, so the
// answer is false and the write proceeds exactly as before:
//   - no recorded digest, or no changed field: nothing says this is an edit.
//   - the drift signature annotation is present: an Observe found drift and queued this update, and a drift
//     in a carried field is not visible in the digests. Suppressing it would repeat forever.
//   - a resolver source is in scope: a rotation is not a spec change either (#598).
//
// NOTHING IS ADOPTED. The caller returns before recordAppliedSpec, so the digest keeps the value it had and
// the edit stays visible: the Observe the runtime schedules after any update (or the next resync) runs
// assessSpecChange and reports Ready=False/SpecChangeOutsideCompareScope for a field no comparison covers,
// or adopts it when the comparison does cover it -- the same verdicts the write used to be followed by.
func (h *handler) updateCarriesNoEditedField(ctx context.Context, cs *clientSet, res *getter.Resource, mg *unstructured.Unstructured) bool {
	if !declaresUpdate(res) || res.UpdateApiRef != nil {
		return false
	}
	if mg.GetAnnotations()[annotationDriftSignature] != "" {
		return false
	}
	rec, ok := recordedSpecDigests(mg)
	if !ok {
		return false
	}
	changed := changedSpecFields(rec, specFieldDigests(mg))
	if len(changed) == 0 {
		return false
	}
	if _, inScope, err := h.resolverDigestNow(ctx, res, mg); err != nil || inScope {
		return false
	}
	carried := h.updateCarriedField(ctx, cs, res)
	for _, f := range changed {
		if carried(f) {
			return false
		}
	}
	return true
}
