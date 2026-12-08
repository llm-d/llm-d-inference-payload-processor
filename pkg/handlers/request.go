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
	"fmt"
	"strconv"
	"strings"
	"time"

	eppb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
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

// HandleRequestHeaders extracts request headers into reqCtx and returns
// the ext-proc header response.
func (s *Server) HandleRequestHeaders(ctx context.Context, reqCtx *RequestContext, headers *eppb.HttpHeaders) []*eppb.ProcessingResponse {
	reqCtx.RequestReceivedTimestamp = time.Now()

	if headers != nil && headers.Headers != nil {
		for _, header := range headers.Headers.Headers {
			// Normalize keys to lowercase so later case-insensitive lookups and
			// mutations (e.g. the trace context injection below) overwrite the
			// upstream header instead of producing a case-differentiated duplicate.
			reqCtx.Request.Headers[strings.ToLower(header.Key)] = envoy.GetHeaderValue(header)
		}
	}

	injectTraceContextHeaders(ctx, reqCtx)

	if !headers.GetEndOfStream() {
		log.FromContext(ctx).V(logutil.VERBOSE).Info("captured request headers, deferring response until body arrives...")
		return nil
	}
	// EndOfStream means no body is expected, return HeadersResponse immediately
	headersResponse := &eppb.HeadersResponse{}
	if len(reqCtx.Request.MutatedHeaders()) > 0 || len(reqCtx.Request.RemovedHeaders()) > 0 {
		headersResponse.Response = &eppb.CommonResponse{
			HeaderMutation: &eppb.HeaderMutation{
				SetHeaders:    envoy.GenerateHeadersMutation(reqCtx.Request.MutatedHeaders()),
				RemoveHeaders: reqCtx.Request.RemovedHeaders(),
			},
		}
	}
	return []*eppb.ProcessingResponse{
		{
			Response: &eppb.ProcessingResponse_RequestHeaders{
				RequestHeaders: headersResponse,
			},
		},
	}
}

// HandleRequestBody parses the raw body bytes into reqCtx.Request.Body and processes the request.
func (s *Server) HandleRequestBody(ctx context.Context, reqCtx *RequestContext, requestBodyBytes []byte) ([]*eppb.ProcessingResponse, error) {
	return s.handleRequestBody(ctx, reqCtx, requestBodyBytes, true)
}

// handleRequestBody processes the complete request body. endOfStream marks the
// last streamed body chunk as the end of the request. it is false when request
// trailers follow the body, because the trailers end the stream then.
func (s *Server) handleRequestBody(ctx context.Context, reqCtx *RequestContext, requestBodyBytes []byte, endOfStream bool) ([]*eppb.ProcessingResponse, error) {
	var ret []*eppb.ProcessingResponse

	if err := json.Unmarshal(requestBodyBytes, &reqCtx.Request.Body); err != nil {
		return nil, errcommon.Error{Code: errcommon.BadRequest, Msg: fmt.Sprintf("failed to parse request body: %v", err)}
	}

	if err := s.runRequestPlugins(ctx, reqCtx.CycleState, reqCtx.Request, s.preProcessors); err != nil {
		return nil, err
	}

	var err error
	reqCtx.Profile, err = s.profilePicker.Pick(ctx, reqCtx.CycleState, reqCtx.Request, s.profiles)
	if err != nil {
		return nil, errcommon.Error{Code: errcommon.Internal, Msg: fmt.Sprintf("failed to pick a profile: %v", err)}
	}
	if err := s.runRequestPlugins(ctx, reqCtx.CycleState, reqCtx.Request, reqCtx.Profile.RequestPlugins); err != nil {
		return nil, err
	}

	bodyMutated := reqCtx.Request.BodyMutated()
	var mutatedBodyBytes []byte
	if bodyMutated {
		var err error
		mutatedBodyBytes, err = json.Marshal(reqCtx.Request.Body)
		if err != nil {
			return nil, err
		}
		reqCtx.Request.SetHeader(contentLengthHeader, strconv.Itoa(len(mutatedBodyBytes)))
	} else {
		// Always set Content-Length to inform Envoy of the body size that will follow
		reqCtx.Request.SetHeader(contentLengthHeader, strconv.Itoa(len(requestBodyBytes)))
	}

	// Notify the data layer of the incoming request after headers are fully formed.
	s.eventNotifier.Notify(datasource.Event{
		Type:    datasource.RequestEventType,
		Payload: datasource.RequestPayload{Request: reqCtx.Request, CycleState: reqCtx.CycleState},
	})

	metrics.RecordSuccessCounter()
	reqCtx.RequestSentTimestamp = time.Now()

	ret = append(ret, &eppb.ProcessingResponse{
		Response: &eppb.ProcessingResponse_RequestHeaders{
			RequestHeaders: &eppb.HeadersResponse{
				Response: &eppb.CommonResponse{
					ClearRouteCache: true,
					HeaderMutation: &eppb.HeaderMutation{
						SetHeaders:    envoy.GenerateHeadersMutation(reqCtx.Request.MutatedHeaders()),
						RemoveHeaders: reqCtx.Request.RemovedHeaders(),
					},
				},
			},
		},
	})
	if bodyMutated {
		ret = addStreamedBodyResponse(ret, mutatedBodyBytes, endOfStream)
	} else {
		ret = addStreamedBodyResponse(ret, requestBodyBytes, endOfStream)
	}
	return ret, nil
}

