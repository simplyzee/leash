/*
Copyright 2026 simplyzee.
*/

// Package tracing sets up OpenTelemetry tracing from the standard OTEL_*
// environment variables. Tracing is off unless an OTLP endpoint is set; then
// the global tracer is a no-op and costs next to nothing.
package tracing

import (
	"context"
	"fmt"
	"os"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// Enabled reports whether the environment asks for traces: an OTLP endpoint
// is set, and neither OTEL_SDK_DISABLED nor OTEL_TRACES_EXPORTER=none says no.
func Enabled(getenv func(string) string) bool {
	if strings.EqualFold(getenv("OTEL_SDK_DISABLED"), "true") {
		return false
	}
	if e := strings.TrimSpace(getenv("OTEL_TRACES_EXPORTER")); e != "" && e != "otlp" {
		return false
	}
	return getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != "" || getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != ""
}

// Protocol checks the OTLP protocol the environment asks for. Only
// http/protobuf, the OpenTelemetry default, is supported.
func Protocol(getenv func(string) string) (string, error) {
	p := getenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL")
	if p == "" {
		p = getenv("OTEL_EXPORTER_OTLP_PROTOCOL")
	}
	if p == "" || p == "http/protobuf" {
		return "http/protobuf", nil
	}
	return "", fmt.Errorf("unsupported OTLP protocol %q: Leash sends traces over http/protobuf (usually port 4318)", p)
}

// Setup installs a tracer provider and the W3C trace context propagator when
// Enabled. The returned function flushes and stops the exporter; it is a
// no-op when tracing is off. Sampling follows OTEL_TRACES_SAMPLER, and the
// service name OTEL_SERVICE_NAME, defaulting to service.
func Setup(ctx context.Context, service string) (enabled bool, shutdown func(context.Context) error, err error) {
	shutdown = func(context.Context) error { return nil }
	if !Enabled(os.Getenv) {
		return false, shutdown, nil
	}
	if _, err := Protocol(os.Getenv); err != nil {
		return false, shutdown, err
	}
	exp, err := otlptracehttp.New(ctx)
	if err != nil {
		return false, shutdown, fmt.Errorf("creating the OTLP exporter: %w", err)
	}
	// Later options win, so OTEL_SERVICE_NAME and OTEL_RESOURCE_ATTRIBUTES
	// override the default name.
	res, err := resource.New(ctx,
		resource.WithAttributes(attribute.String("service.name", service)),
		resource.WithTelemetrySDK(),
		resource.WithFromEnv(),
	)
	if err != nil {
		return false, shutdown, fmt.Errorf("building the trace resource: %w", err)
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp), sdktrace.WithResource(res))
	otel.SetTracerProvider(tp)
	// Only trace context: baggage from an agent isn't passed on upstream.
	otel.SetTextMapPropagator(propagation.TraceContext{})
	return true, tp.Shutdown, nil
}
