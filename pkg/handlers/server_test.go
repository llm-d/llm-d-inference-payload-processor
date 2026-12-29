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
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	basepb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/testing/protocmp"

	"github.com/llm-d/llm-d-inference-payload-processor/pkg/datalayer"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/datastore/inmemory"
	datalayerinterface "github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/interface/datalayer"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/plugins/datalayer/modelconfigcollector"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/plugins/datalayer/requestcostmetadata"
	requestmetadata "github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/plugins/datalayer/requestmetadata"

	envoytest "github.com/llm-d/llm-d-inference-payload-processor/pkg/common/envoy/test"
	logutil "github.com/llm-d/llm-d-inference-payload-processor/pkg/common/observability/logging"
	datasource "github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/interface/datalayer/datasource"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/interface/plugin"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/interface/requesthandling"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/plugins/requesthandling/basemodelextractor"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/plugins/requesthandling/bodyfieldtoheader"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/plugins/requesthandling/profilepicker/single"
	"github.com/llm-d/llm-d-inference-payload-processor/test/utils"
)

const testProfileName = "default"

const (
	testTraceID = "0af7651916cd43dd8448eb211c80319c"
	testSpanID  = "b7ad6b7169203331"
)

// withTraceContextPropagator installs the W3C trace context propagator for the
// duration of the test and restores the previous global propagator afterwards.
func withTraceContextPropagator(t *testing.T) {
	t.Helper()
	prev := otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() { otel.SetTextMapPropagator(prev) })
}

func TestRequestTraceContext_HTTPHeaders(t *testing.T) {
	withTraceContextPropagator(t)

	tests := []struct {
		name      string
		headers   *extProcPb.HttpHeaders
		wantValid bool
	}{
		{
			name: "extracts upstream traceparent",
			headers: &extProcPb.HttpHeaders{
				Headers: &basepb.HeaderMap{
					Headers: []*basepb.HeaderValue{
						{Key: "traceparent", RawValue: []byte("00-" + testTraceID + "-" + testSpanID + "-01")},
					},
				},
			},
			wantValid: true,
		},
		{
			name: "header key lookup is case-insensitive",
			headers: &extProcPb.HttpHeaders{
				Headers: &basepb.HeaderMap{
					Headers: []*basepb.HeaderValue{
						{Key: "Traceparent", RawValue: []byte("00-" + testTraceID + "-" + testSpanID + "-01")},
					},
				},
			},
			wantValid: true,
		},
		{
			name:      "no traceparent returns context without remote span",
			headers:   &extProcPb.HttpHeaders{Headers: &basepb.HeaderMap{}},
			wantValid: false,
		},
		{
			name:      "nil headers returns context without remote span",
			headers:   nil,
			wantValid: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := requestTraceContext(context.Background(), httpSpanContextFromHeaders(tc.headers))
			sc := trace.SpanContextFromContext(ctx)
			if sc.IsValid() != tc.wantValid {
				t.Fatalf("extracted span context validity = %v, want %v", sc.IsValid(), tc.wantValid)
			}
			if !tc.wantValid {
				return
			}
			if got := sc.TraceID().String(); got != testTraceID {
				t.Errorf("trace ID = %s, want %s", got, testTraceID)
			}
			if got := sc.SpanID().String(); got != testSpanID {
				t.Errorf("span ID = %s, want %s", got, testSpanID)
			}
		})
	}
}

func TestRequestTraceContext_IgnoresGRPCStreamTraceWithoutHTTPTraceparent(t *testing.T) {
	withTraceContextPropagator(t)

	// Simulate an unsampled remote parent on the ext_proc gRPC stream context.
	streamCtx := otel.GetTextMapPropagator().Extract(context.Background(), propagation.MapCarrier{
		"traceparent": "00-" + testTraceID + "-" + testSpanID + "-00",
	})
	if !trace.SpanContextFromContext(streamCtx).IsValid() {
		t.Fatal("test setup: expected valid unsampled remote span context on gRPC ctx")
	}

	got := requestTraceContext(streamCtx, httpSpanContextFromHeaders(&extProcPb.HttpHeaders{Headers: &basepb.HeaderMap{}}))
	if trace.SpanContextFromContext(got).IsValid() {
		t.Fatal("expected mesh trace stripped when HTTP headers lack traceparent")
	}
}

