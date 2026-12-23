package restResources

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"testing"

	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/audit/audittest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
)

const (
	auditScopeNameForTest = "rest-dynamic-controller/audit"
	auditTestPlural       = "cloudservers"
	auditTestNamespace    = "demo-system"
	auditTestSA           = "rdc-vcloud-aruba"
)

// auditSite is one emitAudit call, as the SOURCE has it.
//
// KEYED ON THE ENCLOSING FUNCTION AND AN ORDINAL WITHIN IT, not on a line number. The first version
// used line numbers and they went stale the moment emitAudit itself grew by a few lines: every site
// shifted, the table was wrong in ten places at once, and the failure said nothing about what had
// actually changed. A function plus an ordinal survives edits anywhere in the file and still fails on
// the thing that should fail -- a call MOVING between functions, or a new one appearing.
//
// It also reads better than the lines did: each verb has exactly the same three sites, which the line
// numbers hid completely.
type auditSite struct {
	file            string
	fn              string // enclosing function
	ordinal         int    // which emitAudit call within that function, in source order
	methodLiteral   bool   // argument 4 is the literal "" -> a delegated write, which has no method
	errIsNilLiteral bool   // argument 6 is the literal nil -> this site can only ever report success
	errIdent        string
}

func (s auditSite) key() string { return fmt.Sprintf("%s:%s#%d", s.file, s.fn, s.ordinal) }

// auditCallSiteShapes maps every emitAudit call site to the argument shape it passes.
//
// WHY THIS IS NOT JUST A LIST OF LINES. The first version of this table was a list, checked by an AST
// scan that every site appeared in it. observability pointed out what that does NOT establish: a site
// can be listed under the WRONG shape and the check still passes. The site then at restResources.go:1921
// was filed under "delegated write failed" alone, although it passed a variable error that could be nil
// and a method the caller could have known -- so it also emitted success records, and native ones, that
// nothing exercised. It turned out to be emitting records for writes that had never been sent at all.
//
// So the table now declares the two argument forms, and TestEveryEmitAuditCallSiteIsCovered reads them
// back out of the AST. A site whose method argument stops being "" moves from delegated to native and
// fails here until the table says so.
var auditCallSiteShapes = []struct {
	name       string
	sites      []auditSite
	method     string
	statusCode int
	callErr    error
	// allowIncomplete are the keys this shape cannot establish, each with the reason recorded next to
	// it. An exemption without its reason is the thing that rots.
	allowIncomplete []string
}{
	{
		// The three RESTAction paths, on failure. Each of these three sits INSIDE an `if err != nil`
		// block, so its error argument is never nil and the site is genuinely failure-only -- a claim
		// TestEveryEmitAuditCallSiteIsCovered verifies against the AST rather than taking on trust.
		name: "delegated write failed",
		sites: []auditSite{
			{file: "restResources.go", fn: "CreateWithResult", ordinal: 0, methodLiteral: true, errIdent: "err"},
			{file: "restResources.go", fn: "Update", ordinal: 0, methodLiteral: true, errIdent: "err"},
			{file: "restResources.go", fn: "Delete", ordinal: 0, methodLiteral: true, errIdent: "err"},
		},
		method:     "",
		statusCode: 0,
		callErr:    errors.New("resolving update RESTAction demo-system/ra-1: snowplow returned 422: {}"),
		// The write is sent by snowplow, possibly as several requests with different methods; this
		// controller does not know them, and snowplow records each one itself.
		allowIncomplete: []string{"krateo.audit.verb", "krateo.audit.preview"},
	},
	{
		name: "delegated write succeeded",
		sites: []auditSite{
			{file: "restResources.go", fn: "CreateWithResult", ordinal: 1, methodLiteral: true, errIsNilLiteral: true},
			{file: "restResources.go", fn: "Update", ordinal: 1, methodLiteral: true, errIsNilLiteral: true},
			{file: "restResources.go", fn: "Delete", ordinal: 1, methodLiteral: true, errIsNilLiteral: true},
		},
		method:          "",
		statusCode:      0,
		callErr:         nil,
		allowIncomplete: []string{"krateo.audit.verb", "krateo.audit.preview"},
	},
	{
		// Calls this controller issues itself, including the dispatch: a real method and a real status.
		// Each passes a variable error, so each must be exercised in BOTH outcomes -- that is the rule
		// the previous table broke.
		name: "native write succeeded",
		sites: []auditSite{
			{file: "restResources.go", fn: "CreateWithResult", ordinal: 2, errIdent: "err"},
			{file: "restResources.go", fn: "Update", ordinal: 2, errIdent: "err"},
			{file: "restResources.go", fn: "Delete", ordinal: 2, errIdent: "err"},
			{file: "dispatch.go", fn: "createDispatch", ordinal: 0, errIdent: "cerr"},
		},
		method:     "POST",
		statusCode: 201,
		callErr:    nil,
		// A KNOWN GAP, AGREED WITH OBSERVABILITY ON 2026-12-23, and not a defect to be revisited: the
		// preview flag must be read from the Namespace's label, the generated ClusterRole has no right to
		// read Namespaces, so the value is unknown, the record is marked krateo.audit.incomplete=preview,
		// and this test allows exactly that one gap. Never write false instead.
		//
		// A MARKED FIELD IS STILL INCOMPLETE TO CheckRecord -- marking is honesty about the gap, not a
		// permitted form, so AllowIncomplete is the only way to say "known and agreed" and the exemption
		// below is load-bearing rather than vestigial. Measured: removing it fails all four shapes with
		// `krateo.audit.preview: incomplete`. A cluster-wide right to read Namespaces purely to fill this
		// field would be more access than the field is worth, so the mark is the permanent answer and the
		// count of incomplete records should go on reflecting it.
		allowIncomplete: []string{"krateo.audit.preview"},
	},
	{
		name: "native write failed",
		sites: []auditSite{
			{file: "restResources.go", fn: "CreateWithResult", ordinal: 2, errIdent: "err"},
			{file: "restResources.go", fn: "Update", ordinal: 2, errIdent: "err"},
			{file: "restResources.go", fn: "Delete", ordinal: 2, errIdent: "err"},
			{file: "dispatch.go", fn: "createDispatch", ordinal: 0, errIdent: "cerr"},
		},
		method:          "PUT",
		statusCode:      409,
		callErr:         errors.New("409 Conflict"),
		allowIncomplete: []string{"krateo.audit.preview"},
	},
}

