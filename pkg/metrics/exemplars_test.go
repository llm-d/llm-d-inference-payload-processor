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
	"maps"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	metricsutil "github.com/llm-d/llm-d-inference-payload-processor/pkg/common/observability/metrics"
)

// histogramExemplar returns the sample count of the family's series that has a
// label with value (any series when value is empty) and the labels of the
// exemplar it carries, or nil if it carries none.
func histogramExemplar(t *testing.T, family, value string) (uint64, map[string]string) {
	t.Helper()
	families, err := crmetrics.Registry.Gather()
	require.NoError(t, err)
	for _, mf := range families {
		if mf.GetName() != family {
			continue
		}
		for _, m := range mf.GetMetric() {
			matched := value == ""
			for _, l := range m.GetLabel() {
				matched = matched || l.GetValue() == value
			}
			if !matched {
				continue
			}
			var labels map[string]string
			for _, b := range m.GetHistogram().GetBucket() {
				if e := b.GetExemplar(); e != nil {
					labels = map[string]string{}
					for _, l := range e.GetLabel() {
						labels[l.GetName()] = l.GetValue()
					}
				}
			}
			return m.GetHistogram().GetSampleCount(), labels
		}
	}
	t.Fatalf("no %s series with label value %q", family, value)
	return 0, nil
}

func TestLatencyHistogramsCarryTraceExemplars(t *testing.T) {
	Register()
	t.Cleanup(func() {
		pluginProcessingLatencies.Reset()
		modelSelectorE2ELatency.Reset()
		requestTTFT.Reset()
	})
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	recording, span := tp.Tracer("exemplar-test").Start(context.Background(), "gateway.request")
	defer span.End()
	both := map[string]string{
		metricsutil.ExemplarTraceIDLabel: span.SpanContext().TraceID().String(),
		metricsutil.ExemplarSpanIDLabel:  span.SpanContext().SpanID().String(),
	}

	remoteTraceID := trace.TraceID{0x4b, 0xf9, 0x2f, 0x35}
	remote := func(flags trace.TraceFlags) context.Context {
		return trace.ContextWithRemoteSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
			TraceID:    remoteTraceID,
			SpanID:     trace.SpanID{0x01},
			TraceFlags: flags,
		}))
	}

	for _, tc := range []struct {
		name string
		ctx  context.Context
		want map[string]string
	}{
		{name: "recording span", ctx: recording, want: both},
		{
			// A sampled trace with no span of this process: the span ID would name
			// a span IPP never exported.
			name: "propagated span",
			ctx:  remote(trace.FlagsSampled),
			want: map[string]string{metricsutil.ExemplarTraceIDLabel: remoteTraceID.String()},
		},
		// No trace was exported, so a link would go nowhere.
		{name: "unsampled span", ctx: remote(0)},
		{name: "no span", ctx: context.Background()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			RecordRequestTTFT(tc.ctx, tc.name, 300*time.Millisecond)

			count, got := histogramExemplar(t, "ipp_request_ttft_seconds", tc.name)
			require.Equal(t, uint64(1), count, "the observation is recorded either way")
			require.True(t, maps.Equal(got, tc.want), "exemplar labels = %v, want %v", got, tc.want)
		})
	}

	// The plugin and model selection histograms take the exemplar the same way.
	RecordPluginProcessingLatency(recording, "Request", "ExemplarPlugin", "exemplar-plugin", time.Millisecond)
	_, got := histogramExemplar(t, "ipp_plugin_duration_seconds", "exemplar-plugin")
	require.Equal(t, both, got)

	RecordModelSelectorE2ELatency(recording, time.Millisecond)
	_, got = histogramExemplar(t, "ipp_model_selector_e2e_duration_seconds", "")
	require.Equal(t, both, got)
}
