package pagination

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// olItems builds a page of n items. Defined here rather than reusing page_number_test.go's `items`:
// that file is behind `//go:build unit || integration`, so its helpers do not exist for the UNTAGGED
// gate -- and `go vet ./...` runs untagged. Borrowing it would have made this whole file invisible to
// one of the two gates, or forced a build tag onto it to match.
func olItems(n int) []any {
	out := make([]any, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, map[string]any{"id": i})
	}
	return out
}

func olRequest() getter.OffsetLimitRequest {
	return getter.OffsetLimitRequest{OffsetIn: "query", OffsetPath: "offset", LimitIn: "query", LimitPath: "limit", Limit: 100}
}

func olEmptyPageConfig(maxPages int) *getter.OffsetLimitConfig {
	return &getter.OffsetLimitConfig{
		Request:  olRequest(),
		Response: &getter.OffsetLimitResponse{EndsOnEmptyPage: true},
		MaxPages: maxPages,
	}
}

func olTotalConfig(path string, maxPages int) *getter.OffsetLimitConfig {
	return &getter.OffsetLimitConfig{
		Request:  olRequest(),
		Response: &getter.OffsetLimitResponse{Body: &getter.OffsetLimitBodySignal{TotalItemsPath: path}},
		MaxPages: maxPages,
	}
}

// offsetSent replays UpdateRequest and reports the offset the walk would send next.
func offsetSent(t *testing.T, p Paginator) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "https://api.invalid/things", nil)
	require.NoError(t, p.UpdateRequest(req))
	return req.URL.Query().Get("offset")
}

// THE DECISION THIS STRATEGY EXISTS TO GET RIGHT. A server that clamps the requested limit returns a
// short page; advancing by the REQUESTED limit steps over every item the clamp withheld, and the
// collection is reported complete having read a fraction of it.
//
// The declared limit is 100 and the server returns 50. The next window must start at 50, not at 100.
func TestTheWindowAdvancesByItemsReceivedAndNotByTheDeclaredLimit(t *testing.T) {
	t.Attr("okf-feature", "pagination")
	p := NewOffsetLimitPaginator(olEmptyPageConfig(10))
	p.Init()
	assert.Equal(t, "0", offsetSent(t, p), "the first window starts at startOffset")

	res, err := p.Next(Page{Items: olItems(50), Index: 0})
	require.NoError(t, err)
	require.Equal(t, MorePages, res)

	assert.Equal(t, "50", offsetSent(t, p),
		"a clamped page of 50 against a declared limit of 100 must advance the window by 50; advancing by 100 "+
			"would skip items 50-99 and report the collection complete without ever reading them")
}

// The control for the test above: with NO clamp the two rules agree, so the clamp test is measuring the
// clamp and not merely the arithmetic.
func TestAnUnclampedPageAdvancesByTheSameAmountEitherRuleWouldGive(t *testing.T) {
	p := NewOffsetLimitPaginator(olEmptyPageConfig(10))
	p.Init()
	res, err := p.Next(Page{Items: olItems(100), Index: 0})
	require.NoError(t, err)
	require.Equal(t, MorePages, res)
	assert.Equal(t, "100", offsetSent(t, p))
}

// A 1-based API starts where the author says it does.
func TestStartOffsetIsHonoured(t *testing.T) {
	cfg := olEmptyPageConfig(10)
	cfg.Request.StartOffset = 1
	p := NewOffsetLimitPaginator(cfg)
	p.Init()
	assert.Equal(t, "1", offsetSent(t, p))

	_, err := p.Next(Page{Items: olItems(20), Index: 0})
	require.NoError(t, err)
	assert.Equal(t, "21", offsetSent(t, p), "the advance is added to the declared start, not to zero")
}

// An empty window ends the collection when the author declared that it does.
func TestAnEmptyWindowEndsTheWalkWhenDeclared(t *testing.T) {
	p := NewOffsetLimitPaginator(olEmptyPageConfig(10))
	p.Init()
	res, err := p.Next(Page{Items: olItems(0), Index: 1})
	require.NoError(t, err)
	assert.Equal(t, Exhausted, res, "endsOnEmptyPage says a window of nothing is the end")
}

