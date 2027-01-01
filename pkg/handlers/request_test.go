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

package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	basepb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/google/go-cmp/cmp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/testing/protocmp"
	metricsutils "k8s.io/component-base/metrics/testutil"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	envoytest "github.com/llm-d/llm-d-inference-payload-processor/pkg/common/envoy/test"
	logutil "github.com/llm-d/llm-d-inference-payload-processor/pkg/common/observability/logging"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/interface/plugin"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/interface/requesthandling"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/plugins/requesthandling/basemodelextractor"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/plugins/requesthandling/bodyfieldtoheader"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/metrics"
)

const modelField = "model"

// === Request Headers Tests ===

func TestHandleRequestHeaders(t *testing.T) {
	tests := []struct {
		name         string
		headers      *extProcPb.HttpHeaders
		wantHeaders  map[string]string
		wantResponse []*extProcPb.ProcessingResponse
	}{
		{
			name: "extracts headers, defers response when not end of stream",
			headers: &extProcPb.HttpHeaders{
				Headers: &basepb.HeaderMap{
					Headers: []*basepb.HeaderValue{
						{Key: "content-type", RawValue: []byte("application/json")},
						{Key: "x-request-id", RawValue: []byte("abc-123")},
					},
				},
			},
			wantHeaders: map[string]string{
				"content-type": "application/json",
				"x-request-id": "abc-123",
			},
			wantResponse: nil,
		},
		{
			name: "extracts headers and returns response when end of stream",
			headers: &extProcPb.HttpHeaders{
				Headers: &basepb.HeaderMap{
					Headers: []*basepb.HeaderValue{
						{Key: "content-type", RawValue: []byte("application/json")},
						{Key: "x-request-id", RawValue: []byte("abc-123")},
					},
				},
				EndOfStream: true,
			},
			wantHeaders: map[string]string{
				"content-type": "application/json",
				"x-request-id": "abc-123",
			},
			wantResponse: []*extProcPb.ProcessingResponse{
				{Response: &extProcPb.ProcessingResponse_RequestHeaders{RequestHeaders: &extProcPb.HeadersResponse{}}},
			},
		},
		{
			name: "prefers RawValue over Value",
			headers: &extProcPb.HttpHeaders{
				Headers: &basepb.HeaderMap{
					Headers: []*basepb.HeaderValue{
						{Key: "x-test", RawValue: []byte("raw"), Value: "plain"},
					},
				},
				EndOfStream: true,
			},
			wantHeaders: map[string]string{
				"x-test": "raw",
			},
			wantResponse: []*extProcPb.ProcessingResponse{
				{Response: &extProcPb.ProcessingResponse_RequestHeaders{RequestHeaders: &extProcPb.HeadersResponse{}}},
			},
		},
		{
			name: "falls back to Value when RawValue is empty",
			headers: &extProcPb.HttpHeaders{
				Headers: &basepb.HeaderMap{
					Headers: []*basepb.HeaderValue{
						{Key: "x-test", Value: "plain"},
					},
				},
				EndOfStream: true,
			},
			wantHeaders: map[string]string{
				"x-test": "plain",
			},
			wantResponse: []*extProcPb.ProcessingResponse{
				{Response: &extProcPb.ProcessingResponse_RequestHeaders{RequestHeaders: &extProcPb.HeadersResponse{}}},
			},
		},
		{
			name:         "nil headers returns response when EndOfStream would be false",
			headers:      nil,
			wantHeaders:  map[string]string{},
			wantResponse: nil,
		},
		{
			name:         "nil header map defers response",
			headers:      &extProcPb.HttpHeaders{},
			wantHeaders:  map[string]string{},
			wantResponse: nil,
		},
		{
			name: "empty header map with end of stream",
			headers: &extProcPb.HttpHeaders{
				Headers: &basepb.HeaderMap{
					Headers: []*basepb.HeaderValue{},
				},
				EndOfStream: true,
			},
			wantHeaders: map[string]string{},
			wantResponse: []*extProcPb.ProcessingResponse{
				{Response: &extProcPb.ProcessingResponse_RequestHeaders{RequestHeaders: &extProcPb.HeadersResponse{}}},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			profiles := newTestProfiles()
			server := newServerForTest(profiles)
			reqCtx := &RequestContext{
				Request: requesthandling.NewInferenceRequest(),
			}

			resp := server.HandleRequestHeaders(context.Background(), reqCtx, tc.headers)
			if reqCtx.RequestReceivedTimestamp.IsZero() {
				t.Error("RequestReceivedTimestamp was not set")
			}

			if diff := cmp.Diff(tc.wantResponse, resp, protocmp.Transform()); diff != "" {
				t.Errorf("HandleRequestHeaders response diff(-want, +got): %v", diff)
			}

			if diff := cmp.Diff(tc.wantHeaders, reqCtx.Request.Headers); diff != "" {
				t.Errorf("Extracted headers diff (-want, +got): %v", diff)
			}
		})
	}
}

