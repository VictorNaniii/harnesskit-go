package otel_test

import (
	"context"
	"fmt"

	"go.opentelemetry.io/otel/metric/noop"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	hkotel "github.com/VictorNaniii/harnesskit-go/contrib/otel"
	"github.com/VictorNaniii/harnesskit-go/harness"
	"github.com/VictorNaniii/harnesskit-go/harnesstest"
)

// ExampleNew wires an OpenTelemetry Observer into a harness.Runner. A real
// application would pass its configured SDK providers (for example an OTLP
// exporter); this example records spans in memory and drops metrics through
// a no-op MeterProvider so it runs offline.
func ExampleNew() {
	ctx := context.Background()

	spans := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(spans))
	defer func() { _ = tp.Shutdown(ctx) }()

	obs, err := hkotel.New(hkotel.Config{
		TracerProvider: tp,
		MeterProvider:  noop.NewMeterProvider(),
	})
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	defer obs.Close()

	provider := harnesstest.NewScriptedProvider(harnesstest.ScriptedStep{Text: "hello"})
	runner := harness.New(provider, harness.Config{
		Model:    "scripted",
		Observer: obs,
	})

	res, err := runner.Run(ctx, harness.RunInput{Prompt: "say hello"})
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println(res.FinalText)
	for _, s := range spans.GetSpans() {
		fmt.Println("span:", s.Name)
	}
	// Output:
	// hello
	// span: harness.turn
}
