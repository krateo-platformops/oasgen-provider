package restResources

import (
	"context"
	"errors"
	"fmt"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// statusWriteAttempts is the TOTAL number of status writes updateStatusRetrying issues for one logical
// write: the first, plus two refetch-and-rewrite retries.
//
// WHY THREE. A conflict means another writer landed between this pass's read and its write. Every retry
// here starts from a FRESH read, so losing again requires a second writer to land inside the few
// milliseconds of the refetch-to-write window; losing three times running is a sustained writer, not a
// race, and hammering the apiserver against it only adds load. Past the bound the conflict is returned
// still wrapping tools.ErrStatusConflict, which the runtime treats as a prompt requeue (no ReconcileError,
// no retry budget spent), so giving up here costs one requeue, not a lost write. Two retries absorb the
// ordinary one-collision case with room for a second; more would only delay that requeue.
const statusWriteAttempts = 3

// statusReapply re-applies, onto a FRESHLY fetched object, the status the caller intended to write.
//
// READ THIS BEFORE ADDING A STATUS FIELD. The retry does NOT replay mg's status; it applies ONLY what a
// statusReapply names. A site that starts setting a new status field (anything beyond the conditions
// and keys it already lists) must add that field to its statusReapply, or the field is silently
// dropped whenever a write conflicts and is retried -- the first attempt will have looked fine.
type statusReapply func(fresh *unstructured.Unstructured) error

// updateStatusRetrying is tools.UpdateStatus plus a bounded refetch-and-rewrite on a status conflict.
// It is a drop-in: it returns what tools.UpdateStatus returns.
//
// WHY THE CALLER NAMES ITS INTENT (reapply). The dependency stopped re-submitting the caller's body on a
// 409 because that is last-writer-wins with a stale writer: the body was computed from a read the
// conflict just proved stale, so replaying it wiped what the newer write had recorded (status.managed,
// 57 children, measured). A retry that fixes the lost write must not reintroduce that. So the retry does
// NOT replay the caller's whole status, and it does not reuse the stale resourceVersion: it re-fetches
// the object and applies ONLY what the caller set -- its conditions, and the few handler-owned status
// fields it derived -- leaving every other field of the fresh status as the newer writer left it.
//
// The first attempt writes mg exactly as tools.UpdateStatus would. reapply is consulted only after a
// conflict.
//
// Keyed on errors.Is(err, tools.ErrStatusConflict), the dependency's own signal. Three sites deliberately
// do NOT come through here (stopOnEndpointRefusal, waitOnUnresolvedPath, stopOnAuthorizationDenied): they
// observe the conflict to defer a classification, so retrying it away would defeat them.
func (h *handler) updateStatusRetrying(ctx context.Context, mg *unstructured.Unstructured, reapply statusReapply) (*unstructured.Unstructured, error) {
	opts := tools.UpdateOptions{Pluralizer: h.pluralizer, DynamicClient: h.dynamicClient}

	updated, err := tools.UpdateStatus(ctx, mg, opts)
	if err == nil || !errors.Is(err, tools.ErrStatusConflict) {
		return updated, err
	}
	last := err

	// The generation the verdict was computed against, captured ONCE from the caller's object and never
	// re-taken from a refetch. If it were taken from the previous attempt's fresh object, a spec edit
	// landing between attempts 2 and 3 would slip through.
	baseline := mg.GetGeneration()

	gvr, gerr := h.pluralizer.GVKtoGVR(mg.GroupVersionKind())
	if gerr != nil {
		return updated, last
	}
	for attempt := 2; attempt <= statusWriteAttempts; attempt++ {
		if cerr := ctx.Err(); cerr != nil {
			return updated, last
		}
		fresh, ferr := h.dynamicClient.Resource(gvr).Namespace(mg.GetNamespace()).Get(ctx, mg.GetName(), metav1.GetOptions{})
		if ferr != nil {
			// Still wraps ErrStatusConflict, so the runtime defers rather than reporting a failure.
			return updated, fmt.Errorf("%w (refetching for retry %d failed: %v)", last, attempt, ferr)
		}
		// WHY STOP ON A MOVED GENERATION. mg's conditions were computed against the spec at `baseline`. If
		// the refetched object is at another generation, re-applying them would persist a Ready that
		// describes the OLD spec beside the NEWER generation, and nothing necessarily recomputes it: a spec
		// edit enqueues Update, not Observe. So the verdict is discarded and the next pass judges. The
		// signal is generation, not resourceVersion: a status write does not bump generation (only a spec
		// change does), whereas resourceVersion moves on any write, another controller's status write
		// included, and would refuse a retry whose verdict is still valid. Still wraps ErrStatusConflict,
		// so the runtime defers instead of reading this as a failure.
		if fg := fresh.GetGeneration(); fg != baseline {
			h.logger.Info("status write abandoned: the object's generation moved since the verdict was computed; "+
				"discarding the verdict, the next pass will judge",
				"kind", mg.GetKind(), "name", mg.GetName(), "namespace", mg.GetNamespace(),
				"baselineGeneration", baseline, "observedGeneration", fg, "attempt", attempt)
			return updated, fmt.Errorf("%w (generation moved from %d to %d; not re-applying a verdict computed against the older spec)", last, baseline, fg)
		}
		if reapply != nil {
			if rerr := reapply(fresh); rerr != nil {
				return updated, fmt.Errorf("%w (re-applying the status onto the fresh object failed: %v)", last, rerr)
			}
		}
		updated, err = tools.UpdateStatus(ctx, fresh, opts)
		if err == nil || !errors.Is(err, tools.ErrStatusConflict) {
			return updated, err
		}
		last = err
	}
	return updated, last
}

// reapplyAll runs each re-application in order, stopping at the first error.
func reapplyAll(rs ...statusReapply) statusReapply {
	return func(fresh *unstructured.Unstructured) error {
		for _, r := range rs {
			if r == nil {
				continue
			}
			if err := r(fresh); err != nil {
				return err
			}
		}
		return nil
	}
}

// reapplyConditionTypes carries the conditions of the given TYPES, as mg holds them NOW, onto the fresh
// object. Called at the call site after the caller has set its conditions, so it snapshots exactly what
// the caller intended; conditions of any other type on the fresh object are left as they are.
func reapplyConditionTypes(mg *unstructured.Unstructured, types ...string) statusReapply {
	var want []metav1.Condition
	for _, c := range unstructuredtools.GetConditions(mg) {
		for _, t := range types {
			if c.Type == t {
				want = append(want, c)
			}
		}
	}
	return func(fresh *unstructured.Unstructured) error {
		if len(want) == 0 {
			return nil
		}
		return unstructuredtools.SetConditions(fresh, want...)
	}
}

// reapplyStatusKeys carries the named top-level status fields, as mg holds them NOW, onto the fresh
// object. A key absent from mg is not touched on the fresh object.
func reapplyStatusKeys(mg *unstructured.Unstructured, keys ...string) statusReapply {
	vals := map[string]interface{}{}
	for _, k := range keys {
		if v, found, _ := unstructured.NestedFieldCopy(mg.Object, "status", k); found {
			vals[k] = v
		}
	}
	return func(fresh *unstructured.Unstructured) error {
		for k, v := range vals {
			if err := unstructured.SetNestedField(fresh.Object, v, "status", k); err != nil {
				return err
			}
		}
		return nil
	}
}

// reapplyDigestCompareAndSet carries the resolver digest onto the fresh object ONLY IF the fresh object
// still holds the value the decision to write was based on.
//
// THE UNCONDITIONAL VERSION OF THIS WAS A LOST-WRITE BUG, and a consumer found it by walking the
// interleaving rather than by reading the code -- including the code I had quoted to argue it could not
// happen. The argument was that a computed digest is written by only two paths, that the write is
// resourceVersion-checked, and that the retry re-applies "only its own status pieces". All three are
// true. The conclusion was false, because the digest IS one of those pieces: reapplyStatusKeys captures
// it from the stale object and SetNestedFields it onto the fresh one with no comparison. So an operator
// who writes the field by hand to force a push, in the window between a failed status write and its
// refetch, has that push silently reverted.
//
// MEASURED: with a fake API writing the push itself 0-46ms after the controller's GET, 11 of 240 pushes
// were lost; without that trick, 0 of 240. So the window is real and narrow -- a hand-pushing operator
// will essentially never hit it, an automated pusher will. It is a correctness hole rather than a
// user-facing bug today, which is why it is fixed by a guard and not by a redesign.
//
// `basis` is what the field held when the verdict was taken, NOT what it holds now: by the time the
// write is assembled the caller has already set the new value on mg. An empty basis is a real value --
// the bootstrap case, where the field was absent -- so it is compared, not treated as "no opinion".
func reapplyDigestCompareAndSet(basis, want string) statusReapply {
	return func(fresh *unstructured.Unstructured) error {
		if recordedResolverDigest(fresh) != basis {
			// Something else wrote this field since the verdict was taken. Whatever it wrote is newer
			// than what this pass decided, so it stands; the next Observe reaches a verdict about it.
			return nil
		}
		if want == "" {
			return nil
		}
		return unstructured.SetNestedField(fresh.Object, want, "status", statusResolvedResolversDigest)
	}
}

// reapplyResponseStatus re-derives, on the fresh object, the status that a create or update response
// supplied: it clears the handler-owned fields first (exactly as the first attempt did, so an identifier
// the response no longer carries is not left behind from the fresh object) and then populates them from
// the response body. A nil body means the first attempt kept the existing status, so nothing is applied.
func reapplyResponseStatus(clientInfo *getter.Info, body map[string]interface{}) statusReapply {
	return func(fresh *unstructured.Unstructured) error {
		if body == nil {
			return nil
		}
		clearStatusFields(fresh)
		return populateStatusFields(clientInfo, fresh, body)
	}
}