func TestRequestTraceContext_GatewayRequestSpanSampledWithoutHTTPTraceparent(t *testing.T) {
	withTraceContextPropagator(t)

	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(1.0))),
	)
	prevTP := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prevTP) })

	grpcTracer := tp.Tracer("grpc")
	streamCtx, grpcSpan := grpcTracer.Start(
		otel.GetTextMapPropagator().Extract(context.Background(), propagation.MapCarrier{
			"traceparent": "00-" + testTraceID + "-" + testSpanID + "-00",
		}),
		"ext_proc.stream",
	)
	defer grpcSpan.End()

	parentCtx, withNewRoot := gatewayRequestParentContext(streamCtx, httpSpanContextFromHeaders(&extProcPb.HttpHeaders{Headers: &basepb.HeaderMap{}}))
	if !withNewRoot {
		t.Fatal("expected new root when HTTP headers lack traceparent")
	}
	gwTracer := tp.Tracer("handlers")
	startOpts := []trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindServer)}
	if withNewRoot {
		startOpts = append(startOpts, trace.WithNewRoot())
	}
	_, gwSpan := gwTracer.Start(parentCtx, "gateway.request", startOpts...)
	gwSpan.End()

	if !gwSpan.SpanContext().IsSampled() {
		t.Fatal("expected gateway.request to be sampled when HTTP headers lack traceparent")
	}
	if gwSpan.SpanContext().TraceID().String() == testTraceID {
		t.Fatalf("gateway.request reused unsampled gRPC trace ID %s", testTraceID)
	}
}

func TestGatewayRequestSpanExportsRootWithUnsampledHTTPTraceparent(t *testing.T) {
	withTraceContextPropagator(t)

	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSyncer(exporter),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(1.0))),
	)
	prevTP := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prevTP) })

	headers := &extProcPb.HttpHeaders{
		Headers: &basepb.HeaderMap{
			Headers: []*basepb.HeaderValue{
				{Key: "traceparent", RawValue: []byte("00-" + testTraceID + "-" + testSpanID + "-00")},
			},
		},
	}
	headerSC := httpSpanContextFromHeaders(headers)
	if !headerSC.IsValid() || headerSC.IsSampled() {
		t.Fatal("test setup: expected valid unsampled HTTP trace context")
	}

	parentCtx, withNewRoot := gatewayRequestParentContext(context.Background(), headerSC)
	if !withNewRoot {
		t.Fatal("expected new root when HTTP traceparent is unsampled")
	}
	startOpts := []trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindServer)}
	if withNewRoot {
		startOpts = append(startOpts, trace.WithNewRoot())
		if headerSC.IsValid() {
			startOpts = append(startOpts, trace.WithLinks(trace.Link{SpanContext: headerSC}))
		}
	}
	_, gwSpan := tp.Tracer("handlers").Start(parentCtx, "gateway.request", startOpts...)
	gwSpan.End()

	if !gwSpan.SpanContext().IsSampled() {
		t.Fatal("expected gateway.request root span to be sampled when upstream traceparent is unsampled")
	}
	if got := gwSpan.SpanContext().TraceID().String(); got == testTraceID {
		t.Fatalf("gateway.request reused unsampled upstream trace ID %s", testTraceID)
	}

	spans := exporter.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("expected 1 exported span, got %d", len(spans))
	}
	if len(spans[0].Links) != 1 {
		t.Fatalf("expected 1 span link on the new root, got %d", len(spans[0].Links))
	}
	if got := spans[0].Links[0].SpanContext.TraceID().String(); got != testTraceID {
		t.Errorf("span link trace ID = %s, want %s", got, testTraceID)
	}
}

