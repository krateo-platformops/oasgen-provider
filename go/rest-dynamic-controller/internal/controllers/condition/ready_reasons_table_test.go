//go:build unit || integration

package condition

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	rt "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// This file owns docs/ready-reasons.json. It ENUMERATES every condition reason the controller and its
// runtime can write FROM THE CODE and fails when the table disagrees, so the table is never a
// hand-kept list. See docs/ready-reasons.md.
//
// HOW THE CENSUS WORKS, because each arm is an instrument and an empty arm reads as a clean result:
//
//   - RDC constructors: every exported func of this package returning metav1.Condition or
//     []metav1.Condition must be in rdcConstructors, which CALLS it. Type, Status and Reason are read off
//     the returned value, so delegation (permanentVerbFailure) and non-distinct constructors
//     (PendingReferent == Pending) resolve themselves. Rows are keyed by (type, reason), so two
//     constructors returning the same triple are ONE row.
//   - RDC literals: an AST walk over internal/ for metav1.Condition literals carrying a Reason. Every
//     one must be in this package's condition.go and its resolved value must be a reason a constructor
//     produced. A condition built by hand elsewhere fails here.
//   - RDC direct assignments: an AST walk for `x.Reason = ...` (comparison.Reason excluded: not a
//     condition). The resolved set must EQUAL directAssigned, which names the base constructor each
//     is assigned onto. A new assignment fails until classified.
//   - RDC Type rewrites: `x.Type = ...` must occur exactly once (the Synced copy of AuthorizationDenied).
//   - Runtime constructors: the same shape against unstructured-runtime's condition package, found with
//     `go list -m`. A runtime constructor no code references is not a row (ZeroEvidence today).
//   - Runtime literals: no metav1.Condition literal with a Reason outside that package.
//
// EVENT reasons (event.Reason constants such as reasonCreated, reasonPartialMergeUnavailable) are not
// conditions and appear in none of the arms: they are neither constructors, nor Condition literals,
// nor `.Reason =` assignments.

type censusRecord struct {
	FilesSearched int      `json:"files_searched"`
	FilesEligible int      `json:"files_eligible"`
	Patterns      []string `json:"patterns"`
}

// rdcWriter is the repo name of the constructing code: the value of the top-level writer and of every
// row this controller defines. Compared EXACTLY (no trimming, no case folding): "RDC" and
// "Rest-Dynamic-Controller" are both wrong.
const rdcWriter = "rest-dynamic-controller"

// inheritedFrom lists the Ready reasons this controller emits through unstructured-runtime. Their rows
// belong to the runtime's own file, so they are NAMES here, not rows.
type inheritedFrom struct {
	Repo string `json:"repo"`
	Tag  string `json:"tag"`
	// Reasons are Ready reason names; NonReadyReasons are Type/Reason keys of non-Ready rows. Two sets, so a
	// missing Ready row and a missing Synced row stay distinguishable.
	Reasons         []string `json:"reasons"`
	NonReadyReasons []string `json:"nonReadyReasons"`
}

type reasonsFile struct {
	Writer    string        `json:"writer"`
	Inherited inheritedFrom `json:"_inheritedFrom"`
	Census    censusRecord  `json:"_census"`
	Reasons   []reasonRow   `json:"reasons"`
	// NonReady holds every row whose type is not Ready. `reasons` is Ready-only by definition, so the
	// census below must see BOTH sections or a moved row would read as "the table lost a reason".
	NonReady []reasonRow `json:"_nonReadyRows"`
}

// censusPatterns names what each arm looks for; the JSON carries them so a consumer can see what a
// "complete" table was a census OF. The test pins them equal to this list.
var censusPatterns = []string{
	"rdc: exported funcs returning metav1.Condition or []metav1.Condition, called (type, status, reason read off the value)",
	"rdc: metav1.Condition composite literals with a Reason key (AST, must be in condition.go)",
	"rdc: assignments to a .Reason field (AST; comparison.Reason excluded)",
	"rdc: assignments to a .Type field (AST; exactly one)",
	"runtime: exported funcs returning metav1.Condition in pkg/tools/unstructured/condition, referenced from rdc or runtime pkg",
	"runtime: metav1.Condition literals with a Reason key outside the runtime condition package (must be none)",
}

type reasonRow struct {
	Reason string `json:"reason"`
	Type   string `json:"type"`
	Status string `json:"status"`
	// Verdict is read ONLY from _nonReadyRows, which is outside the v1 contract. A row in `reasons` has no
	// verdict key (a verdict is a reader's classification); the Ready verdicts are in docs/ready-reasons.md
	// and are read by readyVerdictsFromMarkdown. There is no terminal field either (same file).
	Verdict string `json:"verdict"`
	Writer  string `json:"writer"`
}

func (r reasonRow) key() string { return r.Type + "/" + r.Reason }

type produced struct {
	reason, typ, status, writer string
}

// key is the PAIR, Type/Reason. It is how a row is addressed in docs/ready-reasons.json, including
// `_inheritedFrom`, because that file is parsed downstream (plumbing vendors it) and its row
// addressing is not ours to change.
func (p produced) key() string { return p.typ + "/" + p.reason }

