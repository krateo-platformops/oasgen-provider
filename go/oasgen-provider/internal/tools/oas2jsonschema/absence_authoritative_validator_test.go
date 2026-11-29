package oas2jsonschema

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestValidateAbsenceIsAuthoritative pins each refusal (issue 987), the accepted case, and -- the
// assertion that matters most -- that a resource WITHOUT the block is never touched, whatever its findby
// looks like.
//
// The "unaffected" arms use exactly the shapes the refusals reject. A validator that ran its checks
// before looking at the opt-in would refuse every existing single-page OR findby, which is nearly all of
// them; those arms are what would fail.
func TestValidateAbsenceIsAuthoritative(t *testing.T) {
	findBy := func(policy string, paginated bool) Verb {
		return Verb{Action: "findby", Method: "GET", Path: "/x", IdentifiersMatchPolicy: policy, HasPagination: paginated}
	}
	rc := func(optIn bool, verbs ...Verb) *ResourceConfig {
		return &ResourceConfig{Verbs: verbs, AbsenceIsAuthoritative: optIn}
	}

	complete := func(verbs ...Verb) *ResourceConfig {
		return &ResourceConfig{Verbs: verbs, AbsenceIsAuthoritative: true, LookupIsComplete: true}
	}

	cases := []struct {
		name string
		rc   *ResourceConfig
		// wantInMsg is every fragment the message must carry: the refusal has to say WHICH condition
		// failed, not just that one did.
		wantInMsg []string
		// wantNotInMsg guards against a refusal blaming a condition that actually held.
		wantNotInMsg []string
	}{
		{
			name: "opted in, paginated, AND: accepted",
			rc:   rc(true, findBy("AND", true)),
		},
		{
			name:         "opted in, findby carries no pagination: refused naming pagination only",
			rc:           rc(true, findBy("AND", false)),
			wantInMsg:    []string{"absenceIsAuthoritative refused", "declares no pagination", "SINGLE PAGE"},
			wantNotInMsg: []string{"identifiersMatchPolicy"},
		},
		{
			name:         "no pagination, no lookupIsComplete: refused naming BOTH remedies",
			rc:           rc(true, findBy("AND", false)),
			wantInMsg:    []string{"declare pagination on the findby", "set absenceIsAuthoritative.lookupIsComplete: true"},
			wantNotInMsg: []string{"identifiersMatchPolicy"},
		},
		{
			name: "no pagination + lookupIsComplete: accepted",
			rc:   complete(findBy("AND", false)),
		},
		{
			name: "pagination + lookupIsComplete: accepted",
			rc:   complete(findBy("AND", true)),
		},
		{
			name:         "lookupIsComplete does NOT bypass the policy refusal (policy OR)",
			rc:           complete(findBy("OR", false)),
			wantInMsg:    []string{"identifiersMatchPolicy is OR"},
			wantNotInMsg: []string{"no pagination"},
		},
		{
			name:         "lookupIsComplete does NOT bypass the policy refusal (policy unset)",
			rc:           complete(findBy("", false)),
			wantInMsg:    []string{"identifiersMatchPolicy is unset, which defaults to OR"},
			wantNotInMsg: []string{"no pagination"},
		},
		{
			name: "lookupIsComplete does NOT bypass the observeApiRef refusal",
			rc: &ResourceConfig{Verbs: []Verb{findBy("AND", false)}, AbsenceIsAuthoritative: true,
				LookupIsComplete: true, ObserveDelegated: true},
			wantInMsg: []string{"observeApiRef is set"},
		},
		{
			name:         "opted in, policy OR: refused naming the policy only",
			rc:           rc(true, findBy("OR", true)),
			wantInMsg:    []string{"identifiersMatchPolicy is OR", "ONE identifier"},
			wantNotInMsg: []string{"no pagination"},
		},
		{
			name:         "opted in, policy unset: refused, and says unset defaults to OR",
			rc:           rc(true, findBy("", true)),
			wantInMsg:    []string{"identifiersMatchPolicy is unset, which defaults to OR"},
			wantNotInMsg: []string{"no pagination"},
		},
		{
			name:      "opted in, both conditions fail: both are named",
			rc:        rc(true, findBy("OR", false)),
			wantInMsg: []string{"declares no pagination", "identifiersMatchPolicy is OR"},
		},
		{
			name:      "opted in, no findby verb at all: refused rather than silently inert",
			rc:        rc(true, Verb{Action: "get", Method: "GET", Path: "/x/{id}"}),
			wantInMsg: []string{"declares no findby verb", "would do nothing"},
		},
		{
			name: "pagination on a non-findby verb does not satisfy the findby",
			rc: rc(true,
				Verb{Action: "get", Method: "GET", Path: "/x/{id}", HasPagination: true},
				findBy("AND", false)),
			wantInMsg: []string{"declares no pagination"},
		},

		{
			name: "opted in on an observeApiRef kind whose findby would pass: refused naming observeApiRef only",
			rc: &ResourceConfig{Verbs: []Verb{findBy("AND", true)}, AbsenceIsAuthoritative: true,
				ObserveDelegated: true},
			wantInMsg:    []string{"observeApiRef is set", "DELEGATED", "never runs"},
			wantNotInMsg: []string{"no pagination", "identifiersMatchPolicy", "no findby verb"},
		},
		{
			name: "observeApiRef and a failing findby: both are named",
			rc: &ResourceConfig{Verbs: []Verb{findBy("OR", true)}, AbsenceIsAuthoritative: true,
				ObserveDelegated: true},
			wantInMsg: []string{"observeApiRef is set", "identifiersMatchPolicy is OR"},
		},
		{
			name: "no block on an observeApiRef kind is still accepted: compatibility",
			rc: &ResourceConfig{Verbs: []Verb{findBy("OR", false)}, AbsenceIsAuthoritative: false,
				ObserveDelegated: true},
		},

		// COMPATIBILITY: no block, every shape the refusals reject, no error.
		{name: "no block, no pagination, OR", rc: rc(false, findBy("OR", false))},
		{name: "no block, no pagination, unset", rc: rc(false, findBy("", false))},
		{name: "no block, no findby", rc: rc(false, Verb{Action: "get", Method: "GET", Path: "/x/{id}"})},
		{name: "no block, no verbs", rc: rc(false)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := NewOASSchemaGenerator(nil, DefaultGeneratorConfig(), tc.rc).ValidateAbsenceIsAuthoritative()
			if len(tc.wantInMsg) == 0 {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, frag := range tc.wantInMsg {
				require.Contains(t, err.Error(), frag)
			}
			for _, frag := range tc.wantNotInMsg {
				require.NotContains(t, err.Error(), frag)
			}

			// Typed, with a code, so a caller can branch on it instead of matching prose.
			var sge SchemaGenerationError
			require.True(t, errors.As(err, &sge), "refusal must be a SchemaGenerationError")
			require.Equal(t, CodeAbsenceIsAuthoritativeRefused, sge.Code)
		})
	}
}
