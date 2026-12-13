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

package modelselector

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/interface/datalayer"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/interface/modelselector"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/interface/plugin"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/interface/requesthandling"
)

type testFilter struct {
	typedName plugin.TypedName
	filterFn  func(models []datalayer.Model) []datalayer.Model
	callCount int
}

func (f *testFilter) TypedName() plugin.TypedName { return f.typedName }
func (f *testFilter) Filter(_ context.Context, _ *plugin.CycleState, _ *requesthandling.InferenceRequest, models []datalayer.Model) []datalayer.Model {
	f.callCount++
	if f.filterFn != nil {
		return f.filterFn(models)
	}
	return models
}

type testScorer struct {
	typedName plugin.TypedName
	scoreFn   func(models []datalayer.Model) map[datalayer.Model]float64
	callCount int
}

func (s *testScorer) TypedName() plugin.TypedName { return s.typedName }
func (s *testScorer) Score(_ context.Context, _ *plugin.CycleState, _ *requesthandling.InferenceRequest, models []datalayer.Model) map[datalayer.Model]float64 {
	s.callCount++
	if s.scoreFn != nil {
		return s.scoreFn(models)
	}
	scores := make(map[datalayer.Model]float64, len(models))
	for _, m := range models {
		scores[m] = 0.5
	}
	return scores
}

type testPicker struct {
	typedName plugin.TypedName
	callCount int
}

func (p *testPicker) TypedName() plugin.TypedName { return p.typedName }
func (p *testPicker) Pick(_ context.Context, _ *plugin.CycleState, scoredModels []*modelselector.ScoredModel) *modelselector.PipelineRunResult {
	p.callCount++
	if len(scoredModels) == 0 {
		return nil
	}
	best := scoredModels[0]
	for _, sm := range scoredModels[1:] {
		if sm.Score > best.Score {
			best = sm
		}
	}
	return &modelselector.PipelineRunResult{TargetModel: best.Model}
}

// TestRunPickerPlugin_Span verifies that runPickerPlugin emits a
// "plugin.<type>" span carrying the plugin and picker attributes, including the
// selected model.
func TestRunPickerPlugin_Span(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	origTP := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(origTP) })

	picker := &testPicker{typedName: plugin.TypedName{Type: "test-picker", Name: "max-score"}}
	pipeline := NewModelSelectorPipeline().WithPicker(picker)

	scoredModels := map[string]*modelselector.ScoredModel{
		"model-a": {Model: datalayer.NewModel("model-a"), Score: 0.2},
		"model-b": {Model: datalayer.NewModel("model-b"), Score: 0.9},
	}

	result := pipeline.runPickerPlugin(context.Background(), plugin.NewCycleState(), scoredModels)
	if result == nil || result.TargetModel == nil {
		t.Fatalf("runPickerPlugin returned no target model")
	}
	if got := result.TargetModel.GetName(); got != "model-b" {
		t.Fatalf("selected model = %q, want %q", got, "model-b")
	}

	span := findSpanByName(t, recorder.Ended(), "plugin.test-picker")
	attrs := attrMap(span.Attributes())

	wantStrings := map[attribute.Key]string{
		"llm_d.plugin.extension_point": pickerExtensionPoint,
		"llm_d.plugin.type":            "test-picker",
		"llm_d.plugin.name":            "max-score",
		"llm_d.picker.selected_model":  "model-b",
	}
	for k, want := range wantStrings {
		if got := attrs[k].AsString(); got != want {
			t.Errorf("attribute %q = %q, want %q", k, got, want)
		}
	}
	if got := attrs["llm_d.picker.candidate_count"].AsInt64(); got != 2 {
		t.Errorf("candidate_count = %d, want 2", got)
	}
}

