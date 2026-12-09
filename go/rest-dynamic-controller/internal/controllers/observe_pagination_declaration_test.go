//go:build unit

package restResources

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/krateo-platformops/plumbing/kubeutil/event"
	customcondition "github.com/krateo-platformops/rest-dynamic-controller/internal/controllers/condition"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/pagination"
	"github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	rtcondition "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
)

// ISSUE 1251. A findby refused because its pagination block is MISDECLARED used to leave Observe as an
// ordinary error, so unstructured-runtime wrote Ready=Unknown/ObserveFailed over it -- which core-provider's
// rollup buckets as converging. A fault that only a RestDefinition edit clears therefore read as an install
// still in progress, indefinitely.
//
// These tests drive handler.Observe itself against an httptest vendor, so the call site that picks the
// classifier is under test and not only the classifier (a deleted call site would leave a unit test of
// observePaginationNotWalkable green).
//
// SETUP, SUBJECT and CONTROL are named in the messages:
//
//	SETUP    the fixture reached the paginator at all (the vendor was, or was not, asked, as the case needs).
//	SUBJECT  the persisted Ready condition and whether the returned error carries the ReadyAssessed wrap.
//	CONTROL  the transient outcomes, which share the Indeterminate verdict with the declaration errors and
//	         must NOT take the new reason. Without them the change is indistinguishable from "classify every
//	         pagination error".
//
// SYNCED: the runtime owns Synced=False/ReconcileError and writes it for every error Observe returns, in
// every Ready branch (worker.go, handleObserve). It is not callable from here, so what this file pins is its
// precondition: Observe still RETURNS an error, still unwrappable to the paginator's own, and writes no
// Synced condition itself. The classification is a Ready decision only.
type paginationObserve struct {
	e     *scEnv
	hits  int32
	pages int32
}

func newPaginationObserve(t *testing.T, pag *getter.Pagination, itemsPath string, vendorHandler func(page int, w http.ResponseWriter)) *paginationObserve {
	t.Helper()
	p := &paginationObserve{}
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oas.yaml":
			_, _ = io.WriteString(w, `
openapi: 3.0.3
info: {title: w, version: "1.0"}
servers: [{url: "http://`+r.Host+`"}]
paths:
  /w:
    get:
      responses: {"200": {description: ok, content: {application/json: {schema: {type: object}}}}}
`)
		case "/w":
			n := int(atomic.AddInt32(&p.pages, 1))
			atomic.AddInt32(&p.hits, 1)
			w.Header().Set("Content-Type", "application/json")
			vendorHandler(n, w)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(vendor.Close)

	k := scKind{actions: []string{"findby", "create", "delete"}, compareScope: compareScopeIdentifiersAndStatus,
		identifiers: []string{"name"}}
	e := newSCEnv(t, k, map[string]interface{}{"name": "n"}, nil)
	for i := range e.info.Resource.VerbsDescription {
		if e.info.Resource.VerbsDescription[i].Action == "findby" {
			e.info.Resource.VerbsDescription[i].Method = "GET"
			e.info.Resource.VerbsDescription[i].Pagination = pag
			e.info.Resource.VerbsDescription[i].ItemsPath = itemsPath
		}
	}
	info := &getter.Info{URL: vendor.URL + "/oas.yaml", ServerURL: vendor.URL, Resource: e.info.Resource}
	e.h.swaggerInfoGetter = stubGetter{info: info}
	e.h.logger = logging.NewNopLogger()
	p.e = e
	return p
}

func pageNumberDecl(maxPages int, resp *getter.PageNumberResponse) *getter.Pagination {
	return &getter.Pagination{Type: "pageNumber", PageNumber: &getter.PageNumberConfig{
		Request:  getter.PageNumberRequest{PageIn: "query", PagePath: "page", StartPage: 1},
		Response: resp,
		MaxPages: maxPages,
	}}
}

func (p *paginationObserve) warnings(reason string) int {
	n := 0
	for _, ev := range p.e.events.all() {
		if ev.Reason == event.Reason(reason) && ev.Type == event.TypeWarning {
			n++
		}
	}
	return n
}

// persistedReadyReasonOf reads the Ready reason back OUT OF THE CLIENT, so an in-memory-only write cannot
// satisfy it ("" when Ready is absent or carries none).
func (p *paginationObserve) persistedReadyReasonOf() string {
	if c := p.e.ready(); c != nil {
		return c.Reason
	}
	return ""
}