// An empty window can NEVER be MorePages, whichever stop rule is declared: the advance is the item count,
// so a window of nothing cannot move and a walk that continued would reread the same window forever.
//
// Under the total rule the honest answer is not Exhausted either -- the declared total says items remain —-
// so it is the contradiction, which is never reported as absence.
func TestAnEmptyWindowUnderADeclaredTotalIsAContradictionAndNeverAbsence(t *testing.T) {
	p := NewOffsetLimitPaginator(olTotalConfig("total", 10))
	p.Init()
	res, err := p.Next(Page{Body: []byte(`{"total":500}`), Items: olItems(0), Index: 1})

	require.Error(t, err)
	assert.Equal(t, Indeterminate, res, "absence here would make the reconciler create a duplicate")
	assert.True(t, IsContradictedTotal(err), "got %T: %v", err, err)
	assert.False(t, IsDeclarationError(err),
		"a server that caps its offset window produces this with a correct declaration, so it must not be "+
			"reported as clearsBy spec")
	assert.Contains(t, err.Error(), "NOT a conclusion that the resource is absent")
}

// The declared total is compared against ITEMS READ, so it ends the walk at the right window.
func TestADeclaredTotalEndsTheWalkWhenTheItemsReadReachIt(t *testing.T) {
	p := NewOffsetLimitPaginator(olTotalConfig("meta.total", 10))
	p.Init()

	res, err := p.Next(Page{Body: []byte(`{"meta":{"total":150}}`), Items: olItems(100), Index: 0})
	require.NoError(t, err)
	require.Equal(t, MorePages, res, "100 of 150 read: the collection continues")
	assert.Equal(t, "100", offsetSent(t, p))

	res, err = p.Next(Page{Body: []byte(`{"meta":{"total":150}}`), Items: olItems(50), Index: 1})
	require.NoError(t, err)
	assert.Equal(t, Exhausted, res, "150 of 150 read")
}

// A per-page count and an honest total are the same response. The equality is PROBED with one more
// window rather than believed -- and when the probe brings items back, the contradiction is reported.
func TestATotalEqualToTheFirstWindowIsProbedRatherThanBelieved(t *testing.T) {
	p := NewOffsetLimitPaginator(olTotalConfig("count", 10))
	p.Init()

	res, err := p.Next(Page{Body: []byte(`{"count":50}`), Items: olItems(50), Index: 0})
	require.NoError(t, err)
	require.Equal(t, MorePages, res, "a total equal to the first window's item count is ambiguous, so probe")
	assert.Equal(t, "50", offsetSent(t, p))

	res, err = p.Next(Page{Body: []byte(`{"count":50}`), Items: olItems(50), Index: 1})
	require.Error(t, err)
	assert.Equal(t, Indeterminate, res)
	assert.True(t, IsContradictedTotal(err), "got %T: %v", err, err)
	assert.Contains(t, err.Error(), "per-page count")
}

// REGRESSION, and the reason the probe is not keyed on the first window. A server that CLAMPS makes the
// per-page count invisible on window one: a per-page count of 50 against a clamped first window of 30
// reads 30 < 50 and the walk continues, and the SECOND window of 50 then reaches 80 >= 50. Keyed on the
// first window only, that reported Exhausted with the collection barely begun -- the exact silent miss
// this strategy exists to prevent, reintroduced through the stop rule instead of the advance.
func TestAClampedFirstWindowDoesNotHideAPerPageCount(t *testing.T) {
	p := NewOffsetLimitPaginator(olTotalConfig("count", 10))
	p.Init()

	res, err := p.Next(Page{Body: []byte(`{"count":50}`), Items: olItems(30), Index: 0})
	require.NoError(t, err)
	require.Equal(t, MorePages, res, "30 read against a declared 50: the walk continues")
	assert.Equal(t, "30", offsetSent(t, p), "and it advances by the clamped 30, not by the declared limit")

	// 80 items read against a declared total of 50. A single window just met the whole declared total,
	// which is what a per-page count looks like, so this must probe rather than conclude.
	res, err = p.Next(Page{Body: []byte(`{"count":50}`), Items: olItems(50), Index: 1})
	require.NoError(t, err)
	require.Equal(t, MorePages, res, "a window that alone met the declared total must be probed at ANY index")

	res, err = p.Next(Page{Body: []byte(`{"count":50}`), Items: olItems(50), Index: 2})
	require.Error(t, err)
	assert.Equal(t, Indeterminate, res)
	assert.True(t, IsContradictedTotal(err), "got %T: %v", err, err)
}

