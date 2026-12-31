package restResources

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	"github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client/apiaction"
	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// noMatch is the error the client returns for a findby that listed successfully and matched nothing.
func noMatch() error {
	return &restclient.StatusError{
		StatusCode:  http.StatusNotFound,
		Inner:       fmt.Errorf("item not found after checking all %d page(s)", 1),
		Synthesised: true,
	}
}

func withBlock() *getter.Resource {
	return &getter.Resource{AbsenceIsAuthoritative: &getter.AbsenceIsAuthoritative{MatchFieldsAreImmutable: true}}
}

// THE COMPATIBILITY ASSERTION (issue 987): a kind WITHOUT the block keeps the error, with the same message.
// The message is asserted, not just err != nil, because an error of a different meaning is a behaviour change.
func TestFindbyNoMatchWithoutTheBlockKeepsTheErrorAndItsMessage(t *testing.T) {
	for name, res := range map[string]*getter.Resource{
		"nil resource": nil,
		"empty":        {},
		"other fields": {Identifiers: []string{"name"}},
		"block is nil": {AbsenceIsAuthoritative: nil},
	} {
		t.Run(name, func(t *testing.T) {
			exists, err := existenceAnswer(logging.NewNopLogger(), res, apiaction.FindBy, noMatch())
			require.Error(t, err)
			assert.False(t, exists)
			assert.Equal(t, fmt.Errorf(existenceNoMatchFormat, apiaction.FindBy, noMatch()).Error(), err.Error())
		})
	}
}

func TestFindbyNoMatchWithTheBlockIsAnAbsentAnswer(t *testing.T) {
	t.Attr("okf-feature", "absence-declarations")
	exists, err := existenceAnswer(logging.NewNopLogger(), withBlock(), apiaction.FindBy, noMatch())
	assert.NoError(t, err)
	assert.False(t, exists)
}

// Only a successful no-match is covered. Each of these must behave identically with and without the block.
func TestTheBlockDoesNotTouchAnythingThatIsNotASuccessfulNoMatch(t *testing.T) {
	t.Attr("okf-feature", "absence-declarations")
	cases := map[string]error{
		"5xx":       &restclient.StatusError{StatusCode: http.StatusServiceUnavailable, Inner: errors.New("unavailable")},
		"transport": errors.New("dial tcp: connection refused"),
		"401":       &restclient.StatusError{StatusCode: http.StatusUnauthorized, Inner: errors.New("unauthorized")},
		"403":       &restclient.StatusError{StatusCode: http.StatusForbidden, Inner: errors.New("forbidden")},
	}
	for name, callErr := range cases {
		t.Run(name, func(t *testing.T) {
			wantExists, wantErr := existenceAnswer(logging.NewNopLogger(), &getter.Resource{}, apiaction.FindBy, callErr)
			require.Error(t, wantErr, "baseline: this must be an error without the block")
			gotExists, gotErr := existenceAnswer(logging.NewNopLogger(), withBlock(), apiaction.FindBy, callErr)
			require.Error(t, gotErr, "the block turned a failure into an answer")
			assert.Equal(t, wantExists, gotExists)
			assert.Equal(t, wantErr.Error(), gotErr.Error())
		})
	}
}

// A vendor 404 and a hit are definite answers regardless of the block.
func TestDefiniteAnswersAreUnchangedByTheBlock(t *testing.T) {
	vendor404 := &restclient.StatusError{StatusCode: http.StatusNotFound, Inner: errors.New("not found")}
	for _, res := range []*getter.Resource{{}, withBlock()} {
		exists, err := existenceAnswer(logging.NewNopLogger(), res, apiaction.Get, vendor404)
		assert.NoError(t, err)
		assert.False(t, exists)
		exists, err = existenceAnswer(logging.NewNopLogger(), res, apiaction.Get, nil)
		assert.NoError(t, err)
		assert.True(t, exists)
	}
}

// An async operation in flight is refused through the real Exists, with the block set, before any read.
func TestAsyncInFlightStillRefusesWithTheBlock(t *testing.T) {
	info := &getter.Info{Resource: *withBlock()}
	h := existsHandler(stubGetter{info: info})
	u := crWithKind("Thing")
	u.SetAnnotations(map[string]string{
		annotationAsyncOperationID:     "op-1",
		annotationAsyncOperationAction: "create",
	})
	exists, err := h.Exists(context.Background(), u)
	require.Error(t, err)
	assert.False(t, exists)
	assert.Contains(t, err.Error(), "in flight")
}
