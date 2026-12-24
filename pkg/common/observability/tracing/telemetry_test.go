/*
Copyright 2026 The llm-d Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package tracing

import (
	"context"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/llm-d/llm-d-inference-payload-processor/version"
)

func TestTracer(t *testing.T) {
	const (
		testBuildRef  = "test-build-ref"
		testCommitSHA = "test-commit-sha"
	)

	origBuildRef, origCommitSHA := version.BuildRef, version.CommitSHA
	version.BuildRef, version.CommitSHA = testBuildRef, testCommitSHA
	t.Cleanup(func() {
		version.BuildRef, version.CommitSHA = origBuildRef, origCommitSHA
	})

	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	origTP := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(origTP) })

	tests := []struct {
		name      string
		scope     []string
		wantScope string
	}{
		{name: "default scope", scope: nil, wantScope: instrumentationName},
		{name: "custom scope", scope: []string{"llm-d-inference-payload-processor/pkg/handlers"}, wantScope: "llm-d-inference-payload-processor/pkg/handlers"},
		{name: "empty scope falls back to default", scope: []string{""}, wantScope: instrumentationName},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			recorder.Reset()

			_, span := Tracer(tc.scope...).Start(context.Background(), "test-span")
			span.End()

			ended := recorder.Ended()
			if len(ended) != 1 {
				t.Fatalf("expected 1 recorded span, got %d", len(ended))
			}

			scope := ended[0].InstrumentationScope()
			if scope.Name != tc.wantScope {
				t.Errorf("scope name = %q, want %q", scope.Name, tc.wantScope)
			}
			if scope.Version != testBuildRef {
				t.Errorf("scope version = %q, want %q", scope.Version, testBuildRef)
			}

			commitSHA, ok := scope.Attributes.Value(attribute.Key("commit-sha"))
			if !ok {
				t.Fatal("commit-sha scope attribute not set")
			}
			if commitSHA.AsString() != testCommitSHA {
				t.Errorf("commit-sha = %q, want %q", commitSHA.AsString(), testCommitSHA)
			}
		})
	}
}

func TestTracerEnabledScopes(t *testing.T) {
	const (
		handlers = "llm-d-ipp/pkg/handlers"
		selector = "llm-d-ipp/pkg/modelselector"
	)

	// InitTracing sets process globals, so these subtests must not run in parallel.
	origTP, origHandler, origProp := otel.GetTracerProvider(), otel.GetErrorHandler(), otel.GetTextMapPropagator()
	t.Cleanup(func() {
		enabledScopes.Store(nil)
		otel.SetTracerProvider(origTP)
		otel.SetErrorHandler(origHandler)
		otel.SetTextMapPropagator(origProp)
	})

	// initScopes runs InitTracing with the variable set to env and returns a recorder of
	// the spans started afterwards.
	initScopes := func(t *testing.T, env string) *tracetest.SpanRecorder {
		t.Helper()
		t.Setenv("OTEL_TRACES_ENABLED_SCOPES", env)
		if err := InitTracing(t.Context(), logr.Discard(), "test"); err != nil {
			t.Fatalf("InitTracing() error = %v", err)
		}
		recorder := tracetest.NewSpanRecorder()
		otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
		return recorder
	}

	tests := []struct {
		name  string
		env   string
		scope string
		want  bool
	}{
		{name: "empty records every scope", env: "", scope: handlers, want: true},
		{name: "separators only records every scope", env: " , ,", scope: handlers, want: true},
		{name: "listed scope", env: handlers, scope: handlers, want: true},
		{name: "spaces around entries", env: " " + selector + " , " + handlers + " ", scope: handlers, want: true},
		{name: "unlisted scope", env: selector, scope: handlers, want: false},
		{name: "names are case-sensitive", env: strings.ToUpper(handlers), scope: handlers, want: false},
		{name: "default scope unlisted", env: handlers, scope: "", want: false},
		{name: "default scope listed", env: instrumentationName, scope: "", want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			recorder := initScopes(t, tc.env)

			_, span := Tracer(tc.scope).Start(t.Context(), "test-span")
			span.End()

			if got := len(recorder.Ended()) == 1; got != tc.want {
				t.Errorf("span recorded = %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("child of an excluded span nests under the nearest enabled ancestor", func(t *testing.T) {
		recorder := initScopes(t, handlers)

		ctx, root := Tracer(handlers).Start(t.Context(), "root")
		ctx, excluded := Tracer(selector).Start(ctx, "excluded")
		_, leaf := Tracer(handlers).Start(ctx, "leaf")
		leaf.End()
		excluded.End()
		root.End()

		parents := map[string]trace.SpanContext{}
		for _, s := range recorder.Ended() {
			parents[s.Name()] = s.Parent()
		}
		if _, ok := parents["excluded"]; ok || len(parents) != 2 {
			t.Fatalf("recorded spans = %v, want root and leaf", parents)
		}
		if got, want := parents["leaf"].SpanID(), root.SpanContext().SpanID(); got != want {
			t.Errorf("leaf parent = %s, want root %s", got, want)
		}
	})
}