func TestHandleRequestHeaders_InjectsTraceContext(t *testing.T) {
	withTraceContextPropagator(t)

	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
	prevTP := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prevTP) })

	ctx, span := tp.Tracer("test").Start(context.Background(), "gateway.request")
	defer span.End()

	wantTraceparent := "00-" + span.SpanContext().TraceID().String() + "-" + span.SpanContext().SpanID().String() + "-01"

	t.Run("records traceparent as a header mutation", func(t *testing.T) {
		server := newServerForTest(newTestProfiles())
		reqCtx := &RequestContext{Request: requesthandling.NewInferenceRequest()}

		resp := server.HandleRequestHeaders(ctx, reqCtx, &extProcPb.HttpHeaders{
			Headers: &basepb.HeaderMap{Headers: []*basepb.HeaderValue{}},
		})
		if resp != nil {
			t.Fatalf("expected deferred response, got %v", resp)
		}
		if got := reqCtx.Request.MutatedHeaders()["traceparent"]; got != wantTraceparent {
			t.Errorf("mutated traceparent = %q, want %q", got, wantTraceparent)
		}
	})

	t.Run("end of stream response carries the traceparent mutation", func(t *testing.T) {
		server := newServerForTest(newTestProfiles())
		reqCtx := &RequestContext{Request: requesthandling.NewInferenceRequest()}

		resp := server.HandleRequestHeaders(ctx, reqCtx, &extProcPb.HttpHeaders{
			Headers:     &basepb.HeaderMap{Headers: []*basepb.HeaderValue{}},
			EndOfStream: true,
		})
		if len(resp) != 1 {
			t.Fatalf("expected a single response, got %d", len(resp))
		}
		mutation := resp[0].GetRequestHeaders().GetResponse().GetHeaderMutation()
		if mutation == nil {
			t.Fatal("expected a header mutation in the end-of-stream response")
		}
		var got string
		for _, h := range mutation.GetSetHeaders() {
			if h.GetHeader().GetKey() == "traceparent" {
				got = string(h.GetHeader().GetRawValue())
			}
		}
		if got != wantTraceparent {
			t.Errorf("traceparent in header mutation = %q, want %q", got, wantTraceparent)
		}
	})

	t.Run("upstream traceparent matching current context is not re-set", func(t *testing.T) {
		server := newServerForTest(newTestProfiles())
		reqCtx := &RequestContext{Request: requesthandling.NewInferenceRequest()}

		resp := server.HandleRequestHeaders(ctx, reqCtx, &extProcPb.HttpHeaders{
			Headers: &basepb.HeaderMap{Headers: []*basepb.HeaderValue{
				{Key: "traceparent", RawValue: []byte(wantTraceparent)},
			}},
			EndOfStream: true,
		})
		if len(resp) != 1 {
			t.Fatalf("expected a single response, got %d", len(resp))
		}
		if mutation := resp[0].GetRequestHeaders().GetResponse().GetHeaderMutation(); mutation != nil {
			t.Errorf("expected no header mutation, got %v", mutation)
		}
	})
}

func TestHandleRequestHeaders_SkipsInjectForNonRecordingSpan(t *testing.T) {
	withTraceContextPropagator(t)

	traceID, err := trace.TraceIDFromHex(testTraceID)
	if err != nil {
		t.Fatalf("failed to parse trace ID: %v", err)
	}
	spanID, err := trace.SpanIDFromHex(testSpanID)
	if err != nil {
		t.Fatalf("failed to parse span ID: %v", err)
	}
	ctx := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     spanID,
		TraceFlags: trace.FlagsSampled,
	}))

	server := newServerForTest(newTestProfiles())
	reqCtx := &RequestContext{Request: requesthandling.NewInferenceRequest()}
	resp := server.HandleRequestHeaders(ctx, reqCtx, &extProcPb.HttpHeaders{
		Headers:     &basepb.HeaderMap{Headers: []*basepb.HeaderValue{}},
		EndOfStream: true,
	})
	if len(resp) != 1 {
		t.Fatalf("expected a single response, got %d", len(resp))
	}
	if got := reqCtx.Request.MutatedHeaders()["traceparent"]; got != "" {
		t.Fatalf("expected no traceparent mutation for non-recording span, got %q", got)
	}
}

// === Request Body Tests (built-in plugins) ===

