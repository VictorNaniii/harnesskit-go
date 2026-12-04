// Package otel bridges harness.Observer lifecycle events to OpenTelemetry
// traces and metrics using the official go.opentelemetry.io/otel SDK.
//
// This module lives in its own go.mod so callers adopting HarnessKit without
// OpenTelemetry keep zero external dependencies in the root module.
package otel