// newAuditTestHandler builds a handler whose emitter is constructed EXACTLY as the process builds it:
// through AuditEmitterOptions, not a copy of it. The environment is set first because ControllerActor
// reads it at construction.
func newAuditTestHandler(t *testing.T) (*handler, *audittest.Recorder) {
	t.Helper()
	t.Setenv(audit.EnvPodNamespace, auditTestNamespace)
	t.Setenv(audit.EnvPodServiceAccount, auditTestSA)

	rec := audittest.NewRecorder(t)
	return &handler{
		resourcePlural: auditTestPlural,
		auditEmitter:   audit.New(rec.Logger(auditScopeNameForTest), AuditEmitterOptions()...),
	}, rec
}

// TestEveryAuditRecordConformsToTheControllerSchema is the gate observability asked for. Every gap is
// logged with the sites it affects before the assertion, so one run names all of them.
func TestEveryAuditRecordConformsToTheControllerSchema(t *testing.T) {
	for _, shape := range auditCallSiteShapes {
		t.Run(shape.name, func(t *testing.T) {
			h, rec := newAuditTestHandler(t)

			h.emitAudit(context.Background(), auditTestCR(),
				"https://api.arubacloud.com/v1/servers/srv-1",
				shape.method, shape.statusCode, shape.callErr)

			got := rec.Only(t)

			for _, v := range audit.CheckRecord(audit.WriterController, got.EventName(), audittest.Attributes(got)) {
				t.Logf("GAP  shape=%q  key=%s  reason=%s", shape.name, v.Key, v.Reason)
			}

			audittest.AssertConformant(t, audit.WriterController, got,
				audittest.AllowIncomplete(shape.allowIncomplete...))
		})
	}
}

// TestAuditRecordNamesTheCause asserts cause_ref explicitly. audit.CheckRecord cannot do it: its
// cause_ref rules are conditional on a krateo.audit.cause_ref. prefix being present, so a record
// carrying NO cause at all is not flagged -- a record without a cause can be legitimate for another
// writer. For a controller it never is.
func TestAuditRecordNamesTheCause(t *testing.T) {
	h, rec := newAuditTestHandler(t)
	cr := auditTestCR()

	h.emitAudit(context.Background(), cr, "https://api.arubacloud.com/v1/servers/srv-1", "POST", 201, nil)
	attrs := attrMap(audittest.Attributes(rec.Only(t)))

	assert.Equal(t, string(cr.GetUID()), attrs["krateo.audit.cause_ref.uid"])
	assert.Equal(t, "7", attrs["krateo.audit.cause_ref.generation"])
	assert.Equal(t, auditTestPlural, attrs["krateo.audit.cause_ref.resource"])
	assert.Equal(t, cr.GetName(), attrs["krateo.audit.cause_ref.name"])
	assert.Equal(t, cr.GetNamespace(), attrs["krateo.audit.cause_ref.namespace"])

	// object_ref.resource is the other key the writer is required to set, and it takes the same plural.
	assert.Equal(t, auditTestPlural, attrs["krateo.audit.object_ref.resource"])
}

