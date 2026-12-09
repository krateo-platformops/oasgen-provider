package oas2jsonschema

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue 1256. Three warnings state something about EVERY observe route of a kind -- each is reached only
// when every get/findby route qualifies, and each aggregates across all of them before emitting exactly one
// error -- and each used to anchor its path at the FIRST qualifying route's index in verbsDescription. That
// index is the position in the author's own list, so the path moved when the author reordered the list, or
// inserted any verb ahead of the first get/findby, while the finding did not change.
//
// A path is a KEY, not only a label: a consumer diffing status.schemaWarnings across generations sees one
// warning disappear and another appear at a different path for an unchanged condition, and an
// acknowledgement keyed on code-plus-path stops matching silently. The failure direction is quiet expiry.
//
// These tests are the measurement the issue asked for and that nothing covered: render the SAME document
// with verbsDescription in several orders and assert the warning's path does not move. They are written
// against all three codes from one table on purpose -- the three detectors are separate functions that
// merely share a shape, so a fix to one says nothing about the other two.
//
// EVERY case carries a POSITIVE CONTROL inside the same render. One verb of the same fixture declares
// pageNumber pagination with no end signal, which emits CodePageNumberWithoutEndSignal -- a genuinely
// per-verb warning whose path names that verb's own index, and which issue 1256 explicitly leaves alone.
// That control path MUST move under the same permutation. Without it, a stable subject path would be
// equally well explained by the permutation never reaching the renderer, or by PathOf returning nothing:
// the instrument, not the fix.
const kindLevelVerbsAnchor = "spec.resource.verbsDescription"

// firstObserveIndex is the position of the first get/findby verb -- the index the three detectors used to
// anchor at, and the quantity the permutations below move.
func firstObserveIndex(in []Verb) int {
	for i, v := range in {
		if strings.EqualFold(v.Action, ActionGet) || strings.EqualFold(v.Action, ActionFindBy) {
			return i
		}
	}
	return -1
}

func indexOfAction(in []Verb, action string) int {
	for i, v := range in {
		if strings.EqualFold(v.Action, action) {
			return i
		}
	}
	return -1
}

// copyVerbs is used by every permutation: the fixtures hand out a slice over their own backing array, and
// a permutation that reordered it in place would leak into the next render of the same test.
func copyVerbs(in []Verb) []Verb { return append([]Verb(nil), in...) }

func moveObserveToFront(in []Verb) []Verb {
	out := copyVerbs(in)
	i := firstObserveIndex(out)
	if i <= 0 {
		return out
	}
	v := out[i]
	out = append(out[:i], out[i+1:]...)
	return append([]Verb{v}, out...)
}

func moveObserveToBack(in []Verb) []Verb {
	out := copyVerbs(in)
	i := firstObserveIndex(out)
	if i < 0 || i == len(out)-1 {
		return out
	}
	v := out[i]
	out = append(out[:i], out[i+1:]...)
	return append(out, v)
}

// soleWarningOf renders g and returns the path and the rendered message of the single warning carrying
// code. It REQUIRES a path: "drop the path entirely" is one of the alternatives issue 1256 rejected, so a
// detector that stopped carrying one would fail here rather than pass a stability assertion vacuously.
func soleWarningOf(t *testing.T, g *OASSchemaGenerator, code GenerationCode) (string, string) {
	t.Helper()
	res, err := g.Generate()
	require.NoError(t, err)
	var hits []error
	for _, w := range res.GenerationWarnings {
		if c, ok := CodeOf(w); ok && c == string(code) {
			hits = append(hits, w)
		}
	}
	require.Len(t, hits, 1, "want exactly one %s warning; all warnings: %v", code, res.GenerationWarnings)
	p, ok := PathOf(hits[0])
	require.True(t, ok, "%s carries no path at all", code)
	return p, hits[0].Error()
}

// paginationOnCreate arms the positive control: a per-verb flag on the CREATE verb, which is not a
// get/findby and so cannot change any of the three subjects' verdicts -- those read observe routes only.
func paginationOnCreate(t *testing.T, rc *ResourceConfig) {
	t.Helper()
	i := indexOfAction(rc.Verbs, ActionCreate)
	require.GreaterOrEqual(t, i, 0, "premise: every fixture here declares a create verb")
	rc.Verbs[i].PageNumberWithoutEndSignal = true
}

