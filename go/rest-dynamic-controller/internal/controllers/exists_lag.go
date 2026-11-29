package restResources

import (
	"time"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	ucontroller "github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	"github.com/krateo-platformops/unstructured-runtime/pkg/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// DefaultMaxListingLag is how long a findby no-match is treated as "the listing may still catch up" when the
// RestDefinition does not set maxListingLag.
//
// THE QUANTITY IS LISTING-VISIBILITY LAG: how long a vendor may take to make an object it has just created
// appear in a listing. It is not failure timing. An earlier sizing from the 4 second - 62 minute range of
// connection resets was wrong for exactly that reason: those are drops on creates that were REFUSED, where
// nothing was created and no lag was in play (issue 901).
//
// THIRTY MINUTES, AND LONG ON PURPOSE. The two errors are not symmetric:
//
//	too SHORT  a delete inside the real lag releases the finalizer on a resource whose vendor object MAY
//	           EXIST but is not yet listable -> an ORPHAN (data loss)
//	too LONG   the delete stays blocked (measured: over 300 s in a controlled arm, 58 minutes on a real
//	           cluster) -> an annoyance
//
// So the default sits well under the 58 minutes observed (a delete is never blocked for longer than this
// plus one resync) while being ten resyncs at the 3 minute default and orders of magnitude above the
// seconds-to-minutes lag eventually-consistent APIs are known to show. A vendor with more lag sets the field.
//
// A DURATION, NOT A COUNT, and deliberately not the shape of maxDriftRepeats or maxDispatchObserveMisses:
// a pass count is whatever the pass rate makes it (a watch event, a restart's relist or a changed resync
// interval all move it), which is the defect issue 947 is open against.
const DefaultMaxListingLag = 30 * time.Minute

// maxListingLagFor resolves the effective bound for a kind: the RestDefinition's maxListingLag when it is a
// positive-or-zero Go duration, DefaultMaxListingLag when unset or unparsable. An unparsable value is
// refused by the CRD's pattern, so the fallback is for definitions read from somewhere that skipped
// admission; it errs LONG, the safe direction.
func maxListingLagFor(res getter.Resource) time.Duration {
	if res.MaxListingLag == "" {
		return DefaultMaxListingLag
	}
	d, err := time.ParseDuration(res.MaxListingLag)
	if err != nil || d < 0 {
		return DefaultMaxListingLag
	}
	return d
}

// listingLagElapsed reports how long ago the create that left this object's outcome unknown was dispatched,
// and whether that is longer than lag.
//
// THE START IS krateo.io/external-create-pending, an existing stamp, and no new state is written. The
// runtime writes it before every create attempt and a stranded create leaves it frozen (measured
// "unchanged" across four real strands), so now - pending is the time since the last create whose
// outcome was never recorded.
//
// ONLY WHILE THE CREATE IS INCOMPLETE (pending is the newest marker). If the create has since been
// recorded as succeeded, failed or not-requested there is no unknown outcome for a lag to bound, and a
// no-match there keeps today's error. A missing or unparsable stamp also reports not-over: with no start
// there is no elapsed time, and the safe answer is to keep waiting.
func listingLagElapsed(mg *unstructured.Unstructured, lag time.Duration, now time.Time) (time.Duration, bool) {
	if !meta.ExternalCreateIncomplete(mg) {
		return 0, false
	}
	pending := meta.GetExternalCreatePending(mg)
	if pending.IsZero() {
		return 0, false
	}
	age := now.Sub(pending)
	return age, age > lag
}

// escalateNoMatchAfterLag returns err unchanged while the listing may still catch up, and err declared
// UNANSWERABLE once more than the kind's maxListingLag has passed since the create was dispatched.
//
// STILL AN ERROR, NEVER (false, nil): absence would license a re-create, which is the duplicate this path
// exists to prevent. Only WHICH error changes. Declared unanswerable, the runtime releases the finalizer on a
// delete (keeping the external object) and, for a live object, reports the message naming both ways out.
//
// The unanswerable contract lists "a list that succeeded and matched nothing" among causes that must not be
// marked, because a check that can still answer must not release a finalizer. That is the reason this is
// bounded rather than immediate: past the vendor's own stated lag the listing is no longer expected to
// answer, and the cost of being wrong is a kept external object, which the message tells the operator how
// to find.
func escalateNoMatchAfterLag(mg *unstructured.Unstructured, res getter.Resource, err error, now time.Time) error {
	if _, over := listingLagElapsed(mg, maxListingLagFor(res), now); !over {
		return err
	}
	return ucontroller.ExistenceUnanswerable(err)
}