func TestRequestTraceContext_HTTPTraceparentOverridesGRPCStreamTrace(t *testing.T) {
	withTraceContextPropagator(t)

	streamCtx := otel.GetTextMapPropagator().Extract(context.Background(), propagation.MapCarrier{
		"traceparent": "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb-00",
	})

	got := requestTraceContext(streamCtx, httpSpanContextFromHeaders(&extProcPb.HttpHeaders{
		Headers: &basepb.HeaderMap{
			Headers: []*basepb.HeaderValue{
				{Key: "traceparent", RawValue: []byte("00-" + testTraceID + "-" + testSpanID + "-01")},
			},
		},
	}))
	sc := trace.SpanContextFromContext(got)
	if !sc.IsValid() {
		t.Fatal("expected valid span context from HTTP traceparent")
	}
	if got := sc.TraceID().String(); got != testTraceID {
		t.Errorf("trace ID = %s, want %s", got, testTraceID)
	}
}

func TestRequestTraceContext_PreservesStreamCancellation(t *testing.T) {
	withTraceContextPropagator(t)

	streamCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	got := requestTraceContext(streamCtx, httpSpanContextFromHeaders(&extProcPb.HttpHeaders{Headers: &basepb.HeaderMap{}}))
	cancel()

	select {
	case <-got.Done():
	case <-time.After(time.Second):
		t.Fatal("expected request context to cancel when stream context cancels")
	}
}

func TestHandleRequestBody(t *testing.T) {
	ctx := logutil.NewTestLoggerIntoContext(context.Background())

	b, _ := json.Marshal(map[string]any{"model": "foo"})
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

	baseModelToHeaderPlugin := &basemodelextractor.BaseModelToHeaderPlugin{AdaptersStore: basemodelextractor.NewAdaptersStore()}
	modelToHeaderPlugin, _ := bodyfieldtoheader.NewBodyFieldToHeaderPlugin(modelField, bodyfieldtoheader.ModelHeader)
	profiles := newTestProfiles()
	addRequestPlugins(profiles, modelToHeaderPlugin, baseModelToHeaderPlugin)
	srv := newServerForTest(profiles)
	reqCtx := &RequestContext{
		CycleState: plugin.NewCycleState(),
		Request:    requesthandling.NewInferenceRequest(),
	}
	got, err := srv.HandleRequestBody(ctx, reqCtx, b)
	if err != nil {
		t.Fatalf("HandleRequestBody(): %v", err)
	}

	// sort headers in responses for deterministic tests
	envoytest.SortSetHeadersInResponses(want)
	envoytest.SortSetHeadersInResponses(got)
	if diff := cmp.Diff(want, got, protocmp.Transform()); diff != "" {
		t.Errorf("HandleRequestBody returned unexpected response, diff(-want, +got): %v", diff)
	}
}