func TestKindLevelWarningAnchorIsIndependentOfVerbOrder(t *testing.T) {
	cases := []struct {
		name string
		code GenerationCode
		gen  func(t *testing.T, mutate func(*ResourceConfig)) *OASSchemaGenerator
	}{
		{
			name: "ObserveAddressedByCreatePopulatedStatus",
			code: CodeObserveAddressedByCreatePopulatedStatus,
			gen: func(t *testing.T, mutate func(*ResourceConfig)) *OASSchemaGenerator {
				return statusGen(func(rc *ResourceConfig) {
					rc.ExcludedSpecFields = []string{"id"}
					mutate(rc)
				})
			},
		},
		{
			name: "ObserveAddressedWithoutRecoveryRoute",
			code: CodeObserveAddressedWithoutRecoveryRoute,
			gen: func(t *testing.T, mutate func(*ResourceConfig)) *OASSchemaGenerator {
				return githubRepoGen(t, mutate)
			},
		},
		{
			name: "ObserveAddressedByUpdatedField",
			code: CodeObserveAddressedByUpdatedField,
			gen: func(t *testing.T, mutate func(*ResourceConfig)) *OASSchemaGenerator {
				return updatedFieldGen(nil, mutate)
			},
		},
	}

	perms := []struct {
		name string
		perm func([]Verb) []Verb
	}{
		{"asDeclared", copyVerbs},
		{"observeFirst", moveObserveToFront},
		{"observeLast", moveObserveToBack},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			paths, messages, controls := map[string]string{}, map[string]string{}, map[string]string{}
			for _, p := range perms {
				g := tc.gen(t, func(rc *ResourceConfig) {
					rc.Verbs = p.perm(rc.Verbs)
					paginationOnCreate(t, rc)
				})

				path, msg := soleWarningOf(t, g, tc.code)
				paths[p.name], messages[p.name] = path, msg
				assert.Equal(t, kindLevelVerbsAnchor, path,
					"%s: a verdict about every observe route anchors at the array, not at one member", p.name)

				ctl, _ := soleWarningOf(t, g, CodePageNumberWithoutEndSignal)
				controls[p.name] = ctl
				assert.Equal(t, fmt.Sprintf("spec.resource.verbsDescription[%d]", indexOfAction(g.resourceConfig.Verbs, ActionCreate)), ctl,
					"CONTROL %s: a per-verb warning names that verb's own index, and keeps doing so", p.name)

				t.Logf("%-12s subject=%s control=%s | %s", p.name, path, ctl, msg)
			}

			// The subject does not move under the permutation ...
			assert.Equal(t, paths["asDeclared"], paths["observeFirst"], "the anchor moved when the observe verb did")
			assert.Equal(t, paths["asDeclared"], paths["observeLast"], "the anchor moved when the observe verb did")

			// ... and the control does, which is what makes the line above a fact about the detector rather
			// than about a permutation that never took effect.
			assert.NotEqual(t, controls["asDeclared"], controls["observeFirst"],
				"CONTROL: a genuinely per-verb path MUST move under this permutation, or this test measures nothing")

			// The MESSAGE is asserted too, byte for byte, and not as an extra: it is the channel the
			// consumer actually reads. status.schemaWarnings, the controller log and the Warning event all
			// carry the rendered string, and the consumer whose question produced issue 1256 gates on the
			// message and never extracts the path. A test that pinned only the path would have passed on
			// code that still moved what that consumer reads.
			assert.Equal(t, messages["asDeclared"], messages["observeFirst"], "the message moved when the observe verb did")
			assert.Equal(t, messages["asDeclared"], messages["observeLast"], "the message moved when the observe verb did")
		})
	}
}

