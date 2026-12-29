package main

import (
	"context"
	"errors"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestTheAuditQueueIsFlushedBeforeExitOnALostLease is the test observability's result cites for the
// exit-on-a-lost-lease case ("shown by your test, not by ours"). It does NOT speak to a panic in a
// worker, which bypasses every deferred and explicit path alike and stands as a named open point.
//
// IT ASSERTS THE CALL SITE, NOT ONLY THE HELPER. A bounded flush that works perfectly and is never
// reached on the exit path is the exact defect this change fixes, and a behavioural test of the
// helper alone passes just as happily with the call removed. os.Exit cannot be exercised in-process,
// so the branch is read from the source; the behavioural half below proves the thing being called
// does its job.
func TestTheAuditQueueIsFlushedBeforeExitOnALostLease(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("reading main.go: %v", err)
	}

	// Locate the branch that handles a non-nil return from controller.Run. After the workers start,
	// ErrOwnershipLost is the only error Run can return, so this branch IS the lost-lease path.
	branch := regexp.MustCompile(`(?s)err = controller\.Run\(.*?\n\t\}`).Find(src)
	if branch == nil {
		t.Fatal("could not find the `err = controller.Run(...)` error branch in main.go; " +
			"if the call was restructured, re-point this test rather than deleting it")
	}

	flush := strings.Index(string(branch), "flushAudit()")
	exit := strings.Index(string(branch), "os.Exit(1)")

	if flush == -1 {
		t.Error("the controller.Run error branch does not call flushAudit(): every queued audit " +
			"record is discarded on a lost lease, because os.Exit runs no deferred functions")
	}
	if exit == -1 {
		t.Fatal("the controller.Run error branch no longer calls os.Exit(1); re-point this test")
	}
	if flush != -1 && flush > exit {
		t.Error("flushAudit() is called AFTER os.Exit(1) in the controller.Run error branch, " +
			"so it never runs: os.Exit does not return")
	}

	// The count of what could NOT be sent is only useful if it leaves the process. flushAudit makes the
	// queue record krateo.audit.queue.not_sent, but that counter sits in the metrics provider, whose
	// shutdown is deferred and so does not run before os.Exit. Without an explicit shutdown here the
	// loss is reported to a provider that is then abandoned -- on exactly the path where records are
	// most likely to be lost. Found by observability before it was measured.
	metrics := strings.Index(string(branch), "flushMetrics()")
	if metrics == -1 {
		t.Error("the controller.Run error branch does not call flushMetrics(): the audit queue's " +
			"not-sent counter is recorded and never exported, so nothing outside the process can say " +
			"HOW MANY records were lost")
	}
	if metrics != -1 && metrics > exit {
		t.Error("flushMetrics() is called AFTER os.Exit(1), so it never runs")
	}
	if metrics != -1 && flush != -1 && metrics < flush {
		t.Error("flushMetrics() is called BEFORE flushAudit(): the not-sent count does not exist " +
			"until the queue has given up, so shutting the metrics provider first exports nothing")
	}
}

// TestTheImageBuildCompilesEveryFileOfThisPackage guards the release image, which no Go tool checks.
//
// `go build ./...`, `go vet ./...` and `go test ./...` all build the PACKAGE. The Dockerfile used to
// copy a NAMED LIST of root files and build the file target `./main.go`, which compiles only the files
// named. While main.go was the package's only root file those were indistinguishable from building the
// package; adding a second file broke the image build with an undefined symbol while every other check
// stayed green, and it would have failed at release time. Two independent causes, so this asserts both.
func TestTheImageBuildCompilesEveryFileOfThisPackage(t *testing.T) {
	df, err := os.ReadFile("Dockerfile")
	if err != nil {
		t.Fatalf("reading Dockerfile: %v", err)
	}
	text := string(df)

	// 1. The build target must be the package, not a file list. (?s) is required, not stylistic: the
	// build command is split over a line continuation, so `go build` and its -o are on different lines
	// and a [^\n] form matches nothing and fails the test on a CORRECT Dockerfile.
	build := regexp.MustCompile(`(?s)go build.*?-o\s+\S+\s+(\S+)`).FindStringSubmatch(text)
	if build == nil {
		t.Fatal("could not find the `go build -o <out> <target>` line in the Dockerfile; " +
			"if it was restructured, re-point this test rather than deleting it")
	}
	if strings.HasSuffix(build[1], ".go") {
		t.Errorf("the Dockerfile builds the file target %q instead of the package; a symbol defined "+
			"in a sibling file of the same package is undefined even when that file is in the build "+
			"context", build[1])
	}

	// 2. Every non-test .go file at the package root must actually be copied in.
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("listing the package root: %v", err)
	}
	copiesAll := regexp.MustCompile(`(?m)^COPY\s+\*\.go\s`).MatchString(text)
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		if copiesAll || strings.Contains(text, "COPY "+n+" ") {
			continue
		}
		t.Errorf("%s is part of this package but the Dockerfile never copies it, so the image build "+
			"compiles without it and fails with an undefined symbol at release time", n)
	}
}