func TestHandleResponseBody_Streaming(t *testing.T) {
	ctx := logutil.NewTestLoggerIntoContext(context.Background())
	wantFullBody := []byte(`{"choices":[{"text":"Hello!"}]}`)

	profiles := newTestProfiles()
	profiles[testProfileName].NeedsResponseBuffering = true
	ref := newServerForTest(profiles)
	want, err := ref.HandleResponseBody(ctx, newTestRequestContext(profiles), wantFullBody)
	if err != nil {
		t.Fatalf("reference HandleResponseBody: %v", err)
	}

	type chunk struct {
		body        []byte
		endOfStream bool
	}
	tests := []struct {
		name   string
		chunks []chunk
	}{
		{
			name: "single chunk with EoS",
			chunks: []chunk{
				{body: wantFullBody, endOfStream: true},
			},
		},
		{
			name: "split JSON across two chunks, EoS on last",
			chunks: []chunk{
				{body: []byte(`{"choices":[{"te`), endOfStream: false},
				{body: []byte(`xt":"Hello!"}]}`), endOfStream: true},
			},
		},
		{
			name: "fragmented: three chunks, EoS on last",
			chunks: []chunk{
				{body: []byte(`{"choices":`), endOfStream: false},
				{body: []byte(`[{"text":"Hello!"}]`), endOfStream: false},
				{body: []byte(`}`), endOfStream: true},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			streamCtx, cancel := context.WithCancel(logutil.NewTestLoggerIntoContext(context.Background()))
			profiles := newTestProfiles()
			profiles[testProfileName].NeedsResponseBuffering = true
			srv := newServerForTest(profiles)
			testListener, errChan := utils.SetupTestStreamingServer(t, streamCtx, srv)
			process, conn := utils.GetStreamingServerClient(streamCtx, t)
			defer conn.Close()
			defer func() {
				cancel()
				<-errChan
				testListener.Close()
			}()

			request := &extProcPb.ProcessingRequest{
				Request: &extProcPb.ProcessingRequest_RequestHeaders{},
			}
			if err := process.Send(request); err != nil {
				t.Fatalf("send request headers: %v", err)
			}

			request = &extProcPb.ProcessingRequest{
				Request: &extProcPb.ProcessingRequest_RequestBody{
					RequestBody: &extProcPb.HttpBody{
						Body:        []byte("{\"model\":\"testing\"}"),
						EndOfStream: true,
					},
				},
			}
			if err := process.Send(request); err != nil {
				t.Fatalf("send request body: %v", err)
			}

			msg, err := process.Recv()
			if err != nil {
				t.Fatalf("receive error: %v", err)
			}
			if msg.GetRequestHeaders() == nil {
				t.Fatalf("Didn't receive the Processing_Response for Request Headers")
			}

			msg, err = process.Recv()
			if err != nil {
				t.Fatalf("receive error: %v", err)
			}
			if msg.GetRequestBody() == nil {
				t.Fatalf("Didn't receive the Processing_Response for Request Body")
			}

			respHeaders := utils.BuildEnvoyGRPCHeaders(map[string]string{
				"x-test":       "body",
				":method":      "POST",
				"content-type": "text/event-stream",
			}, true)
			request = &extProcPb.ProcessingRequest{
				Request: &extProcPb.ProcessingRequest_ResponseHeaders{
					ResponseHeaders: respHeaders,
				},
			}
			if err := process.Send(request); err != nil {
				t.Fatalf("send response headers: %v", err)
			}

			for _, c := range tc.chunks {
				request = &extProcPb.ProcessingRequest{
					Request: &extProcPb.ProcessingRequest_ResponseBody{
						ResponseBody: &extProcPb.HttpBody{
							Body:        c.body,
							EndOfStream: c.endOfStream,
						},
					},
				}
				if err := process.Send(request); err != nil {
					t.Fatalf("send response body chunk: %v", err)
				}
			}

			got := make([]*extProcPb.ProcessingResponse, 0, len(want))
			for range want {
				msg, err := process.Recv()
				if err != nil {
					t.Fatalf("recv response phase: %v", err)
				}
				got = append(got, msg)
			}

			envoytest.SortSetHeadersInResponses(want)
			envoytest.SortSetHeadersInResponses(got)
			if diff := cmp.Diff(want, got, protocmp.Transform()); diff != "" {
				t.Errorf("unexpected ProcessingResponse after buffered streaming response body, diff(-want, +got): %s", diff)
			}
		})
	}
}

