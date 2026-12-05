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

type reasonsFile struct {
	Writer  string       `json:"writer"`
	Census  censusRecord `json:"_census"`
	Reasons []reasonRow  `json:"reasons"`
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
	Reason  string `json:"reason"`
	Type    string `json:"type"`
	Status  string `json:"status"`
	Verdict string `json:"verdict"`
	// Terminal means no retry, reconcile or passage of time clears the condition: it takes a human or a
	// change to the definition, the host policy or the API (see condition.go, ReasonCreateFailed and
	// ReasonAuthorizationDenied). It does NOT mean "the controller stops requeueing".
	//
	// "A retry succeeds after someone fixes the cause" does NOT make a reason non-terminal: the person
	// fixing it is what cleared it, not the controller. AuthorizationDenied is the worked example:
	// "the refusal is a decision about this credential rather than a limit that clears", so rotating the
	// secret is a human act and the reason is terminal. CreateFailed is the same: only an operator edit
	// to the allowlist or document clears it. CorrelationTokenMissing is the real near-miss: failed, but
	// NOT terminal, because the controller can resolve it on its own.
	//
	// A consumer's Helm wait keys on this, so a wrong value either hangs a doomed install or fails a
	// recoverable one.
	Terminal bool   `json:"terminal"`
	Writer   string `json:"writer"`
}

func (r reasonRow) key() string { return r.Type + "/" + r.Reason }

type produced struct {
	reason, typ, status, writer string
}

func (p produced) key() string { return p.typ + "/" + p.reason }

func mk(c metav1.Condition, writer string) produced {
	return produced{reason: c.Reason, typ: c.Type, status: string(c.Status), writer: writer}
}