// triple is the REAL identity of an emitted condition: Type/Status/Reason. One reason can be emitted
// at two statuses, and then one pair addresses two distinct things.
//
// unstructured-runtime says so itself, on ReadyPausedPending (pkg/tools/unstructured/condition/condition.go):
// "The same reason string as ReadyPaused, distinguished by Status: the (type, status, reason) triple
// is the identity of a row in docs/ready-reasons.json" -- and its own shipped table carries both
// Ready/True/ReconcilePaused and Ready/Unknown/ReconcilePaused as separate rows.
//
// THE CENSUS KEYS ON THE TRIPLE, THE FILE ON THE PAIR, DELIBERATELY. Keying `want` on the pair made
// two statuses of one reason collide and abort the census; keying the FILE on the triple would change
// the row identity of an artifact other repos read. So the precision lives here, in Go, where no
// consumer pays for it, and the file keeps naming reasons. statusSplitReasons below records which
// pairs that distinction is load-bearing for.
func (p produced) triple() string { return p.typ + "/" + p.status + "/" + p.reason }

func mk(c metav1.Condition, writer string) produced {
	return produced{reason: c.Reason, typ: c.Type, status: string(c.Status), writer: writer}
}

// rdcConstructors CALLS every exported constructor in this package.
func rdcConstructors() map[string][]metav1.Condition {
	return map[string][]metav1.Condition{
		"Pending":                                {Pending()},
		"PendingReferent":                        {PendingReferent("x")},
		"Updating":                               {Updating()},
		"CreateRefusedPersistently":              {CreateRefusedPersistently(time.Minute, 400, "x")},
		"DriftNotConverging":                     {DriftNotConverging("f", "x")},
		"SpecChangeNoUpdateVerb":                 {SpecChangeNoUpdateVerb("x")},
		"SpecChangeOutsideCompareScope":          {SpecChangeOutsideCompareScope("x")},
		"CreateUnreachable":                      {CreateUnreachable("x")},
		"CreateFailed":                           {CreateFailed("x")},
		"UpdateFailed":                           {UpdateFailed("x")},
		"AuthorizationDenied":                    {AuthorizationDenied("create")},
		"PaginationNotWalkable":                  {PaginationNotWalkable("x")},
		"PaginationIncompleteAtMaxPages":         {PaginationIncompleteAtMaxPages("x")},
		"PaginationPageUnreadable":               {PaginationPageUnreadable("x")},
		"PaginationTotalContradicted":            {PaginationTotalContradicted("x")},
		"Observed":                               {Observed()},
		"NotObserved":                            {NotObserved("x")},
		"ResolverDigestRecorded":                 {ResolverDigestRecorded()},
		"ResolverDigestFieldAbsent":              {ResolverDigestFieldAbsent()},
		"ResolverDigestAdoptedWithoutComparison": {ResolverDigestAdoptedWithoutComparison()},
		"ResolverDigestKeyUnavailable":           {ResolverDigestKeyUnavailable("widgets-rd-controller-digest-key")},
		"NoCreateVerbDeclaredConditions":         append(NoCreateVerbDeclaredConditions(true), NoCreateVerbDeclaredConditions(false)...),
		"NoIdentifierRecorded":                   {NoIdentifierRecorded("x")},
		"AssumedUpToDate":                        {AssumedUpToDate("x")},
		"UpdateBodyComplete":                     {UpdateBodyComplete(3)},
		"UpdateBodyPruned":                       {UpdateBodyPruned([]string{"a.b"}, nil, 3)},
		"UpdateBodyPruneDisabled":                {UpdateBodyPruneDisabled()},
		"UpdateBodyNothingInspected":             {UpdateBodyNothingInspected()},
		"UpdateBodyFieldsUnsendable":             {UpdateBodyFieldsUnsendable([]string{"properties"}, 3)},
		"SpecFieldNotSendable":                   {SpecFieldNotSendable([]string{"properties"}, 3)},
	}
}

// rtConstructors CALLS every runtime constructor that yields one fixed reason.
func rtConstructors() map[string]metav1.Condition {
	return map[string]metav1.Condition{
		"Unavailable":                  rt.Unavailable(),
		"Creating":                     rt.Creating(),
		"ReadyPaused":                  rt.ReadyPaused(),
		"ObserveFailed":                rt.ObserveFailed("x"),
		"CreateOutcomeUnknown":         rt.CreateOutcomeUnknown("x"),
		"CreateOutcomeUnanswerable":    rt.CreateOutcomeUnanswerable("x"),
		"CreateOutcomeUnresolved":      rt.CreateOutcomeUnresolved("x"),
		"DeletionWaitsOnCreateOutcome": rt.DeletionWaitsOnCreateOutcome("x"),
		"Deleting":                     rt.Deleting(),
		"Available":                    rt.Available(),
		"ZeroEvidence":                 rt.ZeroEvidence(),
		"ReconcileSuccess":             rt.ReconcileSuccess(),
		"ReconcileError":               rt.ReconcileError(fmt.Errorf("x")),
		"ManagementPolicyInvalid":      rt.ManagementPolicyInvalid("x"),
		"DeletionPolicyInvalid":        rt.DeletionPolicyInvalid("x"),
		"CreateNotDeclared":            rt.CreateNotDeclared("x"),
		"UpdateNotDeclared":            rt.UpdateNotDeclared("x"),
		"ReconcileDeferred":            rt.ReconcileDeferred("k", time.Time{}),
		"ReconcilePaused":              rt.ReconcilePaused(),
		// Added in the v1.43.1 -> v1.50.1 bump (all four appeared after v1.44.0 and by v1.47.1).
		// ReadyPausedPending is the Unknown half of Ready/ReconcilePaused: a paused object whose spec
		// changed behind the pause has nothing that judged the new spec, so Ready is Unknown rather
		// than a True about a spec the object no longer has. ReadyNotObserved/SyncedNotObserved are
		// the retraction of a Ready the runtime wrote itself once its cause is gone.
		"ReadyPausedPending": rt.ReadyPausedPending(3),
		"CreateWithheld":     rt.CreateWithheld("x"),
		"ReadyNotObserved":   rt.ReadyNotObserved("x"),
		"SyncedNotObserved":  rt.SyncedNotObserved("x"),
	}
}

