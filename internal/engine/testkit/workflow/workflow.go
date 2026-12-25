// Package workflow provides the executable-step protocol test graph.
package workflow

import (
	"fmt"
	"time"

	"formal-gates/internal/engine/definition"
)

const Version definition.DefinitionVersion = "3"

const entryNode definition.NodeID = "entry"

var (
	workflowHandlers = []struct {
		id     definition.HandlerID
		runner definition.RunnerKind
	}{
		{"engine.entry.parse", definition.RunnerEngineLocal},
		{definition.HandlerReviewWorker, definition.RunnerAgentWorker},
		{"engine.fan.slice", definition.RunnerEngineLocal},
		{"engine.fan.transport", definition.RunnerHostAdapter},
		{"engine.fan.join", definition.RunnerEngineLocal},
		{"engine.report.cost", definition.RunnerEngineLocal},
	}
	workflowCodecs     = []definition.CodecID{"codec.any.in", "codec.any.out"}
	workflowPredicates = []definition.PredicateID{"pred.review.post"}
	workflowSchemas    = []definition.SchemaID{"schema.candidate.review-range"}
	workflowOperations = []definition.OperationID{"op.fan.transport"}
)

func Registry() *definition.Registry {
	reg := definition.NewRegistry()
	for _, h := range workflowHandlers {
		must(h.id, reg.RegisterHandler(h.id, h.runner))
	}
	for _, id := range workflowCodecs {
		must(id, reg.RegisterCodec(id))
	}
	for _, id := range workflowPredicates {
		must(id, reg.RegisterPredicate(id))
	}
	for _, id := range workflowSchemas {
		must(id, reg.RegisterSchema(id))
	}
	for _, id := range workflowOperations {
		must(id, reg.RegisterOperation(id))
	}
	return reg
}

func Workflow() *definition.Definition {
	parse, err := definition.NewLocalStep(header("entry.parse", "entry"), typedIO(),
		definition.LocalSpec{Handler: "engine.entry.parse"})
	must("entry.parse", err)
	review, err := definition.NewAgentStep(header("review.worker", "review", "entry.parse"),
		reviewIO(), definition.AgentSpec{
			Handler: definition.HandlerReviewWorker, Reason: definition.ReasonIndependentReview,
			ReviewSeries: definition.ReviewSeriesProductReview, Timeout: time.Minute,
		})
	must("review.worker", err)
	readiness, err := definition.NewAgentStep(header("review.readiness", "review", "review.worker"),
		reviewIO(), definition.AgentSpec{
			Handler: definition.HandlerReviewWorker, Reason: definition.ReasonIndependentReview,
			ReviewSeries: definition.ReviewSeriesStartReadiness, Timeout: time.Minute,
		})
	must("review.readiness", err)
	slice, err := definition.NewLocalStep(header("fan.slice", "fan", "entry.parse"),
		typedIO(), definition.LocalSpec{Handler: "engine.fan.slice"})
	must("fan.slice", err)
	transport, err := definition.NewHostActionStep(header("fan.transport", "fan", "entry.parse"),
		typedIO(), definition.HostActionSpec{
			Handler: "engine.fan.transport", Boundary: definition.BoundaryAgentDispatchAPI,
			Operation: "op.fan.transport", Schema: "schema.candidate.review-range", Timeout: 10 * time.Second,
		})
	must("fan.transport", err)
	join, err := definition.NewLocalStep(header("fan.join", "fan", "fan.slice", "fan.transport"),
		typedIO(), definition.LocalSpec{Handler: "engine.fan.join"})
	must("fan.join", err)
	cost, err := definition.NewLocalStep(header("report.cost", "report", "fan.join"),
		typedIO(), definition.LocalSpec{
			Handler: "engine.report.cost", Retry: &definition.RetryPolicy{MaxAttempts: 2},
		})
	must("report.cost", err)
	return &definition.Definition{Version: Version, EntryNode: entryNode,
		Steps: []definition.Step{parse, review, readiness, slice, transport, join, cost}}
}

func must(id any, err error) {
	if err != nil {
		panic(fmt.Sprintf("definition: %v: %v", id, err))
	}
}

func header(id, node string, deps ...string) definition.Header {
	ds := make([]definition.StepID, 0, len(deps))
	for _, d := range deps {
		ds = append(ds, definition.StepID(d))
	}
	return definition.Header{
		ID:                definition.StepID(id),
		NodeID:            definition.NodeID(node),
		Dependencies:      ds,
		DefinitionVersion: Version,
	}
}

func typedIO() definition.IO {
	return definition.IO{InputCodec: "codec.any.in", OutputCodec: "codec.any.out"}
}

func reviewIO() definition.IO {
	review := typedIO()
	review.Postconditions = []definition.PredicateRef{{ID: "pred.review.post"}}
	return review
}

const WorkflowDefinitionVersion = string(Version)

var WorkflowDefinitionDigest = func() string {
	cd, err := definition.Compile(Workflow(), Registry())
	if err != nil {
		panic(err)
	}
	data, err := definition.Encode(cd)
	if err != nil {
		panic(err)
	}
	return definition.Digest(data)
}()