// rdcConstructors CALLS every exported constructor in this package.
func rdcConstructors() map[string][]metav1.Condition {
	return map[string][]metav1.Condition{
		"Pending":                        {Pending()},
		"PendingReferent":                {PendingReferent("x")},
		"Updating":                       {Updating()},
		"CreateRefusedPersistently":      {CreateRefusedPersistently(time.Minute, 400, "x")},
		"DriftNotConverging":             {DriftNotConverging("f", "x")},
		"SpecChangeNoUpdateVerb":         {SpecChangeNoUpdateVerb("x")},
		"SpecChangeOutsideCompareScope":  {SpecChangeOutsideCompareScope("x")},
		"CreateUnreachable":              {CreateUnreachable("x")},
		"CreateFailed":                   {CreateFailed("x")},
		"UpdateFailed":                   {UpdateFailed("x")},
		"AuthorizationDenied":            {AuthorizationDenied("create")},
		"Observed":                       {Observed()},
		"NotObserved":                    {NotObserved("x")},
		"ResolverDigestRecorded":         {ResolverDigestRecorded()},
		"ResolverDigestFieldAbsent":      {ResolverDigestFieldAbsent()},
		"NoCreateVerbDeclaredConditions": append(NoCreateVerbDeclaredConditions(true), NoCreateVerbDeclaredConditions(false)...),
		"NoIdentifierRecorded":           {NoIdentifierRecorded("x")},
		"AssumedUpToDate":                {AssumedUpToDate("x")},
		"UpdateBodyComplete":             {UpdateBodyComplete(3)},
		"UpdateBodyPruned":               {UpdateBodyPruned([]string{"a.b"}, nil, 3)},
		"UpdateBodyPruneDisabled":        {UpdateBodyPruneDisabled()},
		"UpdateBodyNothingInspected":     {UpdateBodyNothingInspected()},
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
	}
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
	want := map[string]produced{}
	add := func(p produced) {
		if old, ok := want[p.key()]; ok {
			if old != p {
				t.Fatalf("%s is produced with two different shapes: %+v and %+v", p.key(), old, p)
			}
			return
		}
		want[p.key()] = p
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
			add(mk(c, "RDC"))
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
		add(mk(base, "RDC"))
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
	add(mk(synced, "RDC"))
	// createEndpointRefusedResult reports a host-policy refusal on BOTH Ready and Synced (issue 1107),
	// so CreateFailed reaches a consumer as a Synced reason as well.
	syncedRefused := CreateFailed("refused")
	syncedRefused.Type = rt.TypeSynced
	add(mk(syncedRefused, "RDC"))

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

	// ---- Denominator: files that COULD declare a reason, counted by the go tool (a different
	// instrument from the walk above), versus files the arms actually parsed.
	eligible := eligibleFiles(t, filepath.Join("..", "..", ".."), "./...") + eligibleFiles(t, rtDir, "./pkg/...")
	searched := len(files) + len(rtFiles)
	if eligible != searched {
		t.Errorf("CENSUS INCOMPLETE: %d files could declare a reason (go list), the arms searched %d", eligible, searched)
	}
	if rf.Census.FilesEligible != eligible || rf.Census.FilesSearched != searched {
		t.Errorf("the table's _census says eligible=%d searched=%d, the code says eligible=%d searched=%d -- a file was added or removed; update _census (and check its reasons)",
			rf.Census.FilesEligible, rf.Census.FilesSearched, eligible, searched)
	}
	if strings.Join(rf.Census.Patterns, "\n") != strings.Join(censusPatterns, "\n") {
		t.Errorf("the table's _census.patterns differ from censusPatterns in the test")
	}
	have := map[string]reasonRow{}
	for _, r := range rows {
		if _, dup := have[r.key()]; dup {
			t.Errorf("duplicate row %s", r.key())
		}
		have[r.key()] = r
	}
	for k, p := range want {
		r, ok := have[k]
		if !ok {
			t.Errorf("the code writes %s (status %s, writer %s) and the table has no row for it", k, p.status, p.writer)
			continue
		}
		if r.Status != p.status {
			t.Errorf("%s: table status %q, code writes %q", k, r.Status, p.status)
		}
		if r.Writer != p.writer {
			t.Errorf("%s: table writer %q, code says %q", k, r.Writer, p.writer)
		}
	}
	for k := range have {
		if _, ok := want[k]; !ok {
			t.Errorf("the table has a row %s that no code writes", k)
		}
	}
	for _, r := range rows {
		switch r.Verdict {
		case "healthy", "converging", "failed":
			if r.Type != "Ready" {
				t.Errorf("%s: only a Ready row can carry verdict %q; every other type is unevaluated", r.key(), r.Verdict)
			}
		case "unevaluated":
			// Unknown is the one status that carries no verdict: the controller has no information
			// about readiness, so asserting progress would be wrong. True and False always drive one.
			if r.Type == "Ready" && r.Status != "Unknown" {
				t.Errorf("%s: a Ready row with status %s cannot be unevaluated; only Unknown may be", r.key(), r.Status)
			}
		default:
			t.Errorf("%s: verdict %q is not one of healthy|converging|failed|unevaluated", r.key(), r.Verdict)
		}
	}
	// Verdicts decided by the maintainer, pinned so a drive-by edit fails.
	pinned := map[string]struct {
		v string
		t bool
	}{
		"Ready/DriftNotConverging":   {"failed", true},
		"Ready/CreateFailed":         {"failed", true},
		"Ready/UpdateFailed":         {"failed", true},
		"Synced/CreateFailed":        {"unevaluated", true},
		"Ready/AuthorizationDenied":  {"failed", true},
		"Synced/AuthorizationDenied": {"unevaluated", true},
		"Ready/UpdateNotDeclared":    {"healthy", false}, // status=True: nothing to clear, so
		// terminal is a category error here. Mirrored from unstructured-runtime, whose constructor
		// returns Status: metav1.ConditionTrue (condition.go, UpdateNotDeclared). The runtime owns
		// this row; this copy is a mirror and the runtime table wins if they ever disagree.
		"Ready/SpecChangeNoUpdateVerb":        {"failed", false},
		"Ready/SpecChangeOutsideCompareScope": {"failed", false},
		"Ready/CreateNotDeclared":             {"failed", true},
		"Ready/NoCreateVerbDeclared":          {"failed", true},
		"Ready/ResourceNotUpToDate":           {"converging", false},
		"Ready/DispatchedButNotObserved":      {"failed", true},
		"Ready/CorrelationTokenMissing":       {"failed", false},
		"Ready/Pending":                       {"converging", false},
		// Settled across repos: the consumer's own table carries the same pair, decided by its owner.
		"Ready/ObserveFailed":                           {"unevaluated", false},
		"Ready/ReconcilePaused":                         {"healthy", false},
		"Observed/NoResponseBody":                       {"unevaluated", false},
		"Observed/ResponseObtained":                     {"unevaluated", false},
		"UpdateBodyComplete/UpdateBodyComplete":         {"unevaluated", false},
		"UpdateBodyComplete/UpdateBodyPathsPruned":      {"unevaluated", false},
		"UpdateBodyComplete/UpdateBodyPruneDisabled":    {"unevaluated", false},
		"UpdateBodyComplete/UpdateBodyNothingInspected": {"unevaluated", false},
		"ResolverDigestRecorded/DigestRecorded":         {"unevaluated", false},
		"ResolverDigestRecorded/DigestFieldAbsent":      {"unevaluated", false},
	}
	for k, p := range pinned {
		if r, ok := have[k]; !ok || r.Verdict != p.v || r.Terminal != p.t {
			t.Errorf("%s: pinned verdict %s/terminal=%v, table has %+v", k, p.v, p.t, r)
		}
	}
	// Names that are NOT condition reasons must stay out.
	for _, k := range []string{"Ready/PendingReferent", "Ready/PartialFieldMergeUnavailable", "Ready/ZeroEvidence"} {
		if _, ok := have[k]; ok {
			t.Errorf("%s is not written as a condition by this controller and must not be a row", k)
		}
	}
	if len(rows) < 30 {
		t.Fatalf("only %d rows: the census or the table is empty", len(rows))
	}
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

func sortedKeys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
