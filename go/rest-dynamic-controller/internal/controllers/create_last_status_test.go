package restResources

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	restclient "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/client"
	ucontroller "github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	runtimecondition "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
)

// runtimeUnanswerableMessage reproduces, in shape, what unstructured-runtime v1.39.0 worker.go:930-934 does
// with the error Exists returns: wrap it behind a fixed sentence and write it as the Ready condition.
// ASSERTIONS ARE ON THAT CONDITION'S MESSAGE, the operator's channel, not on our helper's return value.
func runtimeUnanswerableMessage(t *testing.T, mg *unstructured.Unstructured, existsErr error) string {
	t.Helper()
	require.True(t, ucontroller.IsExistenceUnanswerable(existsErr),
		"SETUP: the error handed to the runtime lost its unanswerable marker, so this is no longer the path under test")
	wrapped := fmt.Errorf("cannot determine creation result, and never will: the existence check can never answer for this object: %w", existsErr)
	require.NoError(t, unstructuredtools.SetConditions(mg, runtimecondition.CreateOutcomeUnknown(wrapped.Error())))
	for _, c := range unstructuredtools.GetConditions(mg) {
		if c.Type == runtimecondition.TypeReady {
			return c.Message
		}
	}
	t.Fatal("SETUP: the runtime-shaped write left no Ready condition")
	return ""
}

func unanswerableErr() error {
	return ucontroller.ExistenceUnanswerable(errors.New("existence check: the get path needs {id}"))
}

// TestTheFailedCreatesStatusSurvivesTheRecoveryOverwrite performs the overwriting sequence: the create fails
// with 409 and records it; the runtime then RE-FETCHES the object (as it does each pass) and writes its own
// CreateOutcomeUnknown message, twice, over whatever was there. The code must be readable after both.
func TestTheFailedCreatesStatusSurvivesTheRecoveryOverwrite(t *testing.T) {
	mg := driftMG(1, nil)
	h, dyn := observeAuthzHandler(t, mg)
	ctx := context.Background()

	failure := &restclient.StatusError{StatusCode: http.StatusConflict}
	code := externalStatusCode(nil, failure)
	require.Equal(t, 409, code, "SETUP: the status did not come off the StatusError")
	h.recordCreateAttemptStatus(ctx, mg, code, logging.NewNopLogger())

	for pass := 1; pass <= 2; pass++ {
		// A fresh read from the server, not our in-memory copy: only persisted state counts.
		fetched, err := dyn.Resource(widgetGVR).Namespace("default").Get(ctx, "w1", metav1.GetOptions{})
		require.NoError(t, err, "SETUP: the CR is not readable back")
		require.Equal(t, "409", fetched.GetAnnotations()[annotationCreateLastStatus],
			"SUBJECT: the status was not persisted by the failing create pass")

		msg := runtimeUnanswerableMessage(t, fetched, withLastCreateStatus(fetched, unanswerableErr()))
		require.Contains(t, msg, "HTTP 409",
			"SUBJECT: after the runtime's recovery message replaced the condition (pass %d) the failing attempt's status is unreadable", pass)
		require.Contains(t, msg, "cannot determine creation result, and never will",
			"SETUP: the runtime's own sentence is missing, so this is not the overwritten message")
	}
}

func TestAnAbsentStatusIsNotAZero(t *testing.T) {
	mg := driftMG(1, nil)
	h, dyn := observeAuthzHandler(t, mg)
	ctx := context.Background()

	// Nothing recorded: the message is exactly what it was, with no invented code.
	plain := withLastCreateStatus(mg, unanswerableErr())
	require.Equal(t, unanswerableErr().Error(), plain.Error(), "an unrecorded CR's error must be untouched")

	// A transport failure: externalStatusCode answers 0, and the CR must say "no status", never "0".
	code := externalStatusCode(nil, errors.New("dial tcp: connection refused"))
	require.Equal(t, 0, code, "SETUP: a transport error unexpectedly yielded a status")
	h.recordCreateAttemptStatus(ctx, mg, code, logging.NewNopLogger())
	fetched, err := dyn.Resource(widgetGVR).Namespace("default").Get(ctx, "w1", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, createLastStatusNone, fetched.GetAnnotations()[annotationCreateLastStatus])

	msg := withLastCreateStatus(fetched, unanswerableErr()).Error()
	require.Contains(t, msg, "no HTTP status")
	require.NotContains(t, msg, "HTTP 0", "a zero was fabricated as a status code")
	require.NotContains(t, msg, "returned HTTP", "a code was claimed for an attempt that had none")
}

