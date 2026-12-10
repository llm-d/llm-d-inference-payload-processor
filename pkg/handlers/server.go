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
	"strings"
	"time"

	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"sigs.k8s.io/controller-runtime/pkg/log"

	envoy "github.com/llm-d/llm-d-inference-payload-processor/pkg/common/envoy"
	errcommon "github.com/llm-d/llm-d-inference-payload-processor/pkg/common/error"
	logutil "github.com/llm-d/llm-d-inference-payload-processor/pkg/common/observability/logging"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/common/observability/tracing"
	datasource "github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/interface/datalayer/datasource"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/interface/plugin"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/interface/requesthandling"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/metrics"
)

const (
	contentLengthHeader = "Content-Length"
	requestIdHeaderKey  = "x-request-id"

	requestPluginExtensionPoint  = "request"
	responsePluginExtensionPoint = "response"

	// handlersTracerScope is the OTel instrumentation scope for spans emitted by
	// the request/response handlers, following the package-path naming convention.
	handlersTracerScope = "llm-d-ipp/pkg/handlers"
)

func NewServer(preProcessors []requesthandling.RequestProcessor, profilePicker requesthandling.ProfilePicker,
	profiles map[string]*requesthandling.Profile, postProcessors []requesthandling.ResponseProcessor,
	responseHeadersPostProcessors []requesthandling.ResponseHeadersProcessor) *Server {
	return &Server{
		preProcessors:                 preProcessors,
		profilePicker:                 profilePicker,
		profiles:                      profiles,
		postProcessors:                postProcessors,
		responseHeadersPostProcessors: responseHeadersPostProcessors,
		emptyProfile:                  requesthandling.NewProfile(),
	}
}

// WithEventNotifier sets the event notifier used to feed the data layer.
func (s *Server) WithEventNotifier(n datasource.EventNotifier) *Server {
	s.eventNotifier = n
	return s
}

// Server implements the Envoy external processing server.
// https://www.envoyproxy.io/docs/envoy/latest/api-v3/service/ext_proc/v3/external_processor.proto
type Server struct {
	preProcessors                 []requesthandling.RequestProcessor
	profilePicker                 requesthandling.ProfilePicker
	profiles                      map[string]*requesthandling.Profile
	postProcessors                []requesthandling.ResponseProcessor
	responseHeadersPostProcessors []requesthandling.ResponseHeadersProcessor
	eventNotifier                 datasource.EventNotifier

	emptyProfile *requesthandling.Profile
}

// RequestContext stores context information during the lifetime of an HTTP request.
type RequestContext struct {
	RequestReceivedTimestamp    time.Time
	RequestSentTimestamp        time.Time
	ResponseFirstChunkTimestamp time.Time
	ResponseCompleteTimestamp   time.Time
	ResponseHeadersSent         bool
	Profile                     *requesthandling.Profile
	CycleState                  *plugin.CycleState
	Request                     *requesthandling.InferenceRequest
	Response                    *requesthandling.InferenceResponse
}

// loggerWithSpanContext returns a copy of logger enriched with the trace_id and
// span_id of sc so log lines can be correlated with the corresponding trace. The
// returned bool reports whether sc was valid and enrichment was applied.
func loggerWithSpanContext(logger logr.Logger, sc trace.SpanContext) (logr.Logger, bool) {
	if !sc.IsValid() {
		return logger, false
	}
	return logger.WithValues(
		"trace_id", sc.TraceID().String(),
		"span_id", sc.SpanID().String(),
	), true
}

// httpSpanContextFromHeaders extracts W3C trace context from ext_proc HTTP headers only.
func httpSpanContextFromHeaders(headers *extProcPb.HttpHeaders) trace.SpanContext {
	carrier := propagation.MapCarrier{}
	if headers != nil && headers.Headers != nil {
		for _, header := range headers.Headers.Headers {
			carrier[strings.ToLower(header.Key)] = envoy.GetHeaderValue(header)
		}
	}
	return trace.SpanContextFromContext(
		otel.GetTextMapPropagator().Extract(context.Background(), carrier),
	)
}

// sampledHTTPTraceParent reports whether HTTP headers carry a sampled W3C trace.
// Unsampled values (flags=00) are treated as absent for span parenting so an
// earlier ext_proc hop with tracing disabled cannot block root export downstream.
func sampledHTTPTraceParent(headerSC trace.SpanContext) bool {
	return headerSC.IsValid() && headerSC.IsSampled()
}

// gatewayRequestParentContext prepares the parent context for gateway.request and
// reports whether the span should be started with trace.WithNewRoot().
func gatewayRequestParentContext(streamCtx context.Context, headerSC trace.SpanContext) (context.Context, bool) {
	if sampledHTTPTraceParent(headerSC) {
		return requestTraceContext(streamCtx, headerSC), false
	}
	return requestTraceContext(streamCtx, trace.SpanContext{}), true
}