// TestKindLevelAnchorSurvivesTheWarningsOwnRemedy is the stronger instance recorded on issue 1256, and the
// reason the reorder case above is not the only fixture: the remedy the warning GIVES moves the anchor.
//
// CodeObserveAddressedByCreatePopulatedStatus tells the author to supply a spec-addressed recovery route,
// so the remedy is "add a findby". Where the findby goes is an authoring choice with no rule behind it, and
// if the added findby is itself addressed from status -- easy to do mid-remedy -- the condition does NOT
// clear and the same warning fires again. With an indexed anchor it fired at a different path depending on
// where the author happened to put the new verb, so a consumer diffing status.schemaWarnings saw one
// warning disappear and another appear while the author believed they were acting on one finding.
func TestKindLevelAnchorSurvivesTheWarningsOwnRemedy(t *testing.T) {
	create := Verb{Action: ActionCreate, Method: "POST", Path: "/widgets"}
	get := Verb{Action: ActionGet, Method: "GET", Path: "/widgets/{id}"}
	// The partial fix: a findby whose own key is read from status, so it is not a recovery route either.
	findBy := Verb{Action: ActionFindBy, Method: "GET", Path: "/widgets",
		FieldMapping: []FieldMappingEntry{{InQuery: "id", InCustomResource: "status.id"}}}

	orders := []struct {
		name  string
		verbs []Verb
	}{
		{"before", []Verb{create, get}},
		{"findbyAfterCreate", []Verb{create, findBy, get}},
		{"findbyBeforeCreate", []Verb{findBy, create, get}},
	}

	paths, messages := map[string]string{}, map[string]string{}
	for _, o := range orders {
		g := statusGen(func(rc *ResourceConfig) {
			rc.ExcludedSpecFields = []string{"id"}
			rc.Verbs = copyVerbs(o.verbs)
		})
		p, msg := soleWarningOf(t, g, CodeObserveAddressedByCreatePopulatedStatus)
		paths[o.name], messages[o.name] = p, msg
		t.Logf("%-18s -> %s | %s", o.name, p, msg)
		assert.Equal(t, kindLevelVerbsAnchor, p, "%s", o.name)
	}

	// PREMISE, so that the equality below is not satisfied by a warning that stopped firing or by two
	// renders that produced the same thing for an unrelated reason: the two remedied orders really do
	// declare one more observe route than "before" did.
	require.Contains(t, messages["before"], "(1 get/findby verb(s))")
	require.Contains(t, messages["findbyAfterCreate"], "(2 get/findby verb(s))")

	// The whole finding, not only the anchor, is identical whichever side of the create the author put the
	// new findby on.
	assert.Equal(t, messages["findbyAfterCreate"], messages["findbyBeforeCreate"],
		"the same finding, and nothing about it depends on where the new verb was declared")
	assert.Equal(t, paths["before"], paths["findbyAfterCreate"])
	assert.Equal(t, paths["before"], paths["findbyBeforeCreate"])
}

