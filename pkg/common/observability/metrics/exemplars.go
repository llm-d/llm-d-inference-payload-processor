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

package metrics

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/trace"
)

// Exemplar label names, the same as llm-d-router's. Grafana links an exemplar
// to its trace by the trace_id label name, so don't rename it.
const (
	ExemplarTraceIDLabel = "trace_id"
	ExemplarSpanIDLabel  = "span_id"
)

// ObserveWithTraceExemplar records value and attaches the trace in ctx as a
// Prometheus exemplar, so a point on a latency graph links to the request's
// trace. It follows llm-d-router's helper of the same name.
//
// An unsampled span attaches nothing: no trace was exported for it, so the link
// would go nowhere. span_id is only added for a recording span, one this process
// started and exports; a sampled span context propagated from a caller gets
// trace_id alone. Exemplars reach a scrape only in the OpenMetrics format.
func ObserveWithTraceExemplar(ctx context.Context, observer prometheus.Observer, value float64) {
	spanCtx := trace.SpanContextFromContext(ctx)
	exemplarObserver, ok := observer.(prometheus.ExemplarObserver)
	if !ok || !spanCtx.IsSampled() {
		observer.Observe(value)
		return
	}
	// trace_id and span_id together are 63 runes, under the 128-rune exemplar limit.
	labels := prometheus.Labels{ExemplarTraceIDLabel: spanCtx.TraceID().String()}
	if trace.SpanFromContext(ctx).IsRecording() {
		labels[ExemplarSpanIDLabel] = spanCtx.SpanID().String()
	}
	exemplarObserver.ObserveWithExemplar(value, labels)
}