// statusSplitReasons are the Type/Reason pairs the code emits at MORE THAN ONE status, so the pair
// addresses several triples. The census asserts this set exactly, in both directions: a new split
// fails here rather than silently making `_inheritedFrom`'s name count disagree with the triple count,
// and a split that goes away fails too.
//
// Ready/ReconcilePaused is the only one today: True (paused, nothing pending) and Unknown (paused with
// a spec change pending). Both are the runtime's.
var statusSplitReasons = map[string][]string{
	"Ready/ReconcilePaused": {"True", "Unknown"},
}

// rtUnreferenced are runtime constructors that neither the runtime nor this controller references, so
// nothing in this process can write them. The census asserts the set exactly.
var rtUnreferenced = map[string]bool{"ZeroEvidence": true}

// rtNotRows are runtime helpers that take the reason or a whole condition as a parameter.
var rtNotRows = map[string]bool{"WithMessage": true, "FailWithReason": true}

// directAssigned: reason literal assigned onto a base constructor's condition after construction.
var directAssigned = map[string]string{
	"CorrelationTokenMissing":  "Unavailable",
	"DispatchedButNotObserved": "Unavailable",
	"ResourceNotUpToDate":      "Unavailable",
}

func TestReadyReasonsTableIsComplete(t *testing.T) {
	// want is keyed by the TRIPLE (see produced.triple): one reason emitted at two statuses is two
	// entries. Two constructors yielding the SAME triple are still one entry, and a triple produced
	// with two different writers is a real contradiction and still fatal.
	want := map[string]produced{}
	add := func(p produced) {
		if old, ok := want[p.triple()]; ok {
			if old != p {
				t.Fatalf("%s is produced with two different shapes: %+v and %+v", p.triple(), old, p)
			}
			return
		}
		want[p.triple()] = p
	}

	// ---- RDC constructors: coverage, then values.
	rdc := rdcConstructors()
	for _, n := range exportedCondFuncsAt(t, "condition.go") {
		if _, ok := rdc[n]; !ok {
			t.Errorf("condition.%s returns a condition and is not in rdcConstructors: add it, so its reason is in the table", n)
		}
	}
	for n, cs := range rdc {
		if len(cs) == 0 {
			t.Fatalf("constructor %s yielded no condition", n)
		}
		for _, c := range cs {
			add(mk(c, rdcWriter))
		}
	}
	rdcReasons := map[string]bool{}
	for _, p := range want {
		rdcReasons[p.reason] = true
	}

	// ---- RDC literals and assignments, by AST over internal/.
	files := parseTreeAbs(t, filepath.Join("..", "..", ".."))
	consts := stringConsts(files)
	foundLits := map[string]bool{}
	foundAssign := map[string]bool{}
	assignFile := map[string]string{}
	typeRewrites := 0
	for path, f := range files {
		base := filepath.Base(path)
		inComparison := strings.Contains(path, filepath.Join("tools", "comparison"))
		walkWithFunc(f, func(fn string, n ast.Node) {
			switch x := n.(type) {
			case *ast.CompositeLit:
				if !isCondLit(x) {
					return
				}
				for _, e := range x.Elts {
					kv, ok := e.(*ast.KeyValueExpr)
					if !ok || keyName(kv.Key) != "Reason" {
						continue
					}
					if base != "condition.go" {
						t.Errorf("%s (%s) builds a metav1.Condition literal outside condition.go; construct it there so the table sees it", path, fn)
					}
					v, ok := resolve(kv.Value, consts)
					if !ok {
						if fn != "permanentVerbFailure" {
							t.Errorf("%s (%s): a condition literal with a reason the census cannot resolve", path, fn)
						}
						continue
					}
					foundLits[v] = true
				}
			case *ast.AssignStmt:
				for _, l := range x.Lhs {
					sel, ok := l.(*ast.SelectorExpr)
					if !ok || inComparison {
						continue
					}
					switch sel.Sel.Name {
					case "Reason":
						v, ok := resolve(x.Rhs[0], consts)
						if !ok {
							t.Errorf("%s (%s): `.Reason =` with an unresolvable value", path, fn)
							continue
						}
						foundAssign[v] = true
						assignFile[v] = base
					case "Type":
						typeRewrites++
						// The two functions that report a refusal on BOTH Ready and Synced. A THIRD means a new reason
						// reaches consumers as a Synced reason, so it needs a row in docs/ready-reasons.json --
						// which the want/have comparison below will then demand.
						if fn != "createAuthorizationDeniedResult" && fn != "createEndpointRefusedResult" {
							t.Errorf("%s (%s): a condition Type rewritten outside the two refusal-result helpers", path, fn)
						}
					}
				}
			}
		})
	}
	// Positive controls: arms that found nothing are the instrument, not a clean result. Each is pinned
	// to a declaration known to exist, so a broken arm is VOID rather than empty.
	for _, f := range []struct{ file, name, val string }{
		{"drift.go", "reasonResourceNotUpToDate", "ResourceNotUpToDate"},
		{"partial_read.go", "reasonPartialMergeUnavailable", "PartialFieldMergeUnavailable"},
	} {
		if consts[f.name] != f.val {
			t.Fatalf("VOID: const arm did not find %s = %q (known at %s)", f.name, f.val, f.file)
		}
	}
	for r, file := range map[string]string{"CorrelationTokenMissing": "dispatch.go", "DispatchedButNotObserved": "dispatch.go"} {
		if assignFile[r] != file {
			t.Fatalf("VOID: assignment arm did not find %q in %s (found in %q)", r, file, assignFile[r])
		}
	}
	if len(foundLits) < 10 || !foundLits["Pending"] || !foundLits["NoCreateVerbDeclared"] {
		t.Fatalf("literal arm found %d reasons and missed a known one: %v", len(foundLits), sortedKeys(foundLits))
	}
	for r := range foundLits {
		if !rdcReasons[r] {
			t.Errorf("a condition literal carries reason %q that no constructor in rdcConstructors produces", r)
		}
	}
	if len(foundAssign) == 0 || !foundAssign["CorrelationTokenMissing"] {
		t.Fatalf("assignment arm found %v and missed CorrelationTokenMissing (dispatch.go)", sortedKeys(foundAssign))
	}
	for r := range foundAssign {
		if _, ok := directAssigned[r]; !ok {
			t.Errorf("`.Reason = %q` is a new direct assignment: classify it in directAssigned (and add its row)", r)
		}
	}
	for r, b := range directAssigned {
		if !foundAssign[r] {
			t.Errorf("directAssigned lists %q but no `.Reason =` assigns it any more", r)
		}
		base := rtConstructors()[b]
		base.Reason = r
		add(mk(base, rdcWriter))
	}
	// TWO rewrites, and the count is deliberately exact so that a THIRD forces whoever adds it to
	// register its Synced row below. Bumping this number without adding the row would satisfy the
	// guard and leave the table incomplete, which is the failure this guard exists to prevent.
	if typeRewrites != 2 {
		t.Errorf("found %d `.Type =` rewrites, want exactly 2 (the Synced copies of AuthorizationDenied "+
			"and CreateFailed); if you added one, add its Synced row below too", typeRewrites)
	}
	synced := AuthorizationDenied("create")
	synced.Type = rt.TypeSynced
	add(mk(synced, rdcWriter))
	// createEndpointRefusedResult reports a host-policy refusal on BOTH Ready and Synced (issue 1107),
	// so CreateFailed reaches a consumer as a Synced reason as well.
	syncedRefused := CreateFailed("refused")
	syncedRefused.Type = rt.TypeSynced
	add(mk(syncedRefused, rdcWriter))

	// ---- Runtime.
	rtDir := moduleDir(t, "github.com/krateo-platformops/unstructured-runtime")
	rtCondFile := filepath.Join(rtDir, "pkg", "tools", "unstructured", "condition", "condition.go")
	rtFuncs := exportedCondFuncsAt(t, rtCondFile)
	rtFiles := parseTreeAbs(t, filepath.Join(rtDir, "pkg"))
	referenced := referencedConditionFuncs(files, rtFiles)
	rtc := rtConstructors()
	for _, n := range rtFuncs {
		if rtNotRows[n] {
			continue
		}
		c, ok := rtc[n]
		if !ok {
			t.Errorf("runtime condition.%s returns a condition and is not in rtConstructors", n)
			continue
		}
		if referenced[n] == rtUnreferenced[n] {
			t.Errorf("runtime condition.%s: referenced=%v but rtUnreferenced=%v -- the table's row set would be wrong", n, referenced[n], rtUnreferenced[n])
		}
		if !rtUnreferenced[n] {
			add(mk(c, "runtime"))
		}
	}
	if referenced["FailWithReason"] {
		t.Errorf("FailWithReason is now called: its caller-supplied reason needs a row, and the census cannot resolve it")
	}
	if len(referenced) < 10 {
		t.Fatalf("runtime reference arm found only %v", sortedKeys(referenced))
	}
	// Runtime: nothing builds a Condition with a Reason outside its condition package.
	for path, f := range rtFiles {
		if path == rtCondFile {
			continue
		}
		walkWithFunc(f, func(fn string, n ast.Node) {
			if cl, ok := n.(*ast.CompositeLit); ok && isCondLit(cl) {
				for _, e := range cl.Elts {
					kv, ok := e.(*ast.KeyValueExpr)
					if !ok || keyName(kv.Key) != "Reason" {
						continue
					}
					// A decoder copying the stored value through a variable (unstructured.GetConditions)
					// writes nothing new; a string literal or a Reason* constant does.
					switch v := kv.Value.(type) {
					case *ast.BasicLit:
						t.Errorf("runtime %s (%s) builds a Condition with a literal Reason outside its condition package", path, fn)
					case *ast.Ident:
						if strings.HasPrefix(v.Name, "Reason") {
							t.Errorf("runtime %s (%s) builds a Condition with %s outside its condition package", path, fn, v.Name)
						}
					case *ast.SelectorExpr:
						t.Errorf("runtime %s (%s) builds a Condition with a package constant outside its condition package", path, fn)
					}
				}
			}
		})
	}

	// ---- Compare with the table.
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "ready-reasons.json"))
	if err != nil {
		t.Fatalf("reading the table: %v", err)
	}
	var rf reasonsFile
	if err := json.Unmarshal(raw, &rf); err != nil {
		t.Fatalf("parsing the table: %v", err)
	}
	rows := append(append([]reasonRow{}, rf.Reasons...), rf.NonReady...)
	inherited := map[string]bool{}
	for _, n := range rf.Inherited.Reasons {
		if inherited["Ready/"+n] {
			t.Errorf("_inheritedFrom names %s twice", n)
		}
		inherited["Ready/"+n] = true
	}
	// The runtime's non-Ready rows are a SEPARATE set, keyed Type/Reason, so a missing Ready row and a
	// missing Synced row stay distinguishable and a name cannot be filed in the wrong set.
	inheritedNR := map[string]bool{}
	for _, k := range rf.Inherited.NonReadyReasons {
		if inheritedNR[k] {
			t.Errorf("_inheritedFrom.nonReadyReasons names %s twice", k)
		}
		inheritedNR[k] = true
	}

	// ---- Denominator: files that COULD declare a reason, counted by the go tool (a different
	// instrument from the walk above), versus files the arms actually parsed.
	eligible := eligibleFiles(t, filepath.Join("..", "..", ".."), "./...") + eligibleFiles(t, rtDir, "./pkg/...")
	searched := len(files) + len(rtFiles)
	if eligible != searched {
		t.Errorf("CENSUS INCOMPLETE: %d files could declare a reason (go list), the arms searched %d", eligible, searched)
	}
	// _census.files_* are RECORDED METADATA, not an assertion: how many files the walk visited is a property
	// of the walk, not of the table's completeness, and pinning it taxed every unrelated .go change with an
	// edit to a shipped file. They are logged so a reader sees the drift; completeness is the identity below.
	t.Logf("census: walked %d files (go list: %d eligible); table records searched=%d eligible=%d (informational)",
		searched, eligible, rf.Census.FilesSearched, rf.Census.FilesEligible)
	if strings.Join(rf.Census.Patterns, "\n") != strings.Join(censusPatterns, "\n") {
		t.Errorf("the table's _census.patterns differ from censusPatterns in the test")
	}

	// ---- Non-empty floor on the discovered set. A check that finds its own targets reports CLEAN when it
	// finds none, and a half-dead arm shrinks `want` silently.
	//
	// FLOOR BASIS, and note what `want` counts: TRIPLES, not rows. Measured at 53 (18 Ready + 13 non-Ready
	// here, 15 runtime Ready triples under 14 names + 7 runtime non-Ready). 30 is well under two thirds of
	// that, so the arms must still be broadly alive, yet adding or retiring a few reasons never touches it.
	// The floor is a minimum on the INSTRUMENT, not an expected count: the exact set is checked by identity
	// below, and the counts the FILE is held to are derived in wantByPair just above.
	const discoveredFloor = 30
	if len(want) < discoveredFloor {
		t.Fatalf("FLOOR: discovery found only %d emitted reasons, floor %d: the census arms are broken, so the identity below would be vacuous", len(want), discoveredFloor)
	}

	// ---- THE PAIR-KEYED VIEW of `want`. The file addresses rows by Type/Reason, so the identity below
	// and every count compare against this projection, never against the triple-keyed `want` directly:
	// `_inheritedFrom.reasons` holds 14 NAMES for 15 runtime Ready triples, and comparing a name list
	// with a triple count is how this fails for the wrong reason.
	wantByPair := map[string]produced{}
	pairStatuses := map[string][]string{}
	for _, p := range want {
		pairStatuses[p.key()] = append(pairStatuses[p.key()], p.status)
		if old, ok := wantByPair[p.key()]; ok {
			// Two statuses of one reason are expected (statusSplitReasons). Two WRITERS for one pair are
			// not: the row would be owed by two files at once, which the one-file-per-writer rule has no
			// way to express.
			if old.writer != p.writer {
				t.Fatalf("%s is produced by two writers (%s and %s): one pair cannot be owed by two files", p.key(), old.writer, p.writer)
			}
			continue
		}
		wantByPair[p.key()] = p
	}
	// The status split is asserted EXACTLY, in both directions, so a new one fails here (where the
	// cause is stated) instead of surfacing as a count mismatch against a list of names.
	for k, got := range pairStatuses {
		sort.Strings(got)
		pinned, isSplit := statusSplitReasons[k]
		if len(got) > 1 && !isSplit {
			t.Errorf("%s is emitted at %v: a NEW status split. Add it to statusSplitReasons; `_inheritedFrom` stays keyed by name, so the name count does not change", k, got)
		}
		if isSplit {
			sort.Strings(pinned)
			if strings.Join(got, ",") != strings.Join(pinned, ",") {
				t.Errorf("%s: statusSplitReasons says %v, the code emits %v", k, pinned, got)
			}
		}
	}
	for k := range statusSplitReasons {
		if len(pairStatuses[k]) < 2 {
			t.Errorf("statusSplitReasons lists %s, but the code emits it at %v: retire the entry", k, pairStatuses[k])
		}
	}

	// ---- Denominators derived from the CODE, never from the file. `reasons` must hold exactly the Ready
	// reasons this controller constructs (rdcWriter) and `_inheritedFrom` exactly the Ready reasons the
	// runtime constructs and this process emits. Both counts come from `want` (through wantByPair, which
	// is a projection of it), so removing a row from the file cannot shrink the denominator it is checked
	// against. They count PAIRS, because that is what the file lists.
	var wantRDCReady, wantRuntimeReady, wantRDCNonReady, wantRuntimeNonReady int
	for _, p := range wantByPair {
		switch {
		case p.typ == "Ready" && p.writer == rdcWriter:
			wantRDCReady++
		case p.typ == "Ready" && p.writer == "runtime":
			wantRuntimeReady++
		case p.typ != "Ready" && p.writer == rdcWriter:
			wantRDCNonReady++
		case p.typ != "Ready" && p.writer == "runtime":
			wantRuntimeNonReady++
		}
	}
	t.Logf("denominator from code: Ready %d here + %d runtime; non-Ready %d here + %d runtime", wantRDCReady, wantRuntimeReady, wantRDCNonReady, wantRuntimeNonReady)
	if wantRDCReady == 0 || wantRuntimeReady == 0 || wantRDCNonReady == 0 || wantRuntimeNonReady == 0 {
		t.Fatalf("VOID: the code arms found %d/%d Ready and %d/%d non-Ready (own/runtime)", wantRDCReady, wantRuntimeReady, wantRDCNonReady, wantRuntimeNonReady)
	}
	if len(rf.NonReady) != wantRDCNonReady {
		t.Errorf("`_nonReadyRows` has %d rows, the code constructs %d non-Ready reasons here", len(rf.NonReady), wantRDCNonReady)
	}
	if len(rf.Inherited.NonReadyReasons) != wantRuntimeNonReady {
		t.Errorf("_inheritedFrom.nonReadyReasons names %d rows, the runtime constructs and this process emits %d non-Ready reasons", len(rf.Inherited.NonReadyReasons), wantRuntimeNonReady)
	}
	for _, r := range rf.NonReady {
		if r.Writer != rdcWriter {
			t.Errorf("`_nonReadyRows` row %s has writer %q: another writer's row belongs in _inheritedFrom.nonReadyReasons", r.key(), r.Writer)
		}
	}
	if len(rf.Reasons) != wantRDCReady {
		t.Errorf("`reasons` has %d rows, the code constructs %d Ready reasons here", len(rf.Reasons), wantRDCReady)
	}
	if len(rf.Inherited.Reasons) != wantRuntimeReady {
		t.Errorf("_inheritedFrom names %d reasons, the runtime constructs and this process emits %d Ready reasons", len(rf.Inherited.Reasons), wantRuntimeReady)
	}
	for _, r := range rf.Reasons {
		if r.Writer != rdcWriter {
			t.Errorf("`reasons` row %s has writer %q: a row the runtime constructs belongs in the runtime's file (name it in _inheritedFrom)", r.key(), r.Writer)
		}
	}

	have := map[string]reasonRow{}
	for _, r := range rows {
		if _, dup := have[r.key()]; dup {
			t.Errorf("duplicate row %s", r.key())
		}
		if inherited[r.key()] || inheritedNR[r.key()] {
			t.Errorf("%s is both a row and named in _inheritedFrom: a registry would count it under two writers", r.key())
		}
		have[r.key()] = r
	}
	for k, p := range wantByPair {
		r, ok := have[k]
		if !ok {
			if p.writer == "runtime" && ((p.typ == "Ready" && inherited[k]) || (p.typ != "Ready" && inheritedNR[k])) {
				continue
			}
			t.Errorf("the code writes %s (status %s, writer %s) and the table has no row for it (and _inheritedFrom does not name it)", k, p.status, p.writer)
			continue
		}
		if r.Writer != p.writer {
			t.Errorf("%s: table writer %q, code says %q", k, r.Writer, p.writer)
		}
		// A row carries ONE status, so a pair emitted at several cannot be one: it belongs to the writer
		// whose own file can hold both triples. Checking this before the status comparison also keeps that
		// comparison deterministic -- wantByPair's representative for a split pair is whichever the map
		// yielded first.
		if len(pairStatuses[k]) > 1 {
			t.Errorf("%s is emitted at %v but the table holds it as a single row: a row cannot carry two statuses", k, pairStatuses[k])
			continue
		}
		if r.Status != p.status {
			t.Errorf("%s: table status %q, code writes %q", k, r.Status, p.status)
		}
	}
	for k := range have {
		if _, ok := wantByPair[k]; !ok {
			t.Errorf("the table has a row %s that no code writes", k)
		}
	}
	for k := range inherited {
		if p, ok := wantByPair[k]; !ok || p.writer != "runtime" || p.typ != "Ready" {
			t.Errorf("_inheritedFrom names %s, which is not a Ready reason the runtime constructs (%+v)", k, p)
		}
	}
	for k := range inheritedNR {
		if p, ok := wantByPair[k]; !ok || p.writer != "runtime" || p.typ == "Ready" {
			t.Errorf("_inheritedFrom.nonReadyReasons names %s, which is not a non-Ready row the runtime constructs (%+v)", k, p)
		}
	}

	// The identity held in BOTH directions above (code to table, table to code). Report its scope; N is
	// printed, never asserted.
	if !t.Failed() {
		t.Logf("identity holds over %d reasons (table side: %d rows, %d inherited Ready names, %d inherited non-Ready names)",
			len(want), len(have), len(inherited), len(inheritedNR))
	}

	// ---- Verdicts. A `reasons` row has none in the JSON (asserted by the schema test); they are in the
	// markdown. _nonReadyRows is outside the v1 contract and keeps its own, all unevaluated.
	for _, r := range rf.NonReady {
		if r.Verdict != "unevaluated" {
			t.Errorf("%s: a non-Ready row's verdict is %q, want unevaluated (a rollup reads Ready only)", r.key(), r.Verdict)
		}
	}
	verdicts := readyVerdictsFromMarkdown(t)
	if len(verdicts) != len(rf.Reasons) {
		t.Errorf("docs/ready-reasons.md tabulates %d verdicts, `reasons` has %d rows", len(verdicts), len(rf.Reasons))
	}
	for _, r := range rf.Reasons {
		v, ok := verdicts[r.key()]
		if !ok {
			t.Errorf("%s: no verdict in docs/ready-reasons.md", r.key())
			continue
		}
		switch v {
		case "healthy", "converging", "failed":
		case "unevaluated":
			// Unknown is the one status that carries no verdict: the controller has no information
			// about readiness, so asserting progress would be wrong. True and False always drive one.
			if r.Status != "Unknown" {
				t.Errorf("%s: a Ready row with status %s cannot be unevaluated; only Unknown may be", r.key(), r.Status)
			}
		}
	}
	for k := range verdicts {
		if _, ok := have[k]; !ok {
			t.Errorf("docs/ready-reasons.md tabulates a verdict for %s, which is not a row", k)
		}
	}
	// Verdicts decided by the maintainer, pinned so a drive-by edit fails. Rows owned by the runtime
	// (UpdateNotDeclared, CreateNotDeclared, ObserveFailed, ReconcilePaused) are in its file, not pinned here.
	pinned := map[string]string{
		"Ready/DriftNotConverging":             "failed",
		"Ready/CreateFailed":                   "failed",
		"Ready/UpdateFailed":                   "failed",
		"Ready/AuthorizationDenied":            "failed",
		"Ready/SpecChangeNoUpdateVerb":         "failed",
		"Ready/SpecChangeOutsideCompareScope":  "failed",
		"Ready/NoCreateVerbDeclared":           "failed",
		"Ready/ResourceNotUpToDate":            "converging",
		"Ready/DispatchedButNotObserved":       "failed",
		"Ready/CorrelationTokenMissing":        "failed",
		"Ready/PaginationNotWalkable":          "failed",
		"Ready/PaginationTotalContradicted":    "converging",
		"Ready/PaginationIncompleteAtMaxPages": "converging",
		"Ready/PaginationPageUnreadable":       "converging",
		"Ready/Pending":                        "converging",
	}
	for k, v := range pinned {
		if verdicts[k] != v {
			t.Errorf("%s: pinned verdict %q, docs/ready-reasons.md has %q", k, v, verdicts[k])
		}
	}
	pinnedNonReady := map[string]bool{
		"Synced/CreateFailed": true, "Synced/AuthorizationDenied": true, "Observed/NoResponseBody": true,
		"Observed/ResponseObtained": true, "UpdateBodyComplete/UpdateBodyComplete": true,
		"UpdateBodyComplete/UpdateBodyPathsPruned": true, "UpdateBodyComplete/UpdateBodyPruneDisabled": true,
		"UpdateBodyComplete/UpdateBodyNothingInspected": true, "ResolverDigestRecorded/DigestRecorded": true,
		"UpdateBodyComplete/UpdateBodyFieldsUnsendable": true,
		"RequestBodyAddressable/SpecFieldNotSendable":   true,
		"ResolverDigestRecorded/DigestFieldAbsent":      true,
	}
	for k := range pinnedNonReady {
		if r, ok := have[k]; !ok || r.Verdict != "unevaluated" {
			t.Errorf("%s: pinned verdict unevaluated, table has %+v", k, r)
		}
	}
	// Names that are NOT condition reasons must stay out.
	for _, k := range []string{"Ready/PendingReferent", "Ready/PartialFieldMergeUnavailable", "Ready/ZeroEvidence"} {
		if _, ok := have[k]; ok {
			t.Errorf("%s is not written as a condition by this controller and must not be a row", k)
		}
		if inherited[k] {
			t.Errorf("%s is not written as a condition and must not be in _inheritedFrom", k)
		}
	}
	if len(rows)+len(inherited)+len(inheritedNR) < 40 {
		t.Fatalf("only %d rows and %d+%d inherited names: the census or the table is empty", len(rows), len(inherited), len(inheritedNR))
	}
}