// TestKindLevelWarningMessageIsIndependentOfVerbOrderWithSeveralObserveRoutes is the case the
// single-observe-route table above CANNOT see, and so is the scope that test does not cover on its own.
//
// With one observe route, `routes[0]` is forced and the only thing a permutation can move is that route's
// position. With two, `routes[0]` is a CHOICE made by iteration order, so a message that interpolates
// anything belonging to the chosen route -- which status-bound field it is, which parameter the binding
// came through, which verb declared it -- moves when the author reorders the list, even once no position
// is printed anywhere. That is the same defect as issue 1256's, one level down, and it is reachable: a
// kind with a get and a findby is the shape the warnings' own remedies produce.
//
// Both detectors that name one route are covered. CodeObserveAddressedWithoutRecoveryRoute is NOT, and the
// reason is structural rather than an omission: its message interpolates only `routeCount` and the sorted
// aggregate of every route's field, so it holds no route-specific value for a pick to move. A two-route
// fixture for it is also not constructible here, because it returns nothing when
// warnObserveAddressedByUpdatedField already reports the same definition (its one-report-per-definition
// rule), and the two-route shapes that satisfy its own detection set satisfy that one's as well.
func TestKindLevelWarningMessageIsIndependentOfVerbOrderWithSeveralObserveRoutes(t *testing.T) {
	cases := []struct {
		name string
		code GenerationCode
		// verbs is the DECLARED order; the permutations below reorder the observe routes within it.
		gen func(t *testing.T, perm func([]Verb) []Verb) *OASSchemaGenerator
	}{
		{
			name: "ObserveAddressedByCreatePopulatedStatus",
			code: CodeObserveAddressedByCreatePopulatedStatus,
			// Two gets, addressed by DIFFERENT create-populated status fields: status.id and status.ref.
			// Whichever the loop reaches first is the one the message used to name.
			gen: func(t *testing.T, perm func([]Verb) []Verb) *OASSchemaGenerator {
				return statusGen(func(rc *ResourceConfig) {
					rc.Identifiers = []string{"id"}
					rc.AdditionalStatusFields = []string{"ref"}
					rc.ExcludedSpecFields = []string{"id", "ref"}
					rc.Verbs = perm([]Verb{
						{Action: ActionCreate, Method: "POST", Path: "/widgets"},
						{Action: ActionGet, Method: "GET", Path: "/widgets/{id}"},
						{Action: ActionGet, Method: "GET", Path: "/widgets/by/{ref}"},
					})
					paginationOnCreate(t, rc)
				})
			},
		},
		{
			name: "ObserveAddressedByUpdatedField",
			code: CodeObserveAddressedByUpdatedField,
			// A get and a findby, both addressed by spec.name, which the update body carries. They differ
			// in the parameter the binding comes through -- a path parameter and a query parameter -- and
			// in their action, so both values the message interpolates depend on the pick.
			gen: func(t *testing.T, perm func([]Verb) []Verb) *OASSchemaGenerator {
				return updatedFieldGen(nil, func(rc *ResourceConfig) {
					rc.Verbs = perm([]Verb{
						{Action: ActionCreate, Method: "POST", Path: "/things"},
						{Action: ActionGet, Method: "GET", Path: "/things/{name}"},
						{Action: ActionFindBy, Method: "GET", Path: "/things",
							FieldMapping: []FieldMappingEntry{{InQuery: "name", InCustomResource: "spec.name"}}},
						{Action: ActionUpdate, Method: "PUT", Path: "/things/by-id/{id}"},
					})
					paginationOnCreate(t, rc)
				})
			},
		},
	}

	// swapObserveRoutes exchanges the first two get/findby verbs, leaving every other verb where it is:
	// one variable, the order of the two routes the pick chooses between.
	swapObserveRoutes := func(in []Verb) []Verb {
		out := copyVerbs(in)
		first := firstObserveIndex(out)
		second := -1
		for i := first + 1; i >= 0 && i < len(out); i++ {
			if strings.EqualFold(out[i].Action, ActionGet) || strings.EqualFold(out[i].Action, ActionFindBy) {
				second = i
				break
			}
		}
		if first < 0 || second < 0 {
			return out
		}
		out[first], out[second] = out[second], out[first]
		return out
	}

	perms := []struct {
		name string
		perm func([]Verb) []Verb
	}{
		{"asDeclared", copyVerbs},
		{"routesSwapped", swapObserveRoutes},
		{"observeFirst", moveObserveToFront},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			paths, messages, controls := map[string]string{}, map[string]string{}, map[string]string{}
			for _, p := range perms {
				g := tc.gen(t, p.perm)

				// PREMISE: the fixture really does carry more than one observe route, so the pick below is
				// a choice rather than a formality. Without this the whole test could pass on a fixture
				// that silently degraded to one route.
				n := 0
				for _, v := range g.resourceConfig.Verbs {
					if strings.EqualFold(v.Action, ActionGet) || strings.EqualFold(v.Action, ActionFindBy) {
						n++
					}
				}
				require.Equal(t, 2, n, "premise: two observe routes, so routes[0] is a choice")

				path, msg := soleWarningOf(t, g, tc.code)
				paths[p.name], messages[p.name] = path, msg
				assert.Equal(t, kindLevelVerbsAnchor, path, "%s", p.name)

				ctl, _ := soleWarningOf(t, g, CodePageNumberWithoutEndSignal)
				controls[p.name] = ctl

				t.Logf("%-14s %s", p.name, msg)
			}

			assert.Equal(t, messages["asDeclared"], messages["routesSwapped"],
				"the message names something belonging to whichever route the loop saw first")
			assert.Equal(t, messages["asDeclared"], messages["observeFirst"])
			assert.Equal(t, paths["asDeclared"], paths["routesSwapped"])

			// The control again: observeFirst moves the create verb, so a genuinely per-verb path must
			// move under it. routesSwapped leaves the create alone and so must NOT move it -- a second
			// control, in the opposite direction, which catches a permutation that reorders more than it
			// claims to.
			assert.NotEqual(t, controls["asDeclared"], controls["observeFirst"],
				"CONTROL: a per-verb path MUST move when the create verb moves")
			assert.Equal(t, controls["asDeclared"], controls["routesSwapped"],
				"CONTROL: swapping the two observe routes must leave the create verb's own index alone")
		})
	}
}
