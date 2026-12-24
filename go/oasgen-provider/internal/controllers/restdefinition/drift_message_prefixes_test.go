package restdefinition

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue 1267. The messages observeDrift is called with are a CONSUMER CONTRACT and nothing pinned
// them: each prefix occurred exactly once in the whole repository, in the call itself. A consumer
// session now classifies a not-Ready RestDefinition by matching the condition message against these
// prefixes, so a reword does not show that consumer a CHANGED string -- it shows an UNRECOGNISED
// one, which a well-built checker escalates. A cosmetic edit here would turn a benign reconcile
// window into a red check in someone else's pipeline, with nothing in this repo failing first.
//
// WHAT THIS TEST IS NOT. It does not claim these messages are easy to observe. They are written on
// the in-memory object by observeDrift and reach the API server only on a pass that does NOT
// complete Update: provider-runtime v1.27.0 performs one status write per reconcile pass, there is
// no write between Observe and external.Update on the drift path, and Update replaces Ready with a
// BARE Creating() (restdefinition.go, and again unconditionally at the end of
// statusSnapshot.applyTo) before the pass's only write. So a consumer polling a window that
// resolves normally sees Creating with an EMPTY message. That makes the strings rarer, not less of
// a contract -- when one does appear, something is holding the window open, which is exactly when a
// consumer reads it.
//
// It also does not pin the FULL message. Everything after the first format verb is argument text
// (a Role name, a namespace list, a version list) and is not a stable matching target.
var driftMessagePrefixes = []string{
	"the OpenAPI document changed; regenerating the CRD",
	"spec.resource changed; regenerating the CRD",
	"the provider that generated this CRD has been upgraded; regenerating the CRD",
	"the Configuration's authentication secret references changed; redeploying the controller",
	"the auth-secret RBAC ",
	"the secretRef resolvers of this kind's instances reference a different set of Secrets; reprovisioning their RBAC",
	"the secretRef RBAC ",
	"retiring served CRD versions that are no longer declared: ",
	// Added for issue 1365, and entered in 1267's table in the same change. The controller cannot
	// fingerprint what it resolves without this Secret, so its absence is drift; recreating it is a
	// new key, which costs one adoption per resource and no vendor writes.
	"the resolver digest key Secret ",
	"the rendered resources changed; redeploying",
	"the deployed resources drifted from the render; redeploying",
}

func TestDriftMessagePrefixesArePinned(t *testing.T) {
	got := observeDriftPrefixes(t)

	// CONTROL: the walk found call sites at all. A renamed method, a moved file or a parse error
	// would otherwise leave an empty set, and every per-prefix assertion below would pass over
	// nothing while reporting the contract as kept.
	require.NotEmpty(t, got,
		"VOID: no observeDrift call site was found, so this test measured nothing -- fix the walk "+
			"before trusting a pass")

	pinned := map[string]bool{}
	for _, p := range driftMessagePrefixes {
		require.NotEmpty(t, p, "an empty pinned prefix would match every message")
		require.False(t, pinned[p], "pinned prefix %q is listed twice", p)
		pinned[p] = true
	}

	for p := range got {
		assert.True(t, pinned[p],
			"observeDrift is called with a message whose prefix %q is not pinned. If you reworded an "+
				"existing message, a consumer matching on the old prefix now sees an unrecognised "+
				"string and fails; if you added a drift check, its message belongs in issue 1267's "+
				"table too. Update this list deliberately, not to make the build green", p)
	}
	for p := range pinned {
		assert.True(t, got[p],
			"the pinned prefix %q is no longer written by any observeDrift call site. Either the "+
				"message was reworded (see above) or the drift check was removed -- a consumer's "+
				"table still carries the row either way", p)
	}
}

// TestDriftMessagePrefixesAreMutuallyUnambiguous is the property that makes prefix matching a
// legitimate contract rather than a lucky one. If one message's prefix were a prefix of another's, a
// consumer matching longest-first and a consumer matching first-hit would classify the same window
// differently, and neither would be wrong. "the secretRef RBAC " and "the secretRef resolvers ..."
// are the near miss: they share eleven characters and diverge on case.
func TestDriftMessagePrefixesAreMutuallyUnambiguous(t *testing.T) {
	require.NotEmpty(t, driftMessagePrefixes)

	for i, a := range driftMessagePrefixes {
		for j, b := range driftMessagePrefixes {
			if i == j {
				continue
			}
			assert.False(t, strings.HasPrefix(b, a),
				"prefix %q (index %d) is a prefix of %q (index %d), so a consumer's match order "+
					"decides the classification", a, i, b, j)
		}
	}
}

// observeDriftPrefixes returns, for every observeDrift call site in the package's non-test files,
// the message's static leading text up to the first format verb.
//
// It walks the whole package rather than one named file: a drift check added in a sibling file would
// otherwise be invisible here, and an invisible call site is exactly the gap this test exists to
// close.
func observeDriftPrefixes(t *testing.T) map[string]bool {
	t.Helper()

	entries, err := os.ReadDir(".")
	require.NoError(t, err, "could not read the package directory")

	out := map[string]bool{}
	fset := token.NewFileSet()
	files := 0

	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, perr := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
		require.NoError(t, perr, "could not parse %s", name)
		files++

		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel == nil || sel.Sel.Name != "observeDrift" || len(call.Args) < 2 {
				return true
			}
			text, ok := staticString(call.Args[1])
			if !ok {
				// A message assembled from something this walk cannot read statically is a hole in
				// the contract, not a detail: a consumer cannot match on what is not in the source.
				t.Errorf("%s: observeDrift is called with a message this test cannot read statically; "+
					"keep the leading text a literal so the prefix stays pinnable",
					fset.Position(call.Pos()))
				return true
			}
			out[prefixBeforeVerb(text)] = true
			return true
		})
	}

	// CONTROL: the directory walk saw production files. An empty or test-only listing would make
	// the assertion above vacuous for the same reason an unparsed file would.
	require.NotZero(t, files, "VOID: no non-test .go file was parsed in this package")

	return out
}

// staticString resolves a string literal, a concatenation of them, or the format argument of an
// fmt.Sprintf call. Two of the ten messages are concatenations and three go through Sprintf.
func staticString(e ast.Expr) (string, bool) {
	switch v := e.(type) {
	case *ast.BasicLit:
		if v.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(v.Value)
		return s, err == nil
	case *ast.BinaryExpr:
		if v.Op != token.ADD {
			return "", false
		}
		l, lok := staticString(v.X)
		r, rok := staticString(v.Y)
		return l + r, lok && rok
	case *ast.CallExpr:
		sel, ok := v.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel == nil || sel.Sel.Name != "Sprintf" || len(v.Args) == 0 {
			return "", false
		}
		return staticString(v.Args[0])
	default:
		return "", false
	}
}

// prefixBeforeVerb cuts at the first format verb, which is where argument text begins. None of the
// ten messages contains a literal %% before its first verb; one that did would be cut short here,
// and the set-equality assertion would name it.
func prefixBeforeVerb(s string) string {
	if i := strings.IndexByte(s, '%'); i >= 0 {
		return s[:i]
	}
	return s
}