// readyVerdictsFromMarkdown parses the `| `Ready/Reason` | verdict |` table in docs/ready-reasons.md.
func readyVerdictsFromMarkdown(t *testing.T) map[string]string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "ready-reasons.md"))
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile("(?m)^\\| `(Ready/[A-Za-z]+)` \\| (healthy|converging|failed|unevaluated) \\|[ \\t]*$")
	out := map[string]string{}
	for _, m := range re.FindAllStringSubmatch(string(b), -1) {
		if _, dup := out[m[1]]; dup {
			t.Errorf("docs/ready-reasons.md tabulates a verdict for %s twice", m[1])
		}
		out[m[1]] = m[2]
	}
	if len(out) == 0 {
		t.Fatalf("VOID: parsed no verdict rows from docs/ready-reasons.md")
	}
	return out
}

// ---- AST helpers.

func parseTreeAbs(t *testing.T, dir string) map[string]*ast.File {
	t.Helper()
	out := map[string]*ast.File{}
	fset := token.NewFileSet()
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			// The go tool's own rule: testdata and dot/underscore directories are not packages.
			if n := info.Name(); p != dir && (n == "testdata" || strings.HasPrefix(n, ".") || strings.HasPrefix(n, "_")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			return err
		}
		out[p] = f
		return nil
	})
	if err != nil || len(out) == 0 {
		t.Fatalf("parsing %s: %v (%d files)", dir, err, len(out))
	}
	return out
}