// persistedReadyMessageOf is its sibling for the message, read from the same persisted condition. A
// message is a consumer-facing promise about what clears the state, so it is asserted from the client
// too and not from the constructor's return value.
func (p *paginationObserve) persistedReadyMessageOf() string {
	if c := p.e.ready(); c != nil {
		return c.Message
	}
	return ""
}

func noMatchPage(names ...string) string {
	s := "["
	for i, n := range names {
		if i > 0 {
			s += ","
		}
		s += fmt.Sprintf(`{"name":%q}`, n)
	}
	return s + "]"
}

// A block with no end signal is refused by NewPaginator before any request is made.
func TestObserveClassifiesAPaginationBlockWithNoEndSignal(t *testing.T) {
	p := newPaginationObserve(t, pageNumberDecl(5, nil), "", func(int, http.ResponseWriter) {
		t.Errorf("SETUP: the vendor was asked for a page, so the refusal did not come from NewPaginator")
	})

	_, err := p.e.h.Observe(context.Background(), p.e.cr())

	require.Error(t, err, "SUBJECT: Observe must still return an error: a nil would mean 'does not exist' and dispatch a create")
	require.True(t, pagination.IsDeclarationError(err),
		"SETUP: the error is not a pagination declaration error, so this fixture is not exercising the refusal: %v", err)
	assert.True(t, controller.IsReadyAssessed(err),
		"SUBJECT: the error must carry the ReadyAssessed wrap, or unstructured-runtime overwrites the specific "+
			"reason with Ready=Unknown/ObserveFailed (a CONVERGING verdict for a fault no pass clears)")
	assert.Equal(t, customcondition.ReasonPaginationNotWalkable, p.persistedReadyReasonOf(),
		"SUBJECT: the reason must be PERSISTED, not only set in memory: the runtime writes Synced onto a re-fetch")
	assert.Equal(t, int32(0), atomic.LoadInt32(&p.hits), "SETUP: the refusal must precede any request to the vendor")
	assert.Equal(t, 1, p.warnings("PaginationNotWalkable"), "SUBJECT: one Warning event must name the refusal")
	assert.Equal(t, "False", string(p.e.ready().Status), "SUBJECT: it must be Ready=False, the status a rollup reads as failed")
}

// The issue-1248 contradiction: totalItemsPath holds a PAGE COUNT. Proven by page two being non-empty.
//
// ISSUE 1266 MOVED THIS OFF PaginationNotWalkable. The contradiction is proven by a RESPONSE, so a server
// that clamps the page size produces it from a correct declaration; it therefore gets its own reason, which
// is kept off plumbing's terminal table and reads converging. This test is the pin for the split: the
// reason must be PaginationTotalContradicted, and the error must NOT satisfy IsDeclarationError, because a
// consumer that tested only that predicate would otherwise keep reporting spec-clears-it.
func TestObserveClassifiesATotalThatIsAPageCount(t *testing.T) {
	resp := &getter.PageNumberResponse{Body: &getter.PageNumberBodySignal{TotalItemsPath: "total"}}
	p := newPaginationObserve(t, pageNumberDecl(5, resp), "items", func(n int, w http.ResponseWriter) {
		// "total" is 2 on every page: the length of THIS page, not of the collection.
		_, _ = io.WriteString(w, `{"total":2,"items":`+noMatchPage(fmt.Sprintf("a%d", n), fmt.Sprintf("b%d", n))+`}`)
	})

	_, err := p.e.h.Observe(context.Background(), p.e.cr())

	require.Equal(t, int32(2), atomic.LoadInt32(&p.pages),
		"SETUP: the vendor must have served exactly page one and the probe page, or the contradiction was not reached")
	require.Error(t, err, "SUBJECT: Observe must return an error")
	assert.True(t, pagination.IsContradictedTotal(err),
		"SUBJECT: the contradiction is a ContradictedTotalError, not a declaration error: %v", err)
	assert.False(t, pagination.IsDeclarationError(err),
		"SUBJECT: it must NOT also be a declaration error -- the two markers are siblings, and a consumer "+
			"testing only IsDeclarationError must stop matching this case rather than keep the old reason: %v", err)
	assert.True(t, controller.IsReadyAssessed(err), "SUBJECT: the runtime must keep the specific reason")
	assert.Equal(t, customcondition.ReasonPaginationTotalContradicted, p.persistedReadyReasonOf(),
		"SUBJECT: the page-count contradiction must persist Ready=False/PaginationTotalContradicted")
	assert.NotContains(t, p.persistedReadyMessageOf(), "WILL NOT CLEAR ON ITS OWN",
		"SUBJECT: this reason MAY clear on its own (a clamped page size), so its message must not promise otherwise")
}

