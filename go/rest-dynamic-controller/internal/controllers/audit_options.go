package restResources

import "github.com/krateo-platformops/audit"

// AuditEmitterOptions builds the options this controller's audit emitter is constructed with.
//
// IT LIVES HERE, NOT IN main.go, SO A TEST CAN CHECK THE REAL CONSTRUCTION. A conformance test that
// rebuilt this list itself would assert the shape of its own copy: the emitter could lose the writer,
// or stop declaring an actor, and the test would still pass. Everything audit_conformance_test.go
// concludes rests on the emitter being built the way the process builds it.
func AuditEmitterOptions() []audit.Option {
	// THE WRITER IS NOT OPTIONAL. Without it the emitter's writer is the zero Writer (""), which matches
	// no case in the schema: ErrorTypesFor returns nil for an unknown writer and Emit then DELETES
	// error.type from every record, silently and with no marker. It also makes the schema's Check
	// meaningless, because Check cannot know which keys a controller must write.
	opts := []audit.Option{audit.WithWriter(audit.WriterController)}

	// THE ACTOR IS THE PRINCIPAL THAT PERFORMS THE ACTION, NOT A PERSON. For this controller that is its
	// own ServiceAccount; the human who asked for the change is reached through cause_ref, not here.
	// ControllerActor reads POD_NAMESPACE and POD_SERVICE_ACCOUNT, both from the downward API in the
	// generated Deployment.
	//
	// GUARDED, BECAUSE AN ABSENT ACTOR IS NOT A GUESSABLE ONE. It returns "" for a local run, for a
	// generated Deployment predating the POD_SERVICE_ACCOUNT entry, and for any pair that is not a name
	// Kubernetes would issue. Passing no WithActor then makes Emit mark the record
	// krateo.audit.incomplete=actor, which says "unknown". Synthesising a plausible principal would say
	// "this account did it", and a WRONG principal in an audit record is worse than an absent one.
	if actor := audit.ControllerActor(); actor != "" {
		opts = append(opts, audit.WithActor(actor, audit.ClassController))
	}

	return opts
}
