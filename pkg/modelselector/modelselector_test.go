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
	"reflect"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/interface/datalayer"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/interface/plugin"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/interface/requesthandling"
)

func TestSelect(t *testing.T) {
	modelA := datalayer.NewModel("model-a")
	modelB := datalayer.NewModel("model-b")

	tests := []struct {
		name      string
		models    []datalayer.Model
		wantModel string
		wantErr   bool
	}{
		{
			name:      "selects best model",
			models:    []datalayer.Model{modelA, modelB},
			wantModel: "model-a",
		},
		{
			name:    "no candidates returns error",
			models:  []datalayer.Model{},
			wantErr: true,
		},
		{
			name:    "nil candidates returns error",
			models:  nil,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scorer := &testScorer{
				typedName: plugin.TypedName{Type: "test-scorer", Name: "cost"},
				scoreFn: func(models []datalayer.Model) map[datalayer.Model]float64 {
					scores := make(map[datalayer.Model]float64)
					for _, m := range models {
						if m.GetName() == "model-a" {
							scores[m] = 0.9
						} else {
							scores[m] = 0.1
						}
					}
					return scores
				},
			}
			picker := &testPicker{typedName: plugin.TypedName{Type: "test-picker", Name: "max-score"}}

			pipeline := NewModelSelectorPipeline().WithPicker(picker)
			if err := pipeline.AddPlugins(NewWeightedScorer(scorer, 1.0)); err != nil {
				t.Fatalf("AddPlugins failed: %v", err)
			}

			selector := NewModelSelector(pipeline)

			result, err := selector.Select(context.Background(), requesthandling.NewInferenceRequest(), plugin.NewCycleState(), tt.models)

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
			if result.TargetModel.GetName() != tt.wantModel {
				t.Errorf("expected model %q, got %q", tt.wantModel, result.TargetModel.GetName())
			}
		})
	}
}

func TestSelectWithFilterAndScorer(t *testing.T) {
	modelA := datalayer.NewModel("llama-70b")
	modelB := datalayer.NewModel("llama-8b")
	modelC := datalayer.NewModel("mistral-7b")

	filter := &testFilter{
		typedName: plugin.TypedName{Type: "test-filter", Name: "rate-limit"},
		filterFn: func(models []datalayer.Model) []datalayer.Model {
			var result []datalayer.Model
			for _, m := range models {
				if m.GetName() != "mistral-7b" {
					result = append(result, m)
				}
			}
			return result
		},
	}

	scorer := &testScorer{
		typedName: plugin.TypedName{Type: "test-scorer", Name: "cost"},
		scoreFn: func(models []datalayer.Model) map[datalayer.Model]float64 {
			scores := make(map[datalayer.Model]float64)
			for _, m := range models {
				switch m.GetName() {
				case "llama-70b":
					scores[m] = 0.3
				case "llama-8b":
					scores[m] = 0.9
				}
			}
			return scores
		},
	}

	picker := &testPicker{typedName: plugin.TypedName{Type: "test-picker", Name: "max-score"}}

	pipeline := NewModelSelectorPipeline().WithPicker(picker)
	if err := pipeline.AddPlugins(filter, NewWeightedScorer(scorer, 1.0)); err != nil {
		t.Fatalf("AddPlugins failed: %v", err)
	}

	selector := NewModelSelector(pipeline)

	result, err := selector.Select(context.Background(), requesthandling.NewInferenceRequest(), plugin.NewCycleState(), []datalayer.Model{modelA, modelB, modelC})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.TargetModel.GetName() != "llama-8b" {
		t.Errorf("expected llama-8b (cheapest after filtering), got %q", result.TargetModel.GetName())
	}

	if filter.callCount != 1 {
		t.Errorf("expected filter called once, got %d", filter.callCount)
	}
	if scorer.callCount != 1 {
		t.Errorf("expected scorer called once, got %d", scorer.callCount)
	}
	if picker.callCount != 1 {
		t.Errorf("expected picker called once, got %d", picker.callCount)
	}
}

// TestSelect_SpanAttributes pins the emitted attribute names and types. The
// names are literals so that a registry change cannot rename them unnoticed.
func TestSelect_SpanAttributes(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	origTP := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	t.Cleanup(func() { otel.SetTracerProvider(origTP) })

	pipeline := NewModelSelectorPipeline()
	if err := pipeline.AddPlugins(
		&testFilter{
			typedName: plugin.TypedName{Type: "test-filter", Name: "f"},
			filterFn:  func(models []datalayer.Model) []datalayer.Model { return models[:1] },
		},
		NewWeightedScorer(&testScorer{typedName: plugin.TypedName{Type: "test-scorer", Name: "s"}}, 2),
		&testPicker{typedName: plugin.TypedName{Type: "test-picker", Name: "p"}},
	); err != nil {
		t.Fatalf("AddPlugins: %v", err)
	}
	request := requesthandling.NewInferenceRequest()
	request.Body["model"] = "model-b"

	models := []datalayer.Model{datalayer.NewModel("model-a"), datalayer.NewModel("model-b")}
	if _, err := NewModelSelector(pipeline).Select(context.Background(), request, plugin.NewCycleState(), models); err != nil {
		t.Fatalf("Select: %v", err)
	}

	want := map[string][]attribute.KeyValue{
		"model_selector": {
			attribute.Int("llm_d.model_selector.candidate_count", 2),
			attribute.String("llm_d.model_selector.requested_model", "model-b"),
			attribute.String("llm_d.model_selector.selected_model", "model-a"),
		},
		"plugin.f/test-filter": {
			attribute.String("llm_d.plugin.extension_point", "ModelSelectorFilter"),
			attribute.String("llm_d.plugin.type", "test-filter"),
			attribute.String("llm_d.plugin.name", "f"),
			attribute.Int("llm_d.filter.candidates_in", 2),
			attribute.Int("llm_d.filter.candidates_out", 1),
		},
		"plugin.s/test-scorer": {
			attribute.String("llm_d.plugin.extension_point", "ModelSelectorScorer"),
			attribute.String("llm_d.plugin.type", "test-scorer"),
			attribute.String("llm_d.plugin.name", "s"),
			attribute.Int("llm_d.scorer.candidate_count", 1),
			attribute.Float64("llm_d.scorer.weight", 2),
		},
		"plugin.test-picker": {
			attribute.String("llm_d.plugin.extension_point", "ModelSelectorPicker"),
			attribute.String("llm_d.plugin.type", "test-picker"),
			attribute.String("llm_d.plugin.name", "p"),
			attribute.Int("llm_d.picker.candidate_count", 1),
			attribute.String("llm_d.picker.selected_model", "model-a"),
		},
	}
	for name, attrs := range want {
		if got := findSpanByName(t, recorder.Ended(), name).Attributes(); !reflect.DeepEqual(got, attrs) {
			t.Errorf("%s attributes = %v, want %v", name, got, attrs)
		}
	}

	events := findSpanByName(t, recorder.Ended(), "plugin.s/test-scorer").Events()
	wantScore := []attribute.KeyValue{
		attribute.String("llm_d.scorer.target", "model-a"),
		attribute.Float64("llm_d.scorer.score", 0.5),
	}
	if len(events) != 1 || !reflect.DeepEqual(events[0].Attributes, wantScore) {
		t.Errorf("score events = %v, want one with %v", events, wantScore)
	}
}