// The other arm of the probe, and the control that makes the arm above mean something: when the probe
// window comes back EMPTY the total was honest and the collection really did end.
func TestAProbeWindowThatComesBackEmptyConfirmsTheTotal(t *testing.T) {
	p := NewOffsetLimitPaginator(olTotalConfig("count", 10))
	p.Init()

	res, err := p.Next(Page{Body: []byte(`{"count":50}`), Items: olItems(50), Index: 0})
	require.NoError(t, err)
	require.Equal(t, MorePages, res)

	res, err = p.Next(Page{Body: []byte(`{"count":50}`), Items: olItems(0), Index: 1})
	require.NoError(t, err)
	assert.Equal(t, Exhausted, res)
}

// A declared signal that cannot be read is Indeterminate, never an ending.
func TestADeclaredTotalAbsentFromTheResponseIsIndeterminate(t *testing.T) {
	p := NewOffsetLimitPaginator(olTotalConfig("meta.total", 10))
	p.Init()
	res, err := p.Next(Page{Body: []byte(`{"meta":{}}`), Items: olItems(10), Index: 0})
	require.Error(t, err)
	assert.Equal(t, Indeterminate, res)
	assert.Contains(t, err.Error(), "not a conclusion that the collection ended")
}

// Exhausting the author's bound is its own outcome. It is NEVER absence.
func TestExhaustingMaxPagesIsIndeterminateAndSaysSo(t *testing.T) {
	p := NewOffsetLimitPaginator(olEmptyPageConfig(2))
	p.Init()
	_, err := p.Next(Page{Items: olItems(10), Index: 0})
	require.NoError(t, err)

	res, err := p.Next(Page{Items: olItems(10), Index: 1})
	require.Error(t, err)
	assert.Equal(t, Indeterminate, res)
	assert.Contains(t, err.Error(), "maxPages=2")
	assert.Contains(t, err.Error(), "NOT a conclusion that the resource is absent")
}

// When the bound cuts the walk off before the PROBE could resolve, say both: raising maxPages must not be
// the first of two debugging rounds for one defect.
func TestTheBoundAndTheUnresolvedProbeAreReportedTogether(t *testing.T) {
	p := NewOffsetLimitPaginator(olTotalConfig("count", 1))
	p.Init()
	res, err := p.Next(Page{Body: []byte(`{"count":50}`), Items: olItems(50), Index: 0})
	require.Error(t, err)
	assert.Equal(t, Indeterminate, res)
	assert.Contains(t, err.Error(), "maxPages=1")
	assert.Contains(t, err.Error(), "per-page count")
}

// The request: offset and limit go where the author said, and only "query" is supported.
func TestTheWindowIsSentAsDeclared(t *testing.T) {
	cfg := olEmptyPageConfig(10)
	cfg.Request.OffsetPath = "$skip"
	cfg.Request.LimitPath = "$top"
	p := NewOffsetLimitPaginator(cfg)
	p.Init()

	req := httptest.NewRequest(http.MethodGet, "https://api.invalid/things", nil)
	require.NoError(t, p.UpdateRequest(req))
	assert.Equal(t, "0", req.URL.Query().Get("$skip"))
	assert.Equal(t, "100", req.URL.Query().Get("$top"))
}