// TestProcess_DuplicateEndOfStreamIgnored reproduces Envoy re-delivering the
// final request body chunk after EndOfStream (observed with >1MB bodies in
// FULL_DUPLEX_STREAMED mode on Envoy 1.35+). Without the completion guard, the
// duplicate chunk is appended to the already-processed buffer and re-parsed,
// failing with "invalid character ... after top-level value" and terminating
// the stream with an immediate 400 response.
func TestProcess_DuplicateEndOfStreamIgnored(t *testing.T) {
	streamCtx, cancel := context.WithCancel(logutil.NewTestLoggerIntoContext(context.Background()))
	profiles := newTestProfiles()
	profiles[testProfileName].NeedsResponseBuffering = true
	srv := newServerForTest(profiles)
	testListener, errChan := utils.SetupTestStreamingServer(t, streamCtx, srv)
	process, conn := utils.GetStreamingServerClient(streamCtx, t)
	defer conn.Close()
	defer func() {
		cancel()
		<-errChan
		testListener.Close()
	}()

	if err := process.Send(&extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_RequestHeaders{},
	}); err != nil {
		t.Fatalf("send request headers: %v", err)
	}

	body := []byte(`{"model":"testing"}`)
	chunks := []struct {
		body        []byte
		endOfStream bool
	}{
		{body: body[:10], endOfStream: false},
		{body: body[10:], endOfStream: true},
		// Duplicate delivery of the final chunk after EndOfStream.
		{body: body[10:], endOfStream: true},
	}
	for _, c := range chunks {
		if err := process.Send(&extProcPb.ProcessingRequest{
			Request: &extProcPb.ProcessingRequest_RequestBody{
				RequestBody: &extProcPb.HttpBody{Body: c.body, EndOfStream: c.endOfStream},
			},
		}); err != nil {
			t.Fatalf("send request body chunk: %v", err)
		}
	}

	for _, phase := range []string{"request headers", "request body"} {
		msg, err := process.Recv()
		if err != nil {
			t.Fatalf("recv %s response: %v", phase, err)
		}
		if msg.GetImmediateResponse() != nil {
			t.Fatalf("stream terminated with immediate response after duplicate EoS chunk (%s phase): %v", phase, msg)
		}
	}

	// The stream must still be usable: run the response phase end to end.
	if err := process.Send(&extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseHeaders{
			ResponseHeaders: utils.BuildEnvoyGRPCHeaders(map[string]string{
				":method":      "POST",
				"content-type": "text/event-stream",
			}, true),
		},
	}); err != nil {
		t.Fatalf("send response headers: %v", err)
	}
	if err := process.Send(&extProcPb.ProcessingRequest{
		Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{
				Body:        []byte(`{"choices":[{"text":"Hello!"}]}`),
				EndOfStream: true,
			},
		},
	}); err != nil {
		t.Fatalf("send response body: %v", err)
	}
	msg, err := process.Recv()
	if err != nil {
		t.Fatalf("recv response phase after duplicate request EoS: %v", err)
	}
	if msg.GetImmediateResponse() != nil {
		t.Fatalf("response phase failed after duplicate request EoS chunk: %v", msg)
	}
}

// captureNotifier hands the response event to the test as it is fired, so
// assertions see Response.Body exactly as the data layer receives it.
type captureNotifier struct {
	events chan datasource.Event
}

func (c *captureNotifier) Notify(e datasource.Event) {
	if e.Type == datasource.ResponseEventType {
		c.events <- e
	}
}