// TestAuditVerbIsTheLowercaseMethod pins the distinction between the verb and the HTTP method. The
// target is an external endpoint, so the verb is the method in lower case and never create/update.
func TestAuditVerbIsTheLowercaseMethod(t *testing.T) {
	for _, tc := range []struct{ method, wantVerb string }{
		{"POST", "post"},
		{"PUT", "put"},
		{"PATCH", "patch"},
		{"DELETE", "delete"},
		{"", ""}, // delegated: no verb, and the record is marked rather than claiming one
	} {
		t.Run("method="+tc.method, func(t *testing.T) {
			h, rec := newAuditTestHandler(t)
			h.emitAudit(context.Background(), auditTestCR(), "https://api.arubacloud.com/v1", tc.method, 200, nil)
			attrs := attrMap(audittest.Attributes(rec.Only(t)))

			assert.Equal(t, tc.wantVerb, attrs["krateo.audit.verb"],
				"the verb is the lowercase method, never create/update: those describe a Kubernetes write")
			if tc.method != "" {
				assert.Equal(t, tc.method, attrs["http.request.method"],
					"HTTPMethod fills http.request.method; the verb is a field of its own")
			}
		})
	}
}

// TestAuditActorIsTheServiceAccountAndIsNeverGuessed covers both halves of the actor decision: the
// principal when the downward API supplies it, and a MARKED record when it does not.
//
// The second half is the one worth having. An absent actor and a guessed one are indistinguishable in
// a dashboard, and only one of them is honest.
func TestAuditActorIsTheServiceAccountAndIsNeverGuessed(t *testing.T) {
	t.Run("named when the downward API supplies it", func(t *testing.T) {
		h, rec := newAuditTestHandler(t)
		h.emitAudit(context.Background(), auditTestCR(), "https://api.arubacloud.com/v1", "POST", 201, nil)
		attrs := attrMap(audittest.Attributes(rec.Only(t)))

		assert.Equal(t, "system:serviceaccount:"+auditTestNamespace+":"+auditTestSA, attrs["user.name"])
		assert.NotEmpty(t, attrs["krateo.audit.actor_class"])
	})

	t.Run("marked, not guessed, when POD_SERVICE_ACCOUNT is unset", func(t *testing.T) {
		t.Setenv(audit.EnvPodNamespace, auditTestNamespace)
		t.Setenv(audit.EnvPodServiceAccount, "")

		rec := audittest.NewRecorder(t)
		h := &handler{
			resourcePlural: auditTestPlural,
			auditEmitter:   audit.New(rec.Logger(auditScopeNameForTest), AuditEmitterOptions()...),
		}
		h.emitAudit(context.Background(), auditTestCR(), "https://api.arubacloud.com/v1", "POST", 201, nil)
		attrs := attrMap(audittest.Attributes(rec.Only(t)))

		assert.Empty(t, attrs["user.name"], "a principal that is WRONG is worse than one that is absent")
		assert.Contains(t, attrs["krateo.audit.incomplete"], "actor",
			"the record must SAY the actor is unknown rather than omit the question")
	})
}