func TestANonQueryOffsetIsRefused(t *testing.T) {
	cfg := olEmptyPageConfig(10)
	cfg.Request.OffsetIn = "path"
	p := NewOffsetLimitPaginator(cfg)
	p.Init()
	req := httptest.NewRequest(http.MethodGet, "https://api.invalid/things", nil)
	err := p.UpdateRequest(req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `only "query" is supported`)
}

// Every factory refusal, each asserted to be a DeclarationError so a consumer reports clearsBy: spec.
func TestTheFactoryRefusesAnUnwalkableDeclaration(t *testing.T) {
	both := olEmptyPageConfig(10)
	both.Response.Body = &getter.OffsetLimitBodySignal{TotalItemsPath: "total"}

	noRule := olEmptyPageConfig(10)
	noRule.Response = &getter.OffsetLimitResponse{}

	emptyPath := olTotalConfig("", 10)
	noOffsetPath := olEmptyPageConfig(10)
	noOffsetPath.Request.OffsetPath = ""
	negativeStart := olEmptyPageConfig(10)
	negativeStart.Request.StartOffset = -1

	for _, tc := range []struct {
		name   string
		config *getter.Pagination
		want   string
	}{
		{"block missing", &getter.Pagination{Type: "offsetLimit"}, "offsetLimit config block is missing"},
		{"pageNumber also set", &getter.Pagination{Type: "offsetLimit", OffsetLimit: olEmptyPageConfig(10), PageNumber: &getter.PageNumberConfig{}}, "'pageNumber' config block is also set"},
		{"continuationToken also set", &getter.Pagination{Type: "offsetLimit", OffsetLimit: olEmptyPageConfig(10), ContinuationToken: &getter.ContinuationTokenConfig{}}, "'continuationToken' config block is also set"},
		{"maxPages unset", &getter.Pagination{Type: "offsetLimit", OffsetLimit: olEmptyPageConfig(0)}, "maxPages is not set"},
		{"maxPages above the ceiling", &getter.Pagination{Type: "offsetLimit", OffsetLimit: olEmptyPageConfig(MaxFindByPages + 1)}, fmt.Sprintf("exceeds the hard findby ceiling of %d", MaxFindByPages)},
		{"no stop rule", &getter.Pagination{Type: "offsetLimit", OffsetLimit: noRule}, "no stop rule is declared"},
		{"both stop rules", &getter.Pagination{Type: "offsetLimit", OffsetLimit: both}, "exactly one stop rule"},
		{"body without totalItemsPath", &getter.Pagination{Type: "offsetLimit", OffsetLimit: emptyPath}, "no totalItemsPath"},
		{"no offsetPath", &getter.Pagination{Type: "offsetLimit", OffsetLimit: noOffsetPath}, "request.offsetPath is empty"},
		{"negative startOffset", &getter.Pagination{Type: "offsetLimit", OffsetLimit: negativeStart}, "cannot start before the"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pg, err := NewPaginator(tc.config)
			require.Error(t, err)
			assert.Nil(t, pg)
			assert.Contains(t, err.Error(), tc.want)
			var de *DeclarationError
			assert.True(t, errors.As(err, &de), "every factory refusal reads nothing but the declaration, so it "+
				"must be a DeclarationError and report clearsBy: spec; got %T", err)
		})
	}
}

// NEGATIVE CONTROL for the table above: a declaration that IS walkable is accepted. Without this every
// row would pass against a factory that refused everything.
func TestTheFactoryAcceptsBothWalkableDeclarations(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config *getter.OffsetLimitConfig
	}{
		{"endsOnEmptyPage", olEmptyPageConfig(10)},
		{"totalItemsPath", olTotalConfig("total", 10)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pg, err := NewPaginator(&getter.Pagination{Type: "offsetLimit", OffsetLimit: tc.config})
			require.NoError(t, err)
			require.NotNil(t, pg)
		})
	}
}
