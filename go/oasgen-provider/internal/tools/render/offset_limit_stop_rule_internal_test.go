package render

import (
	"testing"

	"github.com/stretchr/testify/assert"

	definitionv1alpha1 "github.com/krateo-platformops/oasgen-provider/apis/restdefinitions/v1alpha1"
)

// offsetLimitWithoutStopRule must report BOTH failing shapes, which is the one thing that makes it
// different from its pageNumber sibling: neither stop rule declared, and both declared. A predicate
// written as "no body and not endsOnEmptyPage" would pass every test that only tries the empty case.
func TestOffsetLimitWithoutStopRuleCountsNeitherAndBoth(t *testing.T) {
	body := &definitionv1alpha1.OffsetLimitBodySignal{TotalItemsPath: "total"}
	ol := func(r *definitionv1alpha1.OffsetLimitResponse) *definitionv1alpha1.Pagination {
		return &definitionv1alpha1.Pagination{
			Type:        "offsetLimit",
			OffsetLimit: &definitionv1alpha1.OffsetLimitConfig{Response: r},
		}
	}

	for _, tc := range []struct {
		name string
		in   *definitionv1alpha1.Pagination
		want bool
	}{
		{"nil pagination", nil, false},
		{"another strategy is not ours to judge", &definitionv1alpha1.Pagination{Type: "pageNumber"}, false},
		{"block missing entirely", &definitionv1alpha1.Pagination{Type: "offsetLimit"}, true},
		{"response missing", ol(nil), true},
		{"NEITHER rule", ol(&definitionv1alpha1.OffsetLimitResponse{}), true},
		{"BOTH rules", ol(&definitionv1alpha1.OffsetLimitResponse{Body: body, EndsOnEmptyPage: true}), true},
		{"body only -- walkable", ol(&definitionv1alpha1.OffsetLimitResponse{Body: body}), false},
		{"endsOnEmptyPage only -- walkable", ol(&definitionv1alpha1.OffsetLimitResponse{EndsOnEmptyPage: true}), false},
		// endsOnEmptyPage: false is not a declaration, so with no body this is the "neither" case. The
		// removed CEL rule said the same with `has(self.endsOnEmptyPage) && self.endsOnEmptyPage`.
		{"endsOnEmptyPage explicitly false is not a rule", ol(&definitionv1alpha1.OffsetLimitResponse{EndsOnEmptyPage: false}), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, offsetLimitWithoutStopRule(tc.in))
		})
	}
}