// TestEveryEmitAuditCallSiteIsCovered reads the call sites back out of the source and checks the table
// against them -- both that every site is listed, and that it is listed under a shape whose argument
// forms match. See the comment on auditCallSiteShapes for why the second half exists.
func TestEveryEmitAuditCallSiteIsCovered(t *testing.T) {
	found := emitAuditCallSites(t)
	require.NotEmpty(t, found, "found no emitAudit call sites at all: the scanner is broken, not the source")

	declared := map[string]auditSite{}
	nilLiteralShapes := map[string][]string{}
	variableShapes := map[string][]string{}
	for _, shape := range auditCallSiteShapes {
		for _, s := range shape.sites {
			key := s.key()
			declared[key] = s
			if s.errIsNilLiteral {
				nilLiteralShapes[key] = append(nilLiteralShapes[key], shape.name)
			} else {
				variableShapes[key] = append(variableShapes[key], shape.name)
			}
		}
	}

	for key, actual := range found {
		want, ok := declared[key]
		if !assert.True(t, ok, "emitAudit call site at %s is in no shape in auditCallSiteShapes", key) {
			continue
		}
		assert.Equal(t, want.methodLiteral, actual.methodLiteral,
			`%s: argument 4 changed between the literal "" (a delegated write) and an expression (a native one); `+
				"the site has moved between shapes and the table must say so", key)
		assert.Equal(t, want.errIsNilLiteral, actual.errIsNilLiteral,
			"%s: argument 6 changed between the literal nil and a variable; a variable can be nil, so the "+
				"site emits SUCCESS records too and needs a success shape", key)

		// A site passing a VARIABLE error reports whichever outcome the variable holds. It may be filed
		// under one outcome only when the variable cannot be nil there, which is true exactly when the
		// call sits inside `if <that identifier> != nil`.
		if !actual.errIsNilLiteral && len(variableShapes[key]) == 1 {
			assert.True(t, actual.guardedNonNil,
				"%s: filed under %q alone, but it passes the variable %q and is NOT inside `if %s != nil`, "+
					"so it also emits success records that no shape exercises",
				key, variableShapes[key][0], actual.errIdent, actual.errIdent)
		}
	}

	for key := range declared {
		assert.Contains(t, found, key,
			"auditCallSiteShapes claims a call site at %s that no longer exists. The key is file:function#ordinal, so this is NOT a line shift: the call was removed, renamed, or moved to another function -- check where it went before deleting the entry", key)
	}
	t.Logf("emitAudit call sites found in source: %d", len(found))
}

// scannedSite is what the AST establishes about one call.
type scannedSite struct {
	methodLiteral   bool
	errIsNilLiteral bool
	errIdent        string
	guardedNonNil   bool
}

// emitAuditCallSites parses every file that calls emitAudit and returns what the source says about each
// call, keyed "file:line".
//
// BOTH FILES, and that is not incidental: the dispatch audit MOVED from restResources.go into
// dispatch.go, and a scanner reading only the first file would have reported the site as deleted and
// the inventory as complete.
func emitAuditCallSites(t *testing.T) map[string]scannedSite {
	t.Helper()

	out := map[string]scannedSite{}
	for _, name := range []string{"restResources.go", "dispatch.go"} {
		src, err := os.ReadFile(name)
		require.NoError(t, err, "%s must be readable; a skipped check here is not a pass", name)

		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, name, src, 0)
		require.NoError(t, err)

		// Every `if <ident> != nil { ... }` body, so a call inside one can be recognised.
		type guard struct {
			ident      string
			start, end token.Pos
		}
		var guards []guard
		ast.Inspect(f, func(n ast.Node) bool {
			ifs, ok := n.(*ast.IfStmt)
			if !ok {
				return true
			}
			bin, ok := ifs.Cond.(*ast.BinaryExpr)
			if !ok || bin.Op != token.NEQ {
				return true
			}
			id, okX := bin.X.(*ast.Ident)
			nilIdent, okY := bin.Y.(*ast.Ident)
			if okX && okY && nilIdent.Name == "nil" {
				guards = append(guards, guard{ident: id.Name, start: ifs.Body.Pos(), end: ifs.Body.End()})
			}
			return true
		})

		// Per FUNCTION, so each call carries its enclosing name and its ordinal within that function.
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ordinal := 0
			ast.Inspect(fd, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "emitAudit" || len(call.Args) < 6 {
					return true
				}

				s := scannedSite{}
				if lit, ok := call.Args[3].(*ast.BasicLit); ok && lit.Value == `""` {
					s.methodLiteral = true
				}
				switch a := call.Args[5].(type) {
				case *ast.Ident:
					if a.Name == "nil" {
						s.errIsNilLiteral = true
					} else {
						s.errIdent = a.Name
					}
				}
				if s.errIdent != "" {
					for _, g := range guards {
						if g.ident == s.errIdent && call.Pos() > g.start && call.Pos() < g.end {
							s.guardedNonNil = true
							break
						}
					}
				}
				out[fmt.Sprintf("%s:%s#%d", name, fd.Name.Name, ordinal)] = s
				ordinal++
				return true
			})
		}
	}
	return out
}

func attrMap(attrs []attribute.KeyValue) map[string]string {
	out := map[string]string{}
	for _, kv := range attrs {
		out[string(kv.Key)] = kv.Value.Emit()
	}
	return out
}