func walkWithFunc(f *ast.File, visit func(fn string, n ast.Node)) {
	for _, d := range f.Decls {
		name := ""
		if fd, ok := d.(*ast.FuncDecl); ok {
			name = fd.Name.Name
		}
		ast.Inspect(d, func(n ast.Node) bool {
			if n != nil {
				visit(name, n)
			}
			return true
		})
	}
}

// isCondLit: a metav1.Condition literal, OR an element literal with the type elided (the []metav1.Condition
// { {...}, {...} } form NoCreateVerbDeclaredConditions uses), recognised by carrying Status and Reason.
func isCondLit(cl *ast.CompositeLit) bool {
	if sel, ok := cl.Type.(*ast.SelectorExpr); ok {
		return sel.Sel.Name == "Condition"
	}
	if cl.Type != nil {
		return false
	}
	keys := map[string]bool{}
	for _, e := range cl.Elts {
		if kv, ok := e.(*ast.KeyValueExpr); ok {
			keys[keyName(kv.Key)] = true
		}
	}
	return keys["Status"] && keys["Reason"]
}

func keyName(e ast.Expr) string {
	if id, ok := e.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

func stringConsts(files map[string]*ast.File) map[string]string {
	out := map[string]string{}
	for _, f := range files {
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, s := range gd.Specs {
				vs := s.(*ast.ValueSpec)
				for i, n := range vs.Names {
					if i < len(vs.Values) {
						if bl, ok := vs.Values[i].(*ast.BasicLit); ok && bl.Kind == token.STRING {
							if v, err := strconv.Unquote(bl.Value); err == nil {
								out[n.Name] = v
							}
						}
					}
				}
			}
		}
	}
	return out
}