// TestProcess_ResponseBodyPopulatedAtEndOfStream covers the
// data layer event fired with an empty Response.Body.
// The test pins the failure mode contract and no-panic contract.
// The buffering mode leaves Body nil on unparsable input intentionally.
// If changed in the future to Body = map[string]any{} on parse failure,
// it will break the extractor's nil check and the test will capture this regression.
func TestProcess_ResponseBodyPopulatedAtEndOfStream(t *testing.T) {
	tests := []struct {
		name      string
		buffering bool
		chunks    [][]byte
		want      map[string]any
	}{
		{
			name:   "streaming JSON",
			chunks: [][]byte{[]byte(`{"model":"m","usage":{"prompt_tokens":9,"completion_tokens":2}}`)},
			want:   map[string]any{"prompt_tokens": float64(9), "completion_tokens": float64(2)},
		},
		{
			name: "streaming SSE across chunks",
			chunks: [][]byte{
				[]byte("data: {\"model\":\"m\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"),
				[]byte("data: {\"model\":\"m\",\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n"),
			},
			want: map[string]any{"prompt_tokens": float64(9), "completion_tokens": float64(2)},
		},
		{
			name:   "streaming unparsable body",
			chunks: [][]byte{[]byte("not a body")},
			want:   nil,
		},
		{
			name:      "buffered body is not clobbered",
			buffering: true,
			chunks:    [][]byte{[]byte(`{"model":"m","usage":{"prompt_tokens":9,"completion_tokens":2}}`)},
			want:      map[string]any{"prompt_tokens": float64(9), "completion_tokens": float64(2), "mutated": true},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			streamCtx, cancel := context.WithCancel(logutil.NewTestLoggerIntoContext(context.Background()))
			profiles := newTestProfiles()
			if tc.buffering {
				profiles[testProfileName].NeedsResponseBuffering = true
				withResponsePlugins(profiles, &fakeResponsePlugin{
					name: "usage-mutator",
					mutateFn: func(_ context.Context, _ *plugin.CycleState, response *requesthandling.InferenceResponse) error {
						usage, _ := response.Body["usage"].(map[string]any)
						usage["mutated"] = true
						return nil
					},
				})
			}
			notifier := &captureNotifier{events: make(chan datasource.Event, 1)}
			srv := newServerForTest(profiles).WithEventNotifier(notifier)
			testListener, errChan := utils.SetupTestStreamingServer(t, streamCtx, srv)
			process, conn := utils.GetStreamingServerClient(streamCtx, t)
			defer conn.Close()
			defer func() {
				cancel()
				<-errChan
				testListener.Close()
			}()

			if err := process.Send(&extProcPb.ProcessingRequest{
				Request: &extProcPb.ProcessingRequest_RequestHeaders{},
			}); err != nil {
				t.Fatalf("send request headers: %v", err)
			}
			if err := process.Send(&extProcPb.ProcessingRequest{
				Request: &extProcPb.ProcessingRequest_RequestBody{
					RequestBody: &extProcPb.HttpBody{Body: []byte(`{"model":"m"}`), EndOfStream: true},
				},
			}); err != nil {
				t.Fatalf("send request body: %v", err)
			}
			for i, chunk := range tc.chunks {
				if err := process.Send(&extProcPb.ProcessingRequest{
					Request: &extProcPb.ProcessingRequest_ResponseBody{
						ResponseBody: &extProcPb.HttpBody{Body: chunk, EndOfStream: i == len(tc.chunks)-1},
					},
				}); err != nil {
					t.Fatalf("send response body chunk: %v", err)
				}
			}

			var event datasource.Event
			select {
			case event = <-notifier.events:
			case <-time.After(10 * time.Second):
				t.Fatal("no response event fired")
			}

			body := event.Payload.(datasource.ResponsePayload).Response.Body
			usage, _ := body["usage"].(map[string]any)
			if diff := cmp.Diff(tc.want, usage); diff != "" {
				t.Errorf("usage in notified response body, diff(-want, +got): %v", diff)
			}
		})
	}
}

// recordingSink is a minimal logr.LogSink that records the key/value pairs added
// via WithValues so tests can assert on logger enrichment.
type recordingSink struct {
	values []any
}

func (s *recordingSink) Init(logr.RuntimeInfo)        {}
func (s *recordingSink) Enabled(int) bool             { return true }
func (s *recordingSink) Info(int, string, ...any)     {}
func (s *recordingSink) Error(error, string, ...any)  {}
func (s *recordingSink) WithName(string) logr.LogSink { return s }
func (s *recordingSink) WithValues(kv ...any) logr.LogSink {
	return &recordingSink{values: append(append([]any{}, s.values...), kv...)}
}

func TestLoggerWithSpanContext(t *testing.T) {
	traceID, err := trace.TraceIDFromHex("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("TraceIDFromHex: %v", err)
	}
	spanID, err := trace.SpanIDFromHex("0123456789abcdef")
	if err != nil {
		t.Fatalf("SpanIDFromHex: %v", err)
	}

	tests := []struct {
		name    string
		sc      trace.SpanContext
		wantOK  bool
		wantKVs map[string]string
	}{
		{
			name: "valid span context is injected",
			sc: trace.NewSpanContext(trace.SpanContextConfig{
				TraceID: traceID,
				SpanID:  spanID,
			}),
			wantOK: true,
			wantKVs: map[string]string{
				"trace_id": traceID.String(),
				"span_id":  spanID.String(),
			},
		},
		{
			name:   "invalid span context is left unchanged",
			sc:     trace.SpanContext{},
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sink := &recordingSink{}
			got, ok := loggerWithSpanContext(logr.New(sink), tc.sc)
			if ok != tc.wantOK {
				t.Fatalf("loggerWithSpanContext ok = %v, want %v", ok, tc.wantOK)
			}

			gotKVs := map[string]string{}
			for i := 0; i+1 < len(got.GetSink().(*recordingSink).values); i += 2 {
				k, _ := got.GetSink().(*recordingSink).values[i].(string)
				v, _ := got.GetSink().(*recordingSink).values[i+1].(string)
				gotKVs[k] = v
			}

			if !tc.wantOK {
				if len(gotKVs) != 0 {
					t.Fatalf("expected no values for invalid span context, got %v", gotKVs)
				}
				return
			}
			if diff := cmp.Diff(tc.wantKVs, gotKVs); diff != "" {
				t.Errorf("injected values mismatch, diff(-want, +got): %v", diff)
			}
		})
	}
}