// findSpanByName returns the single ended span with the given name, failing the
// test if there is not exactly one.
func findSpanByName(t *testing.T, spans []sdktrace.ReadOnlySpan, name string) sdktrace.ReadOnlySpan {
	t.Helper()
	var match sdktrace.ReadOnlySpan
	count := 0
	for _, s := range spans {
		if s.Name() == name {
			match = s
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 span named %q, got %d", name, count)
	}
	return match
}

// attrMap indexes a span's attributes by key for easy lookup.
func attrMap(kvs []attribute.KeyValue) map[attribute.Key]attribute.Value {
	m := make(map[attribute.Key]attribute.Value, len(kvs))
	for _, kv := range kvs {
		m[kv.Key] = kv.Value
	}
	return m
}

func TestPipelineRun(t *testing.T) {
	modelA := datalayer.NewModel("model-a")
	modelB := datalayer.NewModel("model-b")
	modelC := datalayer.NewModel("model-c")

	tests := []struct {
		name      string
		models    []datalayer.Model
		filter    *testFilter
		scorer    *testScorer
		wantModel string
		wantErr   bool
	}{
		{
			name:   "basic selection with scorer",
			models: []datalayer.Model{modelA, modelB, modelC},
			scorer: &testScorer{
				typedName: plugin.TypedName{Type: "test-scorer", Name: "cost"},
				scoreFn: func(models []datalayer.Model) map[datalayer.Model]float64 {
					scores := make(map[datalayer.Model]float64)
					for _, m := range models {
						switch m.GetName() {
						case "model-a":
							scores[m] = 0.9
						case "model-b":
							scores[m] = 0.3
						case "model-c":
							scores[m] = 0.6
						}
					}
					return scores
				},
			},
			wantModel: "model-a",
		},
		{
			name:   "filter removes models before scoring",
			models: []datalayer.Model{modelA, modelB, modelC},
			filter: &testFilter{
				typedName: plugin.TypedName{Type: "test-filter", Name: "availability"},
				filterFn: func(models []datalayer.Model) []datalayer.Model {
					var result []datalayer.Model
					for _, m := range models {
						if m.GetName() != "model-a" {
							result = append(result, m)
						}
					}
					return result
				},
			},
			scorer: &testScorer{
				typedName: plugin.TypedName{Type: "test-scorer", Name: "cost"},
				scoreFn: func(models []datalayer.Model) map[datalayer.Model]float64 {
					scores := make(map[datalayer.Model]float64)
					for _, m := range models {
						switch m.GetName() {
						case "model-b":
							scores[m] = 0.3
						case "model-c":
							scores[m] = 0.8
						}
					}
					return scores
				},
			},
			wantModel: "model-c",
		},
		{
			name:   "all models filtered returns error",
			models: []datalayer.Model{modelA, modelB},
			filter: &testFilter{
				typedName: plugin.TypedName{Type: "test-filter", Name: "block-all"},
				filterFn: func(_ []datalayer.Model) []datalayer.Model {
					return []datalayer.Model{}
				},
			},
			wantErr: true,
		},
		{
			name:      "picker runs with zero scores when no scorers configured",
			models:    []datalayer.Model{modelA, modelB},
			wantModel: "", // any model is valid since all have score 0
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			picker := &testPicker{typedName: plugin.TypedName{Type: "test-picker", Name: "max-score"}}
			pipeline := NewModelSelectorPipeline().WithPicker(picker)

			if tt.filter != nil {
				if err := pipeline.AddPlugins(tt.filter); err != nil {
					t.Fatalf("AddPlugins(filter) failed: %v", err)
				}
			}
			if tt.scorer != nil {
				if err := pipeline.AddPlugins(NewWeightedScorer(tt.scorer, 1.0)); err != nil {
					t.Fatalf("AddPlugins(scorer) failed: %v", err)
				}
			}

			result, err := pipeline.Run(context.Background(), requesthandling.NewInferenceRequest(), plugin.NewCycleState(), tt.models)

			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if result == nil {
				t.Fatal("expected result, got nil")
			}
			if tt.wantModel != "" && result.TargetModel.GetName() != tt.wantModel {
				t.Errorf("expected model %q, got %q", tt.wantModel, result.TargetModel.GetName())
			}
		})
	}
}

// TestRun_MarksRoutedRequests verifies that Run records in the CycleState
// whether it chose the model: routed when two or more models pass the filters,
// as for an "auto" request, and not routed when one does, as for a request
// that names its model.
func TestRun_MarksRoutedRequests(t *testing.T) {
	modelA := datalayer.NewModel("model-a")
	modelB := datalayer.NewModel("model-b")
	onlyModelA := &testFilter{
		typedName: plugin.TypedName{Type: "test-filter", Name: "only-model-a"},
		filterFn: func(models []datalayer.Model) []datalayer.Model {
			var result []datalayer.Model
			for _, m := range models {
				if m.GetName() == "model-a" {
					result = append(result, m)
				}
			}
			return result
		},
	}

	tests := []struct {
		name       string
		filter     *testFilter
		wantRouted bool
	}{
		{name: "two candidates", wantRouted: true},
		{name: "one candidate after the filters", filter: onlyModelA, wantRouted: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pipeline := NewModelSelectorPipeline().WithPicker(&testPicker{typedName: plugin.TypedName{Type: "test-picker", Name: "max-score"}})
			if tt.filter != nil {
				if err := pipeline.AddPlugins(tt.filter); err != nil {
					t.Fatalf("AddPlugins(filter) failed: %v", err)
				}
			}
			cycleState := plugin.NewCycleState()
			if _, err := pipeline.Run(context.Background(), requesthandling.NewInferenceRequest(), cycleState, []datalayer.Model{modelA, modelB}); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			routed, err := plugin.ReadCycleStateKey[bool](cycleState, modelselector.RoutedCycleStateKey)
			if err != nil {
				t.Fatalf("read %s: %v", modelselector.RoutedCycleStateKey, err)
			}
			if routed != tt.wantRouted {
				t.Errorf("routed = %t, want %t", routed, tt.wantRouted)
			}
		})
	}
}