func TestTheMarkerSurvivesTheNote(t *testing.T) {
	mg := driftMG(1, map[string]string{annotationCreateLastStatus: "503"})
	for name, e := range map[string]error{
		"unanswerable": unanswerableErr(),
		"undetermined": ucontroller.ExistenceUndetermined(errors.New("async in flight")),
	} {
		got := withLastCreateStatus(mg, e)
		require.Contains(t, got.Error(), "HTTP 503", name)
		require.Equal(t, ucontroller.IsExistenceUnanswerable(e), ucontroller.IsExistenceUnanswerable(got),
			"%s: the note changed the runtime's unanswerable classification", name)
		require.Equal(t, ucontroller.IsExistenceUndetermined(e), ucontroller.IsExistenceUndetermined(got),
			"%s: the note changed the runtime's transient classification", name)
	}
	require.NoError(t, withLastCreateStatus(mg, nil), "a nil error must stay nil")
}

func TestGarbageInTheAnnotationIsNotCopiedIntoACondition(t *testing.T) {
	for _, v := range []string{"abc", "0", "-5", "409 <script>"} {
		mg := driftMG(1, map[string]string{annotationCreateLastStatus: v})
		require.Equal(t, unanswerableErr().Error(), withLastCreateStatus(mg, unanswerableErr()).Error(), "value %q", v)
	}
}

func TestASuccessfulCreateClearsTheRecordedStatus(t *testing.T) {
	mg := driftMG(1, map[string]string{annotationCreateLastStatus: "409"})
	h, dyn := observeAuthzHandler(t, mg)
	ctx := context.Background()
	h.clearCreateAttemptStatus(ctx, mg, logging.NewNopLogger())
	fetched, err := dyn.Resource(widgetGVR).Namespace("default").Get(ctx, "w1", metav1.GetOptions{})
	require.NoError(t, err)
	_, still := fetched.GetAnnotations()[annotationCreateLastStatus]
	require.False(t, still, "a stale status would annotate a later CreateOutcomeUnknown with an attempt that succeeded")
}

// TestExistsCarriesTheStatusOnEveryRefusal drives the real Exists wrapper, so the wiring (not just the
// helper) is asserted: with no swagger getter Exists refuses, and the refusal must carry the recorded status.
func TestExistsCarriesTheStatusOnEveryRefusal(t *testing.T) {
	mg := driftMG(1, map[string]string{annotationCreateLastStatus: "409"})
	h := &handler{logger: logging.NewNopLogger()}
	ok, err := h.Exists(context.Background(), mg)
	require.False(t, ok)
	require.Error(t, err, "SETUP: Exists with no getter was expected to refuse")
	require.Contains(t, err.Error(), "swagger info getter must be specified", "SETUP: not the refusal this test drives")
	require.Contains(t, err.Error(), "HTTP 409", "SUBJECT: Exists' own refusal does not carry the recorded status")
}

// TestTheCreatePathsActuallyCallTheRecorder asserts the CALL SITES, because every test above passes on a
// recorder nothing calls. Two sends can fail after the request leaves (the ordinary create and the
// dispatch), and the success path must clear. Source-level, like the exists.go census: reaching the sends
// behaviourally needs a served OAS document.
func TestTheCreatePathsActuallyCallTheRecorder(t *testing.T) {
	src, err := os.ReadFile("restResources.go")
	require.NoError(t, err, "SETUP: cannot read restResources.go")
	body := string(src)
	require.Equal(t, 2, strings.Count(body, "h.recordCreateAttemptStatus("),
		"SUBJECT: expected exactly one record call on the create failure path and one on the dispatch failure path")
	require.Equal(t, 1, strings.Count(body, "h.clearCreateAttemptStatus("),
		"SUBJECT: expected exactly one clear call on the create success path")
}