// SYNCED. See the type comment: the runtime writes Synced=False/ReconcileError for any error Observe
// returns, so what this pins is that the classified path still returns it, unwrappable, and does not write
// a Synced of its own that could stand in for the runtime's.
func TestPaginationDeclarationClassificationLeavesSyncedToTheRuntime(t *testing.T) {
	p := newPaginationObserve(t, pageNumberDecl(5, nil), "", func(int, http.ResponseWriter) {})

	_, err := p.e.h.Observe(context.Background(), p.e.cr())

	require.Error(t, err, "SUBJECT: no error returned means the runtime writes Synced=ReconcileSuccess over a refused findby")
	require.Equal(t, customcondition.ReasonPaginationNotWalkable, p.persistedReadyReasonOf(),
		"SETUP: the classified path was not taken, so the Synced assertions below prove nothing about it")
	var de *pagination.DeclarationError
	assert.True(t, errors.As(err, &de),
		"SUBJECT: the ReadyAssessed wrap must leave the paginator's error reachable by errors.As, as the runtime's "+
			"own contract promises, because ReconcileError is built from this error")
	for _, c := range unstructuredtools.GetConditions(p.e.cr()) {
		if c.Type == rtcondition.TypeSynced {
			assert.Equal(t, "ReconcileSuccess", c.Reason,
				"SUBJECT: the handler must not write Synced: the runtime owns it, and a handler-written Synced "+
					"would make the runtime's ReconcileError unnecessary to read")
		}
	}
}

// CONTROL 1: a declared header ABSENT from one response is a walk outcome, not a declaration fault. It is
// Indeterminate exactly as the declaration errors are, and keying on that verdict would classify it.
func TestObserveDoesNotClassifyADeclaredHeaderAbsentFromOneResponse(t *testing.T) {
	resp := &getter.PageNumberResponse{Header: &getter.PageNumberHeaderSignal{Name: "Link", Matches: `rel="next"`}}
	p := newPaginationObserve(t, pageNumberDecl(5, resp), "", func(_ int, w http.ResponseWriter) {
		_, _ = io.WriteString(w, noMatchPage("other")) // no Link header at all
	})

	_, err := p.e.h.Observe(context.Background(), p.e.cr())

	require.Equal(t, int32(1), atomic.LoadInt32(&p.pages), "SETUP: the vendor must have been read once, so the paginator judged a real page")
	require.Error(t, err, "SETUP: the absent header must still surface as an error (Indeterminate is never absence)")
	assert.False(t, pagination.IsDeclarationError(err),
		"CONTROL: an absent header can differ on the next pass; it is not a declaration error: %v", err)
	assert.False(t, controller.IsReadyAssessed(err),
		"CONTROL: the error must go back UNWRAPPED so the runtime writes today's ObserveFailed")
	assert.NotEqual(t, customcondition.ReasonPaginationNotWalkable, p.persistedReadyReasonOf(),
		"CONTROL: telling an operator to edit a declaration that may be correct is worse than the status quo")
	assert.Zero(t, p.warnings("PaginationNotWalkable"), "CONTROL: no declaration-fault event for a transient outcome")
}

// CONTROL 2: maxPages exhausted is a walk outcome: a larger collection or a later pass differs.
func TestObserveDoesNotClassifyMaxPagesExhausted(t *testing.T) {
	resp := &getter.PageNumberResponse{Header: &getter.PageNumberHeaderSignal{Name: "Link", Matches: `rel="next"`}}
	p := newPaginationObserve(t, pageNumberDecl(2, resp), "", func(n int, w http.ResponseWriter) {
		w.Header().Set("Link", `<http://x/w?page=9>; rel="next"`)
		_, _ = io.WriteString(w, noMatchPage(fmt.Sprintf("other%d", n)))
	})

	_, err := p.e.h.Observe(context.Background(), p.e.cr())

	require.Equal(t, int32(2), atomic.LoadInt32(&p.pages), "SETUP: the walk must have read maxPages=2 pages before stopping")
	require.Error(t, err, "SETUP: exhausting maxPages must surface as an error")
	assert.False(t, pagination.IsDeclarationError(err), "CONTROL: maxPages exhausted is not a declaration error: %v", err)
	assert.False(t, controller.IsReadyAssessed(err), "CONTROL: the error must go back UNWRAPPED")
	assert.NotEqual(t, customcondition.ReasonPaginationNotWalkable, p.persistedReadyReasonOf(),
		"CONTROL: maxPages exhausted must not claim the declaration is invalid")
}
