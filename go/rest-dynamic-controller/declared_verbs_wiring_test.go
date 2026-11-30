package main

import (
	"os"
	"strings"
	"testing"
)

// #1012. The call site is the feature, and it is invisible to every other check: a handler whose
// DeclaredVerbs is correct but is never handed the set answers nil, the runtime assumes all four verbs, and
// the kind with no update verb gets Update called and a false Synced=True. Build, unit tests and the
// mapping tests all pass on that. So assert the call.
func TestMainHandsTheDeclaredVerbsToTheHandler(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	if strings.Count(text, "getter.DeclaredVerbs(ctx, swg, gvr)") != 1 {
		t.Fatal("main.go must read the declared verbs from the RestDefinition exactly once via getter.DeclaredVerbs(ctx, swg, gvr)")
	}
	if strings.Count(text, "h.SetDeclaredVerbs(declaredVerbs)") != 1 {
		t.Fatal("main.go must hand what it read to the handler exactly once via SetDeclaredVerbs; reading it and not passing it is a no-op")
	}
	// Both must precede the controller's construction: the handler is given to the controller after Build,
	// and the runtime asks on the first pass.
	read, set, build, attach := strings.Index(text, "getter.DeclaredVerbs("), strings.Index(text, "h.SetDeclaredVerbs("),
		strings.Index(text, "builder.Build("), strings.Index(text, "controller.SetExternalClient(handler)")
	if read < 0 || set < read || build < 0 || attach < 0 || set > attach {
		t.Fatalf("order must be read (%d) < set (%d) < SetExternalClient (%d)", read, set, attach)
	}
	// A read failure must stop the process: falling back to nil lets the policy alone authorise a verb the
	// API may not declare.
	i := strings.Index(text, "getter.DeclaredVerbs(ctx, swg, gvr)")
	if !strings.Contains(text[i:i+400], "os.Exit(1)") {
		t.Fatal("a failure to read the declared verbs must exit, not fall through to nil")
	}
}