type noopNotifier struct{}

func (noopNotifier) Notify(datasource.Event) {}

func newServerForTest(profiles map[string]*requesthandling.Profile) *Server {
	return NewServer([]requesthandling.RequestProcessor{}, single.NewSingleProfilePicker(), profiles,
		[]requesthandling.ResponseProcessor{}, []requesthandling.ResponseHeadersProcessor{}).WithEventNotifier(noopNotifier{})
}

func newTestProfiles() map[string]*requesthandling.Profile {
	return map[string]*requesthandling.Profile{
		testProfileName: {
			RequestPlugins:  []requesthandling.RequestProcessor{},
			ResponsePlugins: []requesthandling.ResponseProcessor{},
		},
	}
}

func addRequestPlugins(p map[string]*requesthandling.Profile, plugins ...requesthandling.RequestProcessor) {
	p[testProfileName].RequestPlugins = plugins
}

func withResponsePlugins(p map[string]*requesthandling.Profile, plugins ...requesthandling.ResponseProcessor) {
	p[testProfileName].ResponsePlugins = plugins
}

type lifecycleStream struct {
	grpc.ServerStream
	ctx      context.Context
	requests []*extProcPb.ProcessingRequest
	recvErr  error
	sendErr  error
	cancel   context.CancelFunc
}

func (s *lifecycleStream) Context() context.Context                 { return s.ctx }
func (s *lifecycleStream) Send(*extProcPb.ProcessingResponse) error { return s.sendErr }
func (s *lifecycleStream) Recv() (*extProcPb.ProcessingRequest, error) {
	if len(s.requests) == 0 {
		if s.cancel != nil {
			s.cancel()
		}
		return nil, s.recvErr
	}
	req := s.requests[0]
	s.requests = s.requests[1:]
	return req, nil
}