func resolve(e ast.Expr, consts map[string]string) (string, bool) {
	switch x := e.(type) {
	case *ast.BasicLit:
		if x.Kind == token.STRING {
			v, err := strconv.Unquote(x.Value)
			return v, err == nil
		}
	case *ast.Ident:
		v, ok := consts[x.Name]
		return v, ok
	case *ast.SelectorExpr:
		v, ok := consts[x.Sel.Name]
		return v, ok
	}
	return "", false
}

func exportedCondFuncsAt(t *testing.T, path string) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatalf("parsing %s: %v", path, err)
	}
	var out []string
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Recv != nil || !fd.Name.IsExported() || fd.Type.Results == nil || len(fd.Type.Results.List) != 1 {
			continue
		}
		res := fd.Type.Results.List[0].Type
		if at, ok := res.(*ast.ArrayType); ok {
			res = at.Elt
		}
		if sel, ok := res.(*ast.SelectorExpr); ok && sel.Sel.Name == "Condition" {
			out = append(out, fd.Name.Name)
		}
	}
	if len(out) < 5 {
		t.Fatalf("found only %v in %s: the function arm is empty", out, path)
	}
	return out
}

// referencedConditionFuncs: names selected from an identifier called `condition` (the runtime's package
// everywhere it is imported) in this controller's internal/ and the runtime's own pkg/, excluding the
// runtime condition package itself. Value references count: createoutcome_escalation passes the
// constructor as a func value.
func referencedConditionFuncs(groups ...map[string]*ast.File) map[string]bool {
	out := map[string]bool{}
	for _, files := range groups {
		for p, f := range files {
			if strings.HasSuffix(p, filepath.Join("unstructured", "condition", "condition.go")) {
				continue
			}
			ast.Inspect(f, func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok {
					if id, ok := sel.X.(*ast.Ident); ok && id.Name == "condition" {
						out[sel.Sel.Name] = true
					}
				}
				return true
			})
		}
	}
	return out
}