func TestHandleRequestBody_BuiltInPlugins(t *testing.T) {
	metrics.Register()
	ctx := logutil.NewTestLoggerIntoContext(context.Background())

	tests := []struct {
		name    string
		body    map[string]any
		want    []*extProcPb.ProcessingResponse
		wantErr bool
	}{
		{
			name: "model not found - skips gracefully",
			body: map[string]any{"prompt": "Tell me a joke"},
			want: []*extProcPb.ProcessingResponse{
				{
					Response: &extProcPb.ProcessingResponse_RequestHeaders{
						RequestHeaders: &extProcPb.HeadersResponse{
							Response: &extProcPb.CommonResponse{
								ClearRouteCache: true,
								HeaderMutation: &extProcPb.HeaderMutation{
									SetHeaders: []*basepb.HeaderValueOption{
										{
											Header: &basepb.HeaderValue{
												Key:      "Content-Length",
												RawValue: []byte("27"),
											},
											AppendAction: basepb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
										},
									},
								},
							},
						},
					},
				},
				{
					Response: &extProcPb.ProcessingResponse_RequestBody{
						RequestBody: &extProcPb.BodyResponse{
							Response: &extProcPb.CommonResponse{
								BodyMutation: &extProcPb.BodyMutation{
									Mutation: &extProcPb.BodyMutation_StreamedResponse{
										StreamedResponse: &extProcPb.StreamedBodyResponse{
											Body:        []byte(`{"prompt":"Tell me a joke"}`),
											EndOfStream: true,
										},
									},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "model in body but empty - skips gracefully",
			body: map[string]any{"model": "", "prompt": "Tell me a joke"},
			want: func() []*extProcPb.ProcessingResponse {
				b, _ := json.Marshal(map[string]any{"model": "", "prompt": "Tell me a joke"})
				return []*extProcPb.ProcessingResponse{
					{
						Response: &extProcPb.ProcessingResponse_RequestHeaders{
							RequestHeaders: &extProcPb.HeadersResponse{
								Response: &extProcPb.CommonResponse{
									ClearRouteCache: true,
									HeaderMutation: &extProcPb.HeaderMutation{
										SetHeaders: []*basepb.HeaderValueOption{
											{
												Header: &basepb.HeaderValue{
													Key:      "Content-Length",
													RawValue: []byte(strconv.Itoa(len(b))),
												},
												AppendAction: basepb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
											},
											{
												Header: &basepb.HeaderValue{
													Key: basemodelextractor.BaseModelHeader,
												},
												AppendAction: basepb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
											},
										},
									},
								},
							},
						},
					},
					{
						Response: &extProcPb.ProcessingResponse_RequestBody{
							RequestBody: &extProcPb.BodyResponse{
								Response: &extProcPb.CommonResponse{
									BodyMutation: &extProcPb.BodyMutation{
										Mutation: &extProcPb.BodyMutation_StreamedResponse{
											StreamedResponse: &extProcPb.StreamedBodyResponse{
												Body:        b,
												EndOfStream: true,
											},
										},
									},
								},
							},
						},
					},
				}
			}(),
		},
		{
			name: "model is not string, success after it's being auto converted to string",
			body: map[string]any{
				"model":  1,
				"prompt": "Tell me a joke",
			},
			want: func() []*extProcPb.ProcessingResponse {
				b, _ := json.Marshal(map[string]any{"model": 1, "prompt": "Tell me a joke"})
				return []*extProcPb.ProcessingResponse{
					{
						Response: &extProcPb.ProcessingResponse_RequestHeaders{
							RequestHeaders: &extProcPb.HeadersResponse{
								Response: &extProcPb.CommonResponse{
									ClearRouteCache: true,
									HeaderMutation: &extProcPb.HeaderMutation{
										SetHeaders: []*basepb.HeaderValueOption{
											{
												Header: &basepb.HeaderValue{
													Key:      "Content-Length",
													RawValue: []byte(strconv.Itoa(len(b))),
												},
												AppendAction: basepb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
											},
											{
												Header: &basepb.HeaderValue{
													Key:      bodyfieldtoheader.ModelHeader,
													RawValue: []byte("1"),
												},
												AppendAction: basepb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
											},
											{
												Header: &basepb.HeaderValue{
													Key:      basemodelextractor.BaseModelHeader,
													RawValue: []byte(""),
												},
												AppendAction: basepb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
											},
										},
									},
								},
							},
						},
					},
					{
						Response: &extProcPb.ProcessingResponse_RequestBody{
							RequestBody: &extProcPb.BodyResponse{
								Response: &extProcPb.CommonResponse{
									BodyMutation: &extProcPb.BodyMutation{
										Mutation: &extProcPb.BodyMutation_StreamedResponse{
											StreamedResponse: &extProcPb.StreamedBodyResponse{
												Body:        b,
												EndOfStream: true,
											},
										},
									},
								},
							},
						},
					},
				}
			}(),
		},
		{
			name: "success",
			body: map[string]any{
				"model":  "foo",
				"prompt": "Tell me a joke",
			},
			want: func() []*extProcPb.ProcessingResponse {
				b, _ := json.Marshal(map[string]any{"model": "foo", "prompt": "Tell me a joke"})
				return []*extProcPb.ProcessingResponse{
					{
						Response: &extProcPb.ProcessingResponse_RequestHeaders{
							RequestHeaders: &extProcPb.HeadersResponse{
								Response: &extProcPb.CommonResponse{
									ClearRouteCache: true,
									HeaderMutation: &extProcPb.HeaderMutation{
										SetHeaders: []*basepb.HeaderValueOption{
											{
												Header: &basepb.HeaderValue{
													Key:      contentLengthHeader,
													RawValue: []byte(strconv.Itoa(len(b))),
												},
												AppendAction: basepb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
											},
											{
												Header: &basepb.HeaderValue{
													Key:      bodyfieldtoheader.ModelHeader,
													RawValue: []byte("foo"),
												},
												AppendAction: basepb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
											},
											{
												Header: &basepb.HeaderValue{
													Key:      basemodelextractor.BaseModelHeader,
													RawValue: []byte(""),
												},
												AppendAction: basepb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
											},
										},
									},
								},
							},
						},
					},
					{
						Response: &extProcPb.ProcessingResponse_RequestBody{
							RequestBody: &extProcPb.BodyResponse{
								Response: &extProcPb.CommonResponse{
									BodyMutation: &extProcPb.BodyMutation{
										Mutation: &extProcPb.BodyMutation_StreamedResponse{
											StreamedResponse: &extProcPb.StreamedBodyResponse{
												Body:        b,
												EndOfStream: true,
											},
										},
									},
								},
							},
						},
					},
				}
			}(),
		},
		{
			name: "success-large-body",
			body: func() map[string]any {
				return map[string]any{
					"model":  "foo",
					"prompt": strings.Repeat("a", 70000),
				}
			}(),
			want: func() []*extProcPb.ProcessingResponse {
				m := map[string]any{
					"model":  "foo",
					"prompt": strings.Repeat("a", 70000),
				}
				b, _ := json.Marshal(m)
				limit := 62000
				return []*extProcPb.ProcessingResponse{
					{
						Response: &extProcPb.ProcessingResponse_RequestHeaders{
							RequestHeaders: &extProcPb.HeadersResponse{
								Response: &extProcPb.CommonResponse{
									ClearRouteCache: true,
									HeaderMutation: &extProcPb.HeaderMutation{
										SetHeaders: []*basepb.HeaderValueOption{
											{
												Header: &basepb.HeaderValue{
													Key:      contentLengthHeader,
													RawValue: []byte(strconv.Itoa(len(b))),
												},
												AppendAction: basepb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
											},
											{
												Header: &basepb.HeaderValue{
													Key:      bodyfieldtoheader.ModelHeader,
													RawValue: []byte("foo"),
												},
												AppendAction: basepb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
											},
											{
												Header: &basepb.HeaderValue{
													Key:      basemodelextractor.BaseModelHeader,
													RawValue: []byte(""),
												},
												AppendAction: basepb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
											},
										},
									},
								},
							},
						},
					},
					{
						Response: &extProcPb.ProcessingResponse_RequestBody{
							RequestBody: &extProcPb.BodyResponse{
								Response: &extProcPb.CommonResponse{
									BodyMutation: &extProcPb.BodyMutation{
										Mutation: &extProcPb.BodyMutation_StreamedResponse{
											StreamedResponse: &extProcPb.StreamedBodyResponse{
												Body:        b[:limit],
												EndOfStream: false,
											},
										},
									},
								},
							},
						},
					},
					{
						Response: &extProcPb.ProcessingResponse_RequestBody{
							RequestBody: &extProcPb.BodyResponse{
								Response: &extProcPb.CommonResponse{
									BodyMutation: &extProcPb.BodyMutation{
										Mutation: &extProcPb.BodyMutation_StreamedResponse{
											StreamedResponse: &extProcPb.StreamedBodyResponse{
												Body:        b[limit:],
												EndOfStream: true,
											},
										},
									},
								},
							},
						},
					},
				}
			}(),
		},
	}

	baseModelToHeaderPlugin := &basemodelextractor.BaseModelToHeaderPlugin{AdaptersStore: basemodelextractor.NewAdaptersStore()}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			modelToHeaderPlugin, _ := bodyfieldtoheader.NewBodyFieldToHeaderPlugin(modelField, bodyfieldtoheader.ModelHeader)
			profiles := newTestProfiles()
			addRequestPlugins(profiles, modelToHeaderPlugin, baseModelToHeaderPlugin)
			server := newServerForTest(profiles)
			reqCtx := &RequestContext{
				CycleState: plugin.NewCycleState(),
				Request:    requesthandling.NewInferenceRequest(),
			}
			bodyBytes, _ := json.Marshal(test.body)
			resp, err := server.HandleRequestBody(ctx, reqCtx, bodyBytes)
			if err != nil {
				if !test.wantErr {
					t.Fatalf("HandleRequestBody returned unexpected error: %v, want %v", err, test.wantErr)
				}
				return
			}

			// sort headers in responses for deterministic tests
			envoytest.SortSetHeadersInResponses(test.want)
			envoytest.SortSetHeadersInResponses(resp)
			if diff := cmp.Diff(test.want, resp, protocmp.Transform()); diff != "" {
				t.Errorf("HandleRequestBody returned unexpected response, diff(-want, +got): %v", diff)
			}
		})
	}

	// Assert IPP metrics: 1 model not in body, 1 model empty string, 5 successful model-from-body cases.
	wantMetrics := `
	# HELP ipp_body_field_empty_total [ALPHA] Count of times a field was found in a request body but was empty.
	# TYPE ipp_body_field_empty_total counter
	ipp_body_field_empty_total{field="model"} 1
	# HELP ipp_body_field_not_found_total [ALPHA] Count of times a field wasn't found in a request body.
	# TYPE ipp_body_field_not_found_total counter
	ipp_body_field_not_found_total{field="model"} 1
	# HELP ipp_success_total [ALPHA] Count of time the request was processed successfully.
	# TYPE ipp_success_total counter
	ipp_success_total{} 5
	`

	if err := metricsutils.GatherAndCompare(crmetrics.Registry, strings.NewReader(wantMetrics),
		"ipp_body_field_empty_total", "ipp_body_field_not_found_total", "ipp_success_total"); err != nil {
		t.Error(err)
	}
}

func TestHandleRequestBodyWithPluginMetrics(t *testing.T) {
	metrics.Register()
	ctx := logutil.NewTestLoggerIntoContext(context.Background())

	modelToHeaderPlugin, _ := bodyfieldtoheader.NewBodyFieldToHeaderPlugin(modelField, bodyfieldtoheader.ModelHeader)
	baseModelToHeaderPlugin := &basemodelextractor.BaseModelToHeaderPlugin{AdaptersStore: basemodelextractor.NewAdaptersStore()}
	profiles := newTestProfiles()
	addRequestPlugins(profiles, modelToHeaderPlugin, baseModelToHeaderPlugin)
	server := newServerForTest(profiles)
	reqCtx := &RequestContext{
		CycleState: plugin.NewCycleState(),
		Request:    requesthandling.NewInferenceRequest(),
	}

	bodyBytes, _ := json.Marshal(map[string]any{
		"model":  "bar",
		"prompt": "test",
	})
	_, err := server.HandleRequestBody(ctx, reqCtx, bodyBytes)
	if err != nil {
		t.Fatalf("HandleRequestBody returned unexpected error: %v", err)
	}

	mfs, err := crmetrics.Registry.Gather()
	if err != nil {
		t.Fatalf("Failed to gather metrics: %v", err)
	}

	pluginsWithMetrics := 0
	for _, mf := range mfs {
		if mf.GetName() == "ipp_plugin_duration_seconds" {
			for _, m := range mf.GetMetric() {
				labels := map[string]string{}
				for _, lp := range m.GetLabel() {
					labels[lp.GetName()] = lp.GetValue()
				}
				if labels["extension_point"] == requestPluginExtensionPoint && m.GetHistogram().GetSampleCount() > 0 {
					pluginsWithMetrics++
				}
			}
		}
	}

	if pluginsWithMetrics != 2 {
		t.Errorf("Expected 2 request plugins with metrics observations, got %d", pluginsWithMetrics)
	}
}

// === Request Body Tests (multi-plugin header mutations) ===

// fakeRequestPlugin implements requesthandling.RequestProcessor for testing
// multi-plugin header mutation scenarios.
type fakeRequestPlugin struct {
	name     string
	mutateFn func(ctx context.Context, request *requesthandling.InferenceRequest) error
}

func (p *fakeRequestPlugin) TypedName() plugin.TypedName {
	return plugin.TypedName{Type: "fake", Name: p.name}
}

func (p *fakeRequestPlugin) ProcessRequest(ctx context.Context, _ *plugin.CycleState, request *requesthandling.InferenceRequest) error {
	return p.mutateFn(ctx, request)
}

var _ requesthandling.RequestProcessor = &fakeRequestPlugin{}

// TestRunRequestPlugins_Spans verifies that runRequestPlugins emits a
// "request_plugins" stage span with a child "plugin.*" span per plugin, and
// that a failing plugin's span is marked with an error status.
func TestRunRequestPlugins_Spans(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	origTP := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(origTP) })

	wantErr := errors.New("boom")
	plugins := []requesthandling.RequestProcessor{
		&fakeRequestPlugin{name: "ok", mutateFn: func(context.Context, *requesthandling.InferenceRequest) error { return nil }},
		&fakeRequestPlugin{name: "boom", mutateFn: func(context.Context, *requesthandling.InferenceRequest) error { return wantErr }},
	}

	s := &Server{}
	err := s.runRequestPlugins(context.Background(), plugin.NewCycleState(), requesthandling.NewInferenceRequest(), plugins)
	if !errors.Is(err, wantErr) {
		t.Fatalf("runRequestPlugins error = %v, want %v", err, wantErr)
	}

	ended := recorder.Ended()

	// Stage span grouping the per-plugin spans.
	stage := findSpan(t, ended, "request_plugins")

	// Both plugins ran (the first succeeded, the second failed and aborted the
	// loop), so two plugin spans should exist, each parented to the stage span
	// and named after their <name>/<type> so same-type plugins stay
	// distinguishable in a waterfall view.
	pluginSpans := append(findSpans(ended, "plugin.ok/fake"), findSpans(ended, "plugin.boom/fake")...)
	if len(pluginSpans) != 2 {
		t.Fatalf("expected 2 plugin spans (plugin.ok/fake, plugin.boom/fake), got %d", len(pluginSpans))
	}
	for _, ps := range pluginSpans {
		if ps.Parent().SpanID() != stage.SpanContext().SpanID() {
			t.Errorf("plugin span parent = %v, want stage span %v", ps.Parent().SpanID(), stage.SpanContext().SpanID())
		}
	}

	// Exactly one plugin span (the failing one) carries an error status.
	var errored int
	for _, ps := range pluginSpans {
		if ps.Status().Code == otelcodes.Error {
			errored++
			if ps.Status().Description != wantErr.Error() {
				t.Errorf("error span description = %q, want %q", ps.Status().Description, wantErr.Error())
			}
		}
	}
	if errored != 1 {
		t.Errorf("expected exactly 1 plugin span with error status, got %d", errored)
	}
}

// TestPluginSpanAttributes pins the attribute names on request and response
// plugin spans.
func TestPluginSpanAttributes(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	origTP := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	t.Cleanup(func() { otel.SetTracerProvider(origTP) })

	s := &Server{}
	reqPlugin := &fakeRequestPlugin{name: "req", mutateFn: func(context.Context, *requesthandling.InferenceRequest) error { return nil }}
	if err := s.runRequestPlugins(context.Background(), plugin.NewCycleState(), requesthandling.NewInferenceRequest(),
		[]requesthandling.RequestProcessor{reqPlugin}); err != nil {
		t.Fatalf("runRequestPlugins: %v", err)
	}
	respPlugin := &fakeResponsePlugin{name: "resp", mutateFn: func(context.Context, *plugin.CycleState, *requesthandling.InferenceResponse) error { return nil }}
	if err := s.runResponsePlugins(context.Background(), plugin.NewCycleState(), requesthandling.NewInferenceResponse(),
		[]requesthandling.ResponseProcessor{respPlugin}); err != nil {
		t.Fatalf("runResponsePlugins: %v", err)
	}

	for span, want := range map[string][]attribute.KeyValue{
		"plugin.req/fake": {
			attribute.String("llm_d.plugin.extension_point", "request"),
			attribute.String("llm_d.plugin.type", "fake"),
			attribute.String("llm_d.plugin.name", "req"),
		},
		"plugin.resp/fake": {
			attribute.String("llm_d.plugin.extension_point", "response"),
			attribute.String("llm_d.plugin.type", "fake"),
			attribute.String("llm_d.plugin.name", "resp"),
		},
	} {
		if diff := cmp.Diff(want, findSpan(t, recorder.Ended(), span).Attributes(), cmp.AllowUnexported(attribute.Value{})); diff != "" {
			t.Errorf("%s attributes (-want +got):\n%s", span, diff)
		}
	}
}

// findSpan returns the single ended span with the given name, failing the test
// if there is not exactly one.
func findSpan(t *testing.T, spans []sdktrace.ReadOnlySpan, name string) sdktrace.ReadOnlySpan {
	t.Helper()
	matches := findSpans(spans, name)
	if len(matches) != 1 {
		t.Fatalf("expected exactly 1 span named %q, got %d", name, len(matches))
	}
	return matches[0]
}

// findSpans returns all ended spans with the given name.
func findSpans(spans []sdktrace.ReadOnlySpan, name string) []sdktrace.ReadOnlySpan {
	var matches []sdktrace.ReadOnlySpan
	for _, s := range spans {
		if s.Name() == name {
			matches = append(matches, s)
		}
	}
	return matches
}

// TestHandleRequestBody_MultiPluginHeaderMutations tests the end-to-end behavior of
// HandleRequestBody when multiple request plugins set and/or remove headers.
// Each sub-test verifies the HeaderMutation in the resulting ProcessingResponse.
func TestHandleRequestBody_MultiPluginHeaderMutations(t *testing.T) {
	ctx := logutil.NewTestLoggerIntoContext(context.Background())

	tests := []struct {
		name           string
		plugins        []requesthandling.RequestProcessor
		initialHeaders map[string]string
		wantSetHeaders map[string]string
		wantRemoved    []string
	}{
		{
			// Plugin1 adds X-Custom, Plugin2 removes it.
			// The header was never in the original Envoy request, so Envoy treats
			// the removal as a no-op. The net visible effect is: nothing changed.
			// However, RemoveHeader() does record it in removedHeaders because
			// the key existed in Headers at the time of removal.
			name: "set then remove same header - cancels out",
			plugins: []requesthandling.RequestProcessor{
				&fakeRequestPlugin{
					name: "setter",
					mutateFn: func(_ context.Context, req *requesthandling.InferenceRequest) error {
						req.SetHeader("X-Custom", "value1")
						return nil
					},
				},
				&fakeRequestPlugin{
					name: "remover",
					mutateFn: func(_ context.Context, req *requesthandling.InferenceRequest) error {
						req.RemoveHeader("X-Custom")
						return nil
					},
				},
			},
			wantSetHeaders: map[string]string{},
			wantRemoved:    []string{"X-Custom"},
		},
		{
			// Plugin1 adds a new header, Plugin2 removes a pre-existing one.
			// Both mutations should appear in the response.
			name: "set then remove different headers - both apply",
			plugins: []requesthandling.RequestProcessor{
				&fakeRequestPlugin{
					name: "setter",
					mutateFn: func(_ context.Context, req *requesthandling.InferenceRequest) error {
						req.SetHeader("X-New", "hello")
						return nil
					},
				},
				&fakeRequestPlugin{
					name: "remover",
					mutateFn: func(_ context.Context, req *requesthandling.InferenceRequest) error {
						req.RemoveHeader("X-Existing")
						return nil
					},
				},
			},
			initialHeaders: map[string]string{
				"X-Existing": "old-value",
			},
			wantSetHeaders: map[string]string{
				"X-New": "hello",
			},
			wantRemoved: []string{"X-Existing"},
		},
		{
			// RemoveHeader on a key that was never in Headers is a no-op:
			// the guard `if _, ok := r.Headers[key]; ok` prevents any mutation.
			name: "remove non-existing header - no-op",
			plugins: []requesthandling.RequestProcessor{
				&fakeRequestPlugin{
					name: "remover",
					mutateFn: func(_ context.Context, req *requesthandling.InferenceRequest) error {
						req.RemoveHeader("X-Ghost")
						return nil
					},
				},
			},
			wantSetHeaders: map[string]string{},
			wantRemoved:    nil,
		},
		{
			// Plugin1 removes a pre-existing header, Plugin2 re-sets it.
			// SetHeader clears the key from removedHeaders, so the final result
			// is a set with the new value and no removal.
			name: "remove then set same header - new value wins",
			plugins: []requesthandling.RequestProcessor{
				&fakeRequestPlugin{
					name: "remover",
					mutateFn: func(_ context.Context, req *requesthandling.InferenceRequest) error {
						req.RemoveHeader("X-Reuse")
						return nil
					},
				},
				&fakeRequestPlugin{
					name: "setter",
					mutateFn: func(_ context.Context, req *requesthandling.InferenceRequest) error {
						req.SetHeader("X-Reuse", "new-value")
						return nil
					},
				},
			},
			initialHeaders: map[string]string{
				"X-Reuse": "old-value",
			},
			wantSetHeaders: map[string]string{
				"X-Reuse": "new-value",
			},
			wantRemoved: nil,
		},
		{
			// Both plugins set the same header key. Plugins run sequentially,
			// so the last writer wins.
			name: "two plugins set same header - last wins",
			plugins: []requesthandling.RequestProcessor{
				&fakeRequestPlugin{
					name: "setter1",
					mutateFn: func(_ context.Context, req *requesthandling.InferenceRequest) error {
						req.SetHeader("X-Shared", "first")
						return nil
					},
				},
				&fakeRequestPlugin{
					name: "setter2",
					mutateFn: func(_ context.Context, req *requesthandling.InferenceRequest) error {
						req.SetHeader("X-Shared", "second")
						return nil
					},
				},
			},
			wantSetHeaders: map[string]string{
				"X-Shared": "second",
			},
			wantRemoved: nil,
		},
		{
			// Two plugins set different header keys. Both should appear in the response.
			name: "two plugins set different headers - both apply",
			plugins: []requesthandling.RequestProcessor{
				&fakeRequestPlugin{
					name: "setter-a",
					mutateFn: func(_ context.Context, req *requesthandling.InferenceRequest) error {
						req.SetHeader("X-First", "aaa")
						return nil
					},
				},
				&fakeRequestPlugin{
					name: "setter-b",
					mutateFn: func(_ context.Context, req *requesthandling.InferenceRequest) error {
						req.SetHeader("X-Second", "bbb")
						return nil
					},
				},
			},
			wantSetHeaders: map[string]string{
				"X-First":  "aaa",
				"X-Second": "bbb",
			},
			wantRemoved: nil,
		},
		{
			// Two plugins both remove the same pre-existing header.
			// The second RemoveHeader is a no-op because the header is already gone.
			// The header should appear exactly once in removedHeaders.
			name: "two plugins remove same header - idempotent",
			plugins: []requesthandling.RequestProcessor{
				&fakeRequestPlugin{
					name: "remover1",
					mutateFn: func(_ context.Context, req *requesthandling.InferenceRequest) error {
						req.RemoveHeader("X-Dup")
						return nil
					},
				},
				&fakeRequestPlugin{
					name: "remover2",
					mutateFn: func(_ context.Context, req *requesthandling.InferenceRequest) error {
						req.RemoveHeader("X-Dup")
						return nil
					},
				},
			},
			initialHeaders: map[string]string{
				"X-Dup": "value",
			},
			wantSetHeaders: map[string]string{},
			wantRemoved:    []string{"X-Dup"},
		},
		{
			// A plugin sets a header to the same value it already has.
			// The SetHeader optimization (types.go:43) should skip the mutation.
			name: "set existing header to same value - no mutation",
			plugins: []requesthandling.RequestProcessor{
				&fakeRequestPlugin{
					name: "noop-setter",
					mutateFn: func(_ context.Context, req *requesthandling.InferenceRequest) error {
						req.SetHeader("X-Keep", "original")
						return nil
					},
				},
			},
			initialHeaders: map[string]string{
				"X-Keep": "original",
			},
			wantSetHeaders: map[string]string{},
			wantRemoved:    nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			profiles := newTestProfiles()
			addRequestPlugins(profiles, tc.plugins...)
			server := newServerForTest(profiles)
			reqCtx := &RequestContext{
				Request:    requesthandling.NewInferenceRequest(),
				CycleState: plugin.NewCycleState(),
			}
			for k, v := range tc.initialHeaders {
				reqCtx.Request.Headers[k] = v
			}

			bodyBytes, err := json.Marshal(map[string]any{"model": "test-model", "prompt": "test"})
			if err != nil {
				t.Fatalf("Failed to marshal request body: %v", err)
			}

			resp, err := server.HandleRequestBody(ctx, reqCtx, bodyBytes)
			if err != nil {
				t.Fatalf("HandleRequestBody returned unexpected error: %v", err)
			}

			want := buildStreamingResponse(bodyBytes, tc.wantSetHeaders, tc.wantRemoved)
			envoytest.SortSetHeadersInResponses(want)
			envoytest.SortSetHeadersInResponses(resp)

			if diff := cmp.Diff(want, resp, protocmp.Transform()); diff != "" {
				t.Errorf("HandleRequestBody response mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// buildStreamingResponse constructs the expected ProcessingResponse for a
// streaming HandleRequestBody call with the given header mutations.
func buildStreamingResponse(bodyBytes []byte, setHeaders map[string]string, removeHeaders []string) []*extProcPb.ProcessingResponse {
	setHeaderOpts := make([]*basepb.HeaderValueOption, 0, len(setHeaders)+1)
	// Content-Length is always added in streaming mode
	setHeaderOpts = append(setHeaderOpts, &basepb.HeaderValueOption{
		Header: &basepb.HeaderValue{
			Key:      contentLengthHeader,
			RawValue: []byte(strconv.Itoa(len(bodyBytes))),
		},
		AppendAction: basepb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
	})
	for k, v := range setHeaders {
		setHeaderOpts = append(setHeaderOpts, &basepb.HeaderValueOption{
			Header: &basepb.HeaderValue{
				Key:      k,
				RawValue: []byte(v),
			},
			AppendAction: basepb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
		})
	}

	return []*extProcPb.ProcessingResponse{
		{
			Response: &extProcPb.ProcessingResponse_RequestHeaders{
				RequestHeaders: &extProcPb.HeadersResponse{
					Response: &extProcPb.CommonResponse{
						ClearRouteCache: true,
						HeaderMutation: &extProcPb.HeaderMutation{
							SetHeaders:    setHeaderOpts,
							RemoveHeaders: removeHeaders,
						},
					},
				},
			},
		},
		{
			Response: &extProcPb.ProcessingResponse_RequestBody{
				RequestBody: &extProcPb.BodyResponse{
					Response: &extProcPb.CommonResponse{
						BodyMutation: &extProcPb.BodyMutation{
							Mutation: &extProcPb.BodyMutation_StreamedResponse{
								StreamedResponse: &extProcPb.StreamedBodyResponse{
									Body:        bodyBytes,
									EndOfStream: true,
								},
							},
						},
					},
				},
			},
		},
	}
}

// === Request Body Tests (body mutations) ===

type bodyMutatingPlugin struct {
	name     string
	mutateFn func(ctx context.Context, cycleState *plugin.CycleState, request *requesthandling.InferenceRequest) error
}

func (p *bodyMutatingPlugin) TypedName() plugin.TypedName {
	return plugin.TypedName{Type: "fake", Name: p.name}
}

func (p *bodyMutatingPlugin) ProcessRequest(ctx context.Context, cycleState *plugin.CycleState, request *requesthandling.InferenceRequest) error {
	return p.mutateFn(ctx, cycleState, request)
}

var _ requesthandling.RequestProcessor = &bodyMutatingPlugin{}

func TestHandleRequestBody_BodyMutation(t *testing.T) {
	metrics.Register()
	ctx := logutil.NewTestLoggerIntoContext(context.Background())

	bodyPlugin := &bodyMutatingPlugin{
		name: "body-mutator",
		mutateFn: func(_ context.Context, _ *plugin.CycleState, request *requesthandling.InferenceRequest) error {
			request.SetBodyField("injected", "value")
			return nil
		},
	}

	body := map[string]any{"prompt": "test"}
	b, _ := json.Marshal(map[string]any{"prompt": "test", "injected": "value"})
	want := []*extProcPb.ProcessingResponse{
		{
			Response: &extProcPb.ProcessingResponse_RequestHeaders{
				RequestHeaders: &extProcPb.HeadersResponse{
					Response: &extProcPb.CommonResponse{
						ClearRouteCache: true,
						HeaderMutation: &extProcPb.HeaderMutation{
							SetHeaders: []*basepb.HeaderValueOption{
								{
									Header: &basepb.HeaderValue{
										Key:      contentLengthHeader,
										RawValue: []byte(strconv.Itoa(len(b))),
									},
									AppendAction: basepb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
								},
							},
						},
					},
				},
			},
		},
		{
			Response: &extProcPb.ProcessingResponse_RequestBody{
				RequestBody: &extProcPb.BodyResponse{
					Response: &extProcPb.CommonResponse{
						BodyMutation: &extProcPb.BodyMutation{
							Mutation: &extProcPb.BodyMutation_StreamedResponse{
								StreamedResponse: &extProcPb.StreamedBodyResponse{
									Body:        b,
									EndOfStream: true,
								},
							},
						},
					},
				},
			},
		},
	}

	baseModelPlugin := &basemodelextractor.BaseModelToHeaderPlugin{AdaptersStore: basemodelextractor.NewAdaptersStore()}
	profiles := newTestProfiles()
	addRequestPlugins(profiles, bodyPlugin, baseModelPlugin)
	server := newServerForTest(profiles)
	reqCtx := &RequestContext{
		CycleState: plugin.NewCycleState(),
		Request:    requesthandling.NewInferenceRequest(),
	}
	bodyBytes, _ := json.Marshal(body)
	resp, err := server.HandleRequestBody(ctx, reqCtx, bodyBytes)
	if err != nil {
		t.Fatalf("HandleRequestBody returned unexpected error: %v", err)
	}

	envoytest.SortSetHeadersInResponses(want)
	envoytest.SortSetHeadersInResponses(resp)
	if diff := cmp.Diff(want, resp, protocmp.Transform()); diff != "" {
		t.Errorf("HandleRequestBody returned unexpected response, diff(-want, +got): %v", diff)
	}
}