func TestProcessReleasesInflightRequests(t *testing.T) {
	body := func(data string, end bool) *extProcPb.ProcessingRequest {
		return &extProcPb.ProcessingRequest{Request: &extProcPb.ProcessingRequest_ResponseBody{
			ResponseBody: &extProcPb.HttpBody{Body: []byte(data), EndOfStream: end},
		}}
	}
	tests := []struct {
		name           string
		response       []*extProcPb.ProcessingRequest
		recvErr        error
		sendErr        error
		cancel         bool
		invalidRequest bool
		wantEvents     int
	}{
		{name: "EOF before response", recvErr: io.EOF, wantEvents: 2},
		{name: "stream receive error", recvErr: errors.New("connection lost"), wantEvents: 2},
		{name: "cancelled stream", recvErr: context.Canceled, cancel: true, wantEvents: 2},
		{name: "stream send error", sendErr: errors.New("connection lost"), wantEvents: 2},
		{name: "partial response", response: []*extProcPb.ProcessingRequest{body("data: partial", false)}, recvErr: io.EOF, wantEvents: 2},
		{name: "bodyless response", response: []*extProcPb.ProcessingRequest{{Request: &extProcPb.ProcessingRequest_ResponseHeaders{ResponseHeaders: &extProcPb.HttpHeaders{EndOfStream: true}}}}, recvErr: io.EOF, wantEvents: 2},
		{name: "complete response", response: []*extProcPb.ProcessingRequest{body(`{"usage":{"prompt_tokens":2,"completion_tokens":3}}`, true)}, recvErr: io.EOF, wantEvents: 2},
		{name: "duplicate final chunk", response: []*extProcPb.ProcessingRequest{body("{}", true), body("{}", true)}, recvErr: io.EOF, wantEvents: 2},
		{name: "rejected request", invalidRequest: true, recvErr: io.EOF, wantEvents: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			requestBody := `{"model":"m","max_tokens":32}`
			if tt.invalidRequest {
				requestBody = "invalid JSON"
			}
			stream := &lifecycleStream{
				ctx: ctx, recvErr: tt.recvErr, sendErr: tt.sendErr,
				requests: []*extProcPb.ProcessingRequest{
					{Request: &extProcPb.ProcessingRequest_RequestHeaders{RequestHeaders: &extProcPb.HttpHeaders{}}},
					{Request: &extProcPb.ProcessingRequest_RequestBody{RequestBody: &extProcPb.HttpBody{Body: []byte(requestBody), EndOfStream: true}}},
				},
			}
			stream.requests = append(stream.requests, tt.response...)
			if tt.cancel {
				stream.cancel = cancel
			}
			notifier := datalayer.NewFakeProcessor()
			server := newServerForTest(newTestProfiles()).WithEventNotifier(notifier)
			_ = server.Process(stream)
			events := notifier.GetEvents()
			if len(events) != tt.wantEvents {
				t.Fatalf("event count = %d, want %d", len(events), tt.wantEvents)
			}
			if tt.invalidRequest {
				return
			}
			if events[0].Type != datasource.RequestEventType || events[1].Type != datasource.ResponseEventType {
				t.Fatalf("events = %v, want request followed by response", events)
			}
			ds := inmemory.NewDatastore()
			extractor := requestmetadata.NewRequestMetadataExtractor(ds)
			if err := extractor.Extract(context.Background(), events); err != nil {
				t.Fatal(err)
			}
			count, err := datalayerinterface.ReadAttributeKey[requestmetadata.RequestMetadataCount](ds.GetOrCreateModel("m").GetAttributes(), requestmetadata.RequestMetadataAttributeKey)
			if err != nil {
				t.Fatal(err)
			}
			if count.Requests != 0 || count.Tokens != 0 {
				t.Fatalf("inflight counts = %+v, want zero", count)
			}
		})
	}
}

func TestProcessEarlyEOFDoesNotRestoreRemovedModel(t *testing.T) {
	ctx := context.Background()
	stream := &lifecycleStream{
		ctx: ctx, recvErr: io.EOF,
		requests: []*extProcPb.ProcessingRequest{
			{Request: &extProcPb.ProcessingRequest_RequestHeaders{RequestHeaders: &extProcPb.HttpHeaders{}}},
			{Request: &extProcPb.ProcessingRequest_RequestBody{RequestBody: &extProcPb.HttpBody{Body: []byte(`{"model":"removed","max_tokens":32}`), EndOfStream: true}}},
		},
	}
	notifier := datalayer.NewFakeProcessor()
	if err := newServerForTest(newTestProfiles()).WithEventNotifier(notifier).Process(stream); err != nil {
		t.Fatal(err)
	}
	events := notifier.GetEvents()
	if len(events) != 2 {
		t.Fatalf("expected request and response, got %d events", len(events))
	}

	ds := inmemory.NewDatastore()
	path := filepath.Join(t.TempDir(), "models.json")
	reload := func(config string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
		source := modelconfigcollector.NewModelConfigDataSource("test", path, ds)
		if err := source.Start(ctx); err != nil {
			t.Fatal(err)
		}
		source.Stop()
	}
	reload(`{"models":[{"name":"removed"},{"name":"retained"}]}`)
	requests := requestmetadata.NewRequestMetadataExtractor(ds)
	if err := requests.Extract(ctx, events[:1]); err != nil {
		t.Fatal(err)
	}
	// The processor dispatches one event at a time. The config can change between them.
	reload(`{"models":[{"name":"retained"}]}`)
	costs := requestcostmetadata.NewRequestCostMetadataExtractor(ds, 200, 0, 0)
	for _, ext := range []datasource.Extractor{requests, costs} {
		if err := ext.Extract(ctx, events[1:]); err != nil {
			t.Fatal(err)
		}
		if models := ds.GetModels(datalayerinterface.AllModelsPredicate); len(models) != 1 || models[0].GetName() != "retained" {
			t.Fatalf("%v restored a removed model after EOF: %v", ext.TypedName(), models)
		}
	}
}