// eligibleFiles counts non-test .go files of every package under pattern, including files excluded by
// build constraints, as the go tool sees them.
func eligibleFiles(t *testing.T, dir, pattern string) int {
	t.Helper()
	cmd := exec.Command("go", "list", "-f", "{{.GoFiles}} {{.IgnoredGoFiles}}", pattern)
	cmd.Dir = dir
	b, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list %s in %s: %v", pattern, dir, err)
	}
	n := 0
	for _, w := range strings.Fields(strings.NewReplacer("[", " ", "]", " ").Replace(string(b))) {
		if strings.HasSuffix(w, ".go") && !strings.HasSuffix(w, "_test.go") {
			n++
		}
	}
	if n == 0 {
		t.Fatalf("VOID: go list found no files under %s", pattern)
	}
	return n
}

func moduleDir(t *testing.T, mod string) string {
	t.Helper()
	b, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", mod).Output()
	if err != nil || strings.TrimSpace(string(b)) == "" {
		t.Fatalf("locating %s: %v", mod, err)
	}
	return strings.TrimSpace(string(b))
}

// runtimeModule is the module whose condition package this controller inherits reasons from.
const runtimeModule = "github.com/krateo-platformops/unstructured-runtime"

// moduleVersion is the version of mod AS RESOLVED FOR THIS BUILD, from the same instrument that
// locates its source (go list -m), so the two cannot disagree.
//
// WHY IT IS READ AND NOT TYPED. _inheritedFrom.tag used to be a literal in this file. It read v1.45.2
// against a go.mod pinned to v1.43.1, and nothing could object: the census reads the RESOLVED module,
// so the tag was free text that no check tied to the pin. It had already drifted far enough to be
// wrong -- CreateWithheld exists AND is referenced at v1.45.2, so a CreateWithheldByPolicy row was
// already owed at the tag the file claimed, and the table was stale before anyone bumped anything.
// Deriving it closes that gap: the tag now moves with the pin or the test fails.
func moduleVersion(t *testing.T, mod string) string {
	t.Helper()
	b, err := exec.Command("go", "list", "-m", "-f", "{{.Version}}", mod).Output()
	if err != nil || strings.TrimSpace(string(b)) == "" {
		t.Fatalf("resolving the version of %s: %v", mod, err)
	}
	return strings.TrimSpace(string(b))
}

func sortedKeys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