// runRequestPlugins executes request plugins in the order they were registered.
func (s *Server) runRequestPlugins(ctx context.Context, cycleState *plugin.CycleState, request *requesthandling.InferenceRequest,
	reqPlugins []requesthandling.RequestProcessor) error {
	logger := log.FromContext(ctx).V(logutil.DEFAULT)

	// Cache verbose logger and check Enabled() once to avoid per-iteration
	// allocations from argument boxing when logging at that level is disabled.
	verboseLogger := logger.V(logutil.VERBOSE)
	verboseEnabled := verboseLogger.Enabled()

	// Stage span grouping the per-plugin spans under gateway.request.
	tracer := tracing.Tracer(handlersTracerScope)
	ctx, stageSpan := tracer.Start(ctx, "request_plugins", trace.WithSpanKind(trace.SpanKindInternal))
	defer stageSpan.End()

	for _, reqPlugin := range reqPlugins {
		typedName := reqPlugin.TypedName()
		if verboseEnabled {
			verboseLogger.Info("Executing request plugin", "plugin", typedName)
		}
		if err := s.runRequestPlugin(ctx, tracer, cycleState, request, reqPlugin, typedName); err != nil {
			logger.Error(err, "Failed to execute request plugin", "plugin", typedName)
			return err
		}
	}

	return nil
}

// runRequestPlugin executes a single request plugin inside its own span,
// scoping the span's lifetime to this call so `defer span.End()` covers
// exactly the one plugin invocation.
func (s *Server) runRequestPlugin(ctx context.Context, tracer trace.Tracer, cycleState *plugin.CycleState,
	request *requesthandling.InferenceRequest, reqPlugin requesthandling.RequestProcessor, typedName plugin.TypedName) error {
	pluginCtx, span := tracer.Start(ctx, "plugin."+typedName.String(),
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(
			attribute.String("llm_d.plugin.extension_point", requestPluginExtensionPoint),
			attribute.String("llm_d.plugin.type", typedName.Type),
			attribute.String("llm_d.plugin.name", typedName.Name),
		))
	defer span.End()

	before := time.Now()
	err := reqPlugin.ProcessRequest(pluginCtx, cycleState, request)
	metrics.RecordPluginProcessingLatency(requestPluginExtensionPoint, typedName.Type, typedName.Name, time.Since(before))
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return err
	}

	return nil
}

func addStreamedBodyResponse(responses []*eppb.ProcessingResponse, requestBodyBytes []byte, endOfStream bool) []*eppb.ProcessingResponse {
	commonResponses := envoy.BuildChunkedBodyResponses(requestBodyBytes, endOfStream)
	for _, commonResp := range commonResponses {
		responses = append(responses, &eppb.ProcessingResponse{
			Response: &eppb.ProcessingResponse_RequestBody{
				RequestBody: &eppb.BodyResponse{
					Response: commonResp,
				},
			},
		})
	}
	return responses
}

// injectTraceContextHeaders adds W3C trace headers for downstream filters only when
// the active span is recording. Non-recording spans (e.g. payload-pre-processing
// with --tracing=false) must not synthesize traceparent flags=00 for later ext_proc hops.
func injectTraceContextHeaders(ctx context.Context, reqCtx *RequestContext) {
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		return
	}
	traceCarrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, traceCarrier)
	for key, value := range traceCarrier {
		// Normalize keys to lowercase; HTTP/2 (used by ext_proc) requires
		// lowercase header names, and a non-W3C propagator may emit mixed case.
		reqCtx.Request.SetHeader(strings.ToLower(key), value)
	}
}

// HandleRequestTrailers handles request trailers.
func (s *Server) HandleRequestTrailers(trailers *eppb.HttpTrailers) ([]*eppb.ProcessingResponse, error) {
	return []*eppb.ProcessingResponse{
		{
			Response: &eppb.ProcessingResponse_RequestTrailers{
				RequestTrailers: &eppb.TrailersResponse{},
			},
		},
	}, nil
}