// TestBoundedAuditFlushRunsOnceAndHonoursItsLimit covers the behaviour the call site above depends
// on: the flush reaches the shutdown, it cannot run twice (it is wired from both a defer and an exit
// path), and it gives up rather than hanging past the pod's grace period.
func TestBoundedAuditFlushRunsOnceAndHonoursItsLimit(t *testing.T) {
	t.Run("it calls shutdown", func(t *testing.T) {
		var calls atomic.Int32
		flush := boundedAuditFlush(auditFlushLimit, func(context.Context) error {
			calls.Add(1)
			return nil
		}, nil)
		flush()
		if got := calls.Load(); got != 1 {
			t.Errorf("shutdown called %d times, want 1", got)
		}
	})

	t.Run("twice is once", func(t *testing.T) {
		var calls atomic.Int32
		flush := boundedAuditFlush(auditFlushLimit, func(context.Context) error {
			calls.Add(1)
			return nil
		}, nil)
		flush()
		flush()
		flush()
		if got := calls.Load(); got != 1 {
			t.Errorf("shutdown called %d times across three flushes, want 1; "+
				"the defer and the exit path both call this", got)
		}
	})

	t.Run("the context carries a deadline", func(t *testing.T) {
		var deadline time.Time
		var ok bool
		flush := boundedAuditFlush(auditFlushLimit, func(ctx context.Context) error {
			deadline, ok = ctx.Deadline()
			return nil
		}, nil)
		flush()
		if !ok {
			t.Fatal("shutdown was handed a context with no deadline, which is the fault this " +
				"replaces: it cannot know how much of the pod's grace period is left")
		}
		// Generous bounds: this asserts a deadline of roughly auditFlushLimit, not the scheduler's
		// precision.
		if d := time.Until(deadline); d <= 0 || d > auditFlushLimit+time.Second {
			t.Errorf("deadline is %v away, want about %v", d, auditFlushLimit)
		}
	})

	t.Run("an error reaches the reporter", func(t *testing.T) {
		want := errors.New("collector refused")
		var got error
		flush := boundedAuditFlush(auditFlushLimit,
			func(context.Context) error { return want },
			func(err error) { got = err },
		)
		flush()
		if !errors.Is(got, want) {
			t.Errorf("reporter got %v, want %v; a flush that fails silently is the same hole "+
				"with extra steps", got, want)
		}
	})
}

// TestTheAuditFlushLimitFitsThePodsGracePeriod pins the arithmetic that makes the bounded flush
// meaningful. The flush and the Deployment's terminationGracePeriodSeconds are one decision: raising
// this constant without raising that field puts the flush back outside the budget, which fails
// silently and only on a real stop.
func TestTheAuditFlushLimitFitsThePodsGracePeriod(t *testing.T) {
	// The reconcile drain runs FIRST and gets the runtime's default, which this binary does not
	// override. The flush only starts once Run has returned.
	const runtimeDrainDefault = 30 * time.Second

	asset, err := os.ReadFile("../../helm/oasgen-provider/assets/rdc/deployment.yaml")
	if err != nil {
		t.Fatalf("reading the generated Deployment asset: %v", err)
	}
	m := regexp.MustCompile(`terminationGracePeriodSeconds:\s*(\d+)`).FindSubmatch(asset)
	if m == nil {
		t.Fatal("the generated Deployment declares no terminationGracePeriodSeconds, so Kubernetes " +
			"gives it 30s -- the drain's whole budget, leaving the audit flush nothing")
	}
	grace, err := strconv.Atoi(string(m[1]))
	if err != nil {
		t.Fatalf("parsing terminationGracePeriodSeconds %q: %v", m[1], err)
	}

	need := runtimeDrainDefault + auditFlushLimit + metricsFlushLimit
	if got := time.Duration(grace) * time.Second; got < need {
		t.Errorf("terminationGracePeriodSeconds is %v, but the drain (%v) plus the audit flush (%v) "+
			"plus the metrics shutdown (%v) "+
			"needs at least %v; the flush would be SIGKILLed mid-send",
			got, runtimeDrainDefault, auditFlushLimit, metricsFlushLimit, need)
	}
}
