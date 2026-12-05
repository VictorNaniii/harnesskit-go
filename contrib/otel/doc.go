// Package otel bridges harness.Observer lifecycle events to OpenTelemetry
// traces and metrics using the official go.opentelemetry.io/otel SDK.
//
// # Usage
//
// Build an Observer with New and pass it as harness.Config.Observer:
//
//	obs, err := otel.New(otel.Config{
//		TracerProvider: tp, // nil selects otel.GetTracerProvider()
//		MeterProvider:  mp, // nil selects otel.GetMeterProvider()
//	})
//	if err != nil {
//		return err
//	}
//	defer obs.Close()
//
//	runner := harness.New(provider, harness.Config{Model: "...", Observer: obs})
//
// Close ends any spans still open after a fatal error or an abandoned stream;
// it is safe to call more than once.
//
// # Telemetry
//
// Each model turn becomes a "harness.turn" span and each tool call a
// "harness.tool" child span. Concurrent branches and parallel tool calls keep
// independent spans. The Observer records these counters:
//
//   - harness.turns
//   - harness.tool.calls
//   - harness.tokens
//   - harness.cost.usd
//   - harness.loop.breaks
//   - harness.budget.soft_limits
//
// The tracer and meter scope default to InstrumentationName and can be
// overridden with Config.TracerName and Config.MeterName.
//
// # Module layout
//
// This package lives in its own module,
// github.com/VictorNaniii/harnesskit-go/contrib/otel, so programs that use
// HarnessKit without OpenTelemetry keep the root module free of external
// dependencies.
package otel
