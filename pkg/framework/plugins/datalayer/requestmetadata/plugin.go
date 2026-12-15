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

package requestmetadata

import (
	"context"
	"encoding/json"

	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/interface/datalayer"
	dlsrc "github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/interface/datalayer/datasource"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/interface/plugin"
)

const (
	// PluginType is the identifier used when registering this extractor.
	PluginType = "request-metadata-extractor"

	// RequestMetadataAttributeKey is the attribute key written to each model's attribute store.
	RequestMetadataAttributeKey = "request-metadata"
)

// compile-time interface assertion
var _ dlsrc.Extractor = &RequestMetadataExtractor{}

// ExtractorFactory creates a RequestMetadataExtractor wired to the shared DataStore.
func ExtractorFactory(name string, _ json.RawMessage, h plugin.Handle) (plugin.Plugin, error) {
	return NewRequestMetadataExtractor(h.Datastore()).WithName(name), nil
}

// RequestMetadataCount holds in-flight request and token counts for one model.
type RequestMetadataCount struct {
	Requests int64
	Tokens   int64
}

func (r RequestMetadataCount) Clone() datalayer.Cloneable { return r }

// RequestMetadataExtractor tracks in-flight request counts and token sums per model.
// It writes RequestMetadataCount to the RequestMetadataAttributeKey attribute of models.
// A request event adds its model to the datastore if needed; a response event only
// updates a model that is still there.
//
// Extract is assumed to be called from a single goroutine (the NotificationSource event loop).
// If parallel dispatch is introduced, add a sync.Mutex around counters and the DataStore write.
//
// TODO: counters leak if a request fails without a corresponding ResponseEventType (e.g. connection
// drop, upstream error, context cancellation). The call site should fire a
// synthetic ResponseEventType in its error/EOF path to keep counts accurate.
type RequestMetadataExtractor struct {
	typedName plugin.TypedName
	ds        datalayer.Datastore
	counters  map[string]RequestMetadataCount
}

func NewRequestMetadataExtractor(ds datalayer.Datastore) *RequestMetadataExtractor {
	return &RequestMetadataExtractor{
		typedName: plugin.TypedName{Type: PluginType, Name: PluginType},
		ds:        ds,
		counters:  make(map[string]RequestMetadataCount),
	}
}

func (e *RequestMetadataExtractor) TypedName() plugin.TypedName { return e.typedName }

// WithName sets the instance name, used by the factory when the plugin is configured by name.
func (e *RequestMetadataExtractor) WithName(name string) *RequestMetadataExtractor {
	e.typedName.Name = name
	return e
}

func (e *RequestMetadataExtractor) Extract(_ context.Context, events []dlsrc.Event) error {
	updated := map[string]RequestMetadataCount{}
	requested := map[string]bool{}

	for _, ev := range events {
		switch ev.Type {
		case dlsrc.RequestEventType:
			p, ok := ev.Payload.(dlsrc.RequestPayload)
			if !ok {
				continue
			}
			model, _ := p.Request.Body["model"].(string)
			if model == "" {
				continue
			}
			maxTokens, _ := p.Request.Body["max_tokens"].(float64)
			c := e.counters[model]
			c.Requests++
			c.Tokens += int64(maxTokens)
			e.counters[model] = c
			updated[model] = c
			requested[model] = true

		case dlsrc.ResponseEventType:
			p, ok := ev.Payload.(dlsrc.ResponsePayload)
			if !ok {
				continue
			}
			model, _ := p.Request.Body["model"].(string)
			if model == "" {
				continue
			}
			maxTokens, _ := p.Request.Body["max_tokens"].(float64)
			c := e.counters[model]
			floorDecrement(&c.Requests, 1)
			floorDecrement(&c.Tokens, int64(maxTokens))
			e.counters[model] = c
			updated[model] = c
		}
	}

	for model, c := range updated {
		// Only a new request may add a model. A response that arrives after model
		// config removed the model must not restore it.
		if requested[model] {
			e.ds.GetOrCreateModel(model).GetAttributes().Put(RequestMetadataAttributeKey, c)
			continue
		}
		for _, m := range e.ds.GetModels(func(m datalayer.Model) bool { return m.GetName() == model }) {
			m.GetAttributes().Put(RequestMetadataAttributeKey, c)
		}
	}
	return nil
}

// floorDecrement decrements v by delta, flooring at zero.
func floorDecrement(v *int64, delta int64) {
	*v -= delta
	if *v < 0 {
		*v = 0
	}
}