func TestScoreWeightAccumulation(t *testing.T) {
	modelA := datalayer.NewModel("model-a")
	modelB := datalayer.NewModel("model-b")

	scorer1 := &testScorer{
		typedName: plugin.TypedName{Type: "test-scorer", Name: "cost"},
		scoreFn: func(models []datalayer.Model) map[datalayer.Model]float64 {
			scores := make(map[datalayer.Model]float64)
			for _, m := range models {
				if m.GetName() == "model-a" {
					scores[m] = 1.0
				} else {
					scores[m] = 0.0
				}
			}
			return scores
		},
	}
	scorer2 := &testScorer{
		typedName: plugin.TypedName{Type: "test-scorer", Name: "latency"},
		scoreFn: func(models []datalayer.Model) map[datalayer.Model]float64 {
			scores := make(map[datalayer.Model]float64)
			for _, m := range models {
				if m.GetName() == "model-a" {
					scores[m] = 0.0
				} else {
					scores[m] = 1.0
				}
			}
			return scores
		},
	}

	// cost weight=3, latency weight=1 → model-a should win (3*1.0 + 1*0.0 = 3.0 vs 3*0.0 + 1*1.0 = 1.0)
	picker := &testPicker{typedName: plugin.TypedName{Type: "test-picker", Name: "max-score"}}
	pipeline := NewModelSelectorPipeline().WithPicker(picker)
	if err := pipeline.AddPlugins(NewWeightedScorer(scorer1, 3.0), NewWeightedScorer(scorer2, 1.0)); err != nil {
		t.Fatalf("AddPlugins failed: %v", err)
	}

	result, err := pipeline.Run(context.Background(), requesthandling.NewInferenceRequest(), plugin.NewCycleState(), []datalayer.Model{modelA, modelB})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.TargetModel.GetName() != "model-a" {
		t.Errorf("expected model-a (higher weighted score), got %q", result.TargetModel.GetName())
	}
}

func TestScoreRangeEnforcement(t *testing.T) {
	tests := []struct {
		name  string
		score float64
		want  float64
	}{
		{"normal score", 0.5, 0.5},
		{"zero score", 0.0, 0.0},
		{"max score", 1.0, 1.0},
		{"negative score clamped to 0", -0.5, 0.0},
		{"score above 1 clamped to 1", 1.5, 1.0},
		{"large negative clamped to 0", -100.0, 0.0},
		{"large positive clamped to 1", 100.0, 1.0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := enforceScoreRange(tt.score)
			if got != tt.want {
				t.Errorf("enforceScoreRange(%f) = %f, want %f", tt.score, got, tt.want)
			}
		})
	}
}

func TestAddPlugins(t *testing.T) {
	t.Run("scorer without weight returns error", func(t *testing.T) {
		pipeline := NewModelSelectorPipeline()
		scorer := &testScorer{typedName: plugin.TypedName{Type: "test-scorer", Name: "cost"}}
		err := pipeline.AddPlugins(scorer)
		if err == nil {
			t.Fatal("expected error for scorer without weight")
		}
	})

	t.Run("duplicate picker returns error", func(t *testing.T) {
		pipeline := NewModelSelectorPipeline()
		picker1 := &testPicker{typedName: plugin.TypedName{Type: "test-picker", Name: "first"}}
		picker2 := &testPicker{typedName: plugin.TypedName{Type: "test-picker", Name: "second"}}
		if err := pipeline.AddPlugins(picker1); err != nil {
			t.Fatalf("first picker should succeed: %v", err)
		}
		err := pipeline.AddPlugins(picker2)
		if err == nil {
			t.Fatal("expected error for duplicate picker")
		}
	})

	t.Run("weighted scorer registered correctly", func(t *testing.T) {
		pipeline := NewModelSelectorPipeline()
		scorer := &testScorer{typedName: plugin.TypedName{Type: "test-scorer", Name: "cost"}}
		ws := NewWeightedScorer(scorer, 2.0)
		if err := pipeline.AddPlugins(ws); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(pipeline.scorers) != 1 {
			t.Errorf("expected 1 scorer, got %d", len(pipeline.scorers))
		}
		if pipeline.scorers[0].Weight() != 2.0 {
			t.Errorf("expected weight 2.0, got %f", pipeline.scorers[0].Weight())
		}
	})
}