// requestTraceContext prepares the parent context for the gateway.request server span.
//
// HTTP trace context is applied onto the gRPC stream context so cancellation is preserved.
// When headerSC is invalid, remote SpanContext on the stream is cleared; the caller must
// pass trace.WithNewRoot() when starting gateway.request so parentbased sampling records it.
func requestTraceContext(streamCtx context.Context, headerSC trace.SpanContext) context.Context {
	if headerSC.IsValid() {
		return trace.ContextWithSpanContext(streamCtx, headerSC)
	}
	return trace.ContextWithSpanContext(streamCtx, trace.SpanContext{})
}

func (s *Server) Process(srv extProcPb.ExternalProcessor_ProcessServer) error {
	ctx := srv.Context()

	// gateway.request is started on RequestHeaders: parent to client traceparent when present,
	// otherwise a new root span (trace.WithNewRoot) so parentbased sampling can export it.
	tracer := tracing.Tracer(handlersTracerScope)
	var span trace.Span
	defer func() {
		if span != nil {
			span.End()
		}
	}()

	logger := log.FromContext(ctx)
	loggerVerbose := logger.V(logutil.VERBOSE)
	loggerVerbose.Info("Processing")

	reqCtx := &RequestContext{
		Request:    requesthandling.NewInferenceRequest(),
		Response:   requesthandling.NewInferenceResponse(),
		Profile:    s.emptyProfile, // request is always initialized with an empty profile to avoid nil pointer
		CycleState: plugin.NewCycleState(),
	}
	// TODO set a max cap on these.
	// both requestBody and responseBody accumulate without an upper bound.
	// An arbitrarily large body can OOM the code.
	var requestBody []byte
	var responseBody []byte
	// Envoy can re-deliver the final body chunk after EndOfStream in
	// FULL_DUPLEX_STREAMED mode (observed with >1MB bodies on Envoy 1.35+).
	// Track completion so duplicates are ignored instead of being appended
	// to the already-processed buffer, which corrupts it.
	requestBodyComplete := false
	responseBodyComplete := false

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		req, recvErr := srv.Recv()
		if recvErr == io.EOF || errors.Is(recvErr, context.Canceled) {
			return nil
		}
		if recvErr != nil {
			return status.Errorf(codes.Unknown, "cannot receive stream request: %v", recvErr)
		}

		var responses []*extProcPb.ProcessingResponse
		var err error
		switch v := req.Request.(type) {
		case *extProcPb.ProcessingRequest_RequestHeaders:
			if span == nil {
				headerSC := httpSpanContextFromHeaders(v.RequestHeaders)
				parentCtx, withNewRoot := gatewayRequestParentContext(ctx, headerSC)
				startOpts := []trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindServer)}
				if withNewRoot {
					startOpts = append(startOpts, trace.WithNewRoot())
					if headerSC.IsValid() {
						startOpts = append(startOpts, trace.WithLinks(trace.Link{SpanContext: headerSC}))
					}
				}
				ctx, span = tracer.Start(parentCtx, "gateway.request", startOpts...)
				// Correlate logs with traces: enrich the request logger with the
				// active span's trace_id/span_id and store it back into the context
				// so every downstream log line (handlers, plugins, model selector)
				// can be queried by trace_id alongside the OpenTelemetry spans.
				if enriched, ok := loggerWithSpanContext(logger, span.SpanContext()); ok {
					logger = enriched
					loggerVerbose = logger.V(logutil.VERBOSE)
					ctx = log.IntoContext(ctx, logger)
				}
			}
			if requestId := envoy.ExtractHeaderValue(v, requestIdHeaderKey); len(requestId) > 0 {
				logger = logger.WithValues(requestIdHeaderKey, requestId)
				loggerVerbose = logger.V(logutil.VERBOSE)
				ctx = log.IntoContext(ctx, logger)
			}
			responses = s.HandleRequestHeaders(ctx, reqCtx, v.RequestHeaders)
			loggerVerbose.Info("processing request headers complete")
		case *extProcPb.ProcessingRequest_RequestBody:
			loggerVerbose.Info("Incoming request body chunk", "EoS", v.RequestBody.EndOfStream)
			if requestBodyComplete {
				loggerVerbose.Info("ignoring request body chunk delivered after EndOfStream")
				continue
			}
			requestBody = append(requestBody, v.RequestBody.Body...)
			if !v.RequestBody.EndOfStream {
				continue
			}
			requestBodyComplete = true
			responses, err = s.HandleRequestBody(ctx, reqCtx, requestBody)
			loggerVerbose.Info("processing request body complete")
		case *extProcPb.ProcessingRequest_RequestTrailers:
			if requestBodyComplete {
				responses, err = s.HandleRequestTrailers(v.RequestTrailers)
				break
			}
			// with request trailers, envoy sends the last body chunk without
			// EndOfStream, so the trailers end the body. process it now and reply
			// in the order envoy requires: headers, body without EndOfStream,
			// then trailers.
			requestBodyComplete = true
			responses, err = s.handleRequestBody(ctx, reqCtx, requestBody, false)
			if err == nil {
				var trailersResponses []*extProcPb.ProcessingResponse
				trailersResponses, err = s.HandleRequestTrailers(v.RequestTrailers)
				responses = append(responses, trailersResponses...)
			}
			loggerVerbose.Info("processing request body complete", "trailers", true)
		case *extProcPb.ProcessingRequest_ResponseHeaders:
			responses, err = s.HandleResponseHeaders(ctx, reqCtx, v.ResponseHeaders)
			loggerVerbose.Info("processing response headers complete")
		case *extProcPb.ProcessingRequest_ResponseBody:
			loggerVerbose.Info("Incoming response body chunk", "EoS", v.ResponseBody.EndOfStream)
			if responseBodyComplete {
				loggerVerbose.Info("ignoring response body chunk delivered after EndOfStream")
				continue
			}
			if reqCtx.ResponseFirstChunkTimestamp.IsZero() {
				reqCtx.ResponseFirstChunkTimestamp = time.Now()
			}

			if reqCtx.Profile.NeedsResponseBuffering {
				responseBody = append(responseBody, v.ResponseBody.Body...)
				if !v.ResponseBody.EndOfStream {
					// Keep accumulating — don't send responses or record metrics yet.
					break
				}
				responses, err = s.HandleResponseBody(ctx, reqCtx, responseBody)
				loggerVerbose.Info("processing response body complete")
			} else {
				// Accumulate  Response.Body, so that it can be parsed on EndOfStream
				responseBody = append(responseBody, v.ResponseBody.Body...)
				responses, err = s.HandleResponseChunk(ctx, reqCtx, v.ResponseBody.Body, v.ResponseBody.EndOfStream)
				loggerVerbose.Info("response chunk processing complete")
			}

			if v.ResponseBody.EndOfStream {
				responseBodyComplete = true
				reqCtx.ResponseCompleteTimestamp = time.Now()
				model, _ := reqCtx.Request.Body["model"].(string)
				metrics.RecordRequestTTFT(model, reqCtx.ResponseFirstChunkTimestamp.Sub(reqCtx.RequestReceivedTimestamp))

				// The data layer event contract expects a parsed Response.Body.
				if len(reqCtx.Response.Body) == 0 && len(responseBody) > 0 {
					if err := json.Unmarshal(responseBody, &reqCtx.Response.Body); err != nil {
						if sseBody := parseSSEResponseBody(responseBody); sseBody != nil {
							reqCtx.Response.Body = sseBody
						}
					}
				}

				// Notify the data layer of the completed response.
				s.eventNotifier.Notify(datasource.Event{
					Type: datasource.ResponseEventType,
					Payload: datasource.ResponsePayload{
						Request:    reqCtx.Request,
						Response:   reqCtx.Response,
						CycleState: reqCtx.CycleState,
						Duration:   reqCtx.ResponseCompleteTimestamp.Sub(reqCtx.RequestReceivedTimestamp),
						TTFT:       reqCtx.ResponseFirstChunkTimestamp.Sub(reqCtx.RequestSentTimestamp),
					},
				})
			}
		case *extProcPb.ProcessingRequest_ResponseTrailers:
			responses, err = s.HandleResponseTrailers(v.ResponseTrailers)
		default:
			logger.Error(nil, "unknown Request type", "request", v)
			return status.Error(codes.Unknown, "unknown request type")
		}

		// Handle the err and fire an immediate response.
		if err != nil {
			if logger.V(logutil.DEBUG).Enabled() {
				logger.V(logutil.DEBUG).Error(err, "failed to process request", "request", req)
			} else {
				logger.Error(err, "failed to process request")
			}
			resp, err := errcommon.BuildErrResponse(err)
			if err != nil {
				return err
			}
			if sendErr := srv.Send(resp); sendErr != nil {
				logger.Error(sendErr, "Send failed")
				return status.Errorf(codes.Unknown, "failed to send response back to Envoy: %v", sendErr)
			}
			return nil
		}

		for _, resp := range responses {
			if err := srv.Send(resp); err != nil {
				logger.Error(err, "send failed")
				return status.Errorf(codes.Unknown, "failed to send response back to Envoy: %v", err)
			}
		}
	}
}
