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

// Package requestcostmetadata implements a datasource extractor that
// turns each completed inference response into a per-request cost sample
// and folds it into a per-model t-digest stored on the Model's
// AttributeMap under accumulator.CostDigestAttributeKey. It is a building
// block for the CostGuard scorer; see the package README for behavioral
// intent and configuration.
package requestcostmetadata

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/caio/go-tdigest/v5"
	"sigs.k8s.io/controller-runtime/pkg/log"

	logutil "github.com/llm-d/llm-d-inference-payload-processor/pkg/common/observability/logging"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/interface/datalayer"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/interface/datalayer/accumulator"
	dlsrc "github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/interface/datalayer/datasource"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/interface/datalayer/pricing"
	"github.com/llm-d/llm-d-inference-payload-processor/pkg/framework/interface/plugin"
)

const (
	// PluginType is the identifier used when registering this extractor.
	PluginType = "model-cost-extractor"

	// defaultCompression matches the t-digest compression value used in the
	// CostGuard proposal.
	defaultCompression = 200.0

	// defaultFlushIntervalDuration is the aggregation window before a per-model
	// digest snapshot is published to the AttributeMap. Mirrors the pattern in
	// the requestmetadata extractor.
	defaultFlushIntervalDuration = 5 * time.Second

	// defaultWindowDuration is the epoch length after which each per-model
	// t-digest is Reset(). Set to "0s" in config to disable windowing.
	defaultWindowDuration = 2 * time.Hour

	// requestIDHeaderKey is the request header carrying the correlation ID
	// logged alongside each per-response observation.
	requestIDHeaderKey = "x-request-id"
)

// compile-time interface assertion
var _ dlsrc.Extractor = &RequestCostMetadataExtractor{}

// RequestCostMetadataExtractorConfig holds the JSON-configurable parameters
// for the extractor.
type RequestCostMetadataExtractorConfig struct {
	// Compression is the t-digest compression. Higher values trade memory
	// for quantile accuracy. Must be > 0. Defaults to 200 if not specified.
	Compression float64 `json:"compression,omitempty"`

	// FlushIntervalDuration is the aggregation window before a per-model digest
	// snapshot is published to the AttributeMap (e.g. "5s", "1m"). Set to "0s"
	// to publish on every event (used in unit tests). Defaults to "5s".
	FlushIntervalDuration string `json:"flushIntervalDuration,omitempty"`

	// WindowDuration is the epoch length as a Go duration string (e.g. "2h").
	// At each window boundary the per-model t-digest is Reset() so that
	// published snapshots reflect only the current epoch. Set to "0s" to
	// disable windowing (monotonic growth). Defaults to "2h".
	//
	// The CostGuard scorer consumes the published snapshot; this field
	// controls its adaptation window.
	WindowDuration string `json:"windowDuration,omitempty"`
}

// ExtractorFactory creates a RequestCostMetadataExtractor wired to the shared Datastore.
func ExtractorFactory(name string, parameters json.RawMessage, h plugin.Handle) (plugin.Plugin, error) {
	config := RequestCostMetadataExtractorConfig{
		Compression:           defaultCompression,
		FlushIntervalDuration: defaultFlushIntervalDuration.String(),
		WindowDuration:        defaultWindowDuration.String(),
	}
	if len(parameters) > 0 {
		if err := json.Unmarshal(parameters, &config); err != nil {
			return nil, fmt.Errorf("failed to parse parameters for plugin %q: %w", name, err)
		}
	}

	flushInterval, err := time.ParseDuration(config.FlushIntervalDuration)
	if err != nil {
		return nil, fmt.Errorf("invalid flushIntervalDuration %q for plugin %q: %w", config.FlushIntervalDuration, name, err)
	}
	if flushInterval < 0 {
		return nil, fmt.Errorf("invalid flushIntervalDuration %q for plugin %q: must be >= 0", config.FlushIntervalDuration, name)
	}

	windowDuration, err := time.ParseDuration(config.WindowDuration)
	if err != nil {
		return nil, fmt.Errorf("invalid windowDuration %q for plugin %q: %w", config.WindowDuration, name, err)
	}
	if windowDuration < 0 {
		return nil, fmt.Errorf("invalid windowDuration %q for plugin %q: must be >= 0", config.WindowDuration, name)
	}
	ext := NewRequestCostMetadataExtractor(h.Datastore(), config.Compression, flushInterval, windowDuration)
	ext.typedName.Name = name
	return ext, nil
}

// centroidLog is the log-friendly representation of a single t-digest
// centroid. Emitted at each epoch-end so downstream tools can reconstruct
// the CDF from log records without importing the tdigest library.
type centroidLog struct {
	Mean  float64 `json:"mean"`
	Count uint64  `json:"count"`
}

// modelCostAccumulator holds the running t-digest for a single model, the
// timestamp of its last flush (so the extractor can decide when to publish a
// snapshot to the AttributeMap), and the timestamp of the current epoch's
// start (so the extractor can Reset() the digest at each window boundary).
type modelCostAccumulator struct {
	digest          *tdigest.TDigest
	lastFlush       time.Time
	lastWindowStart time.Time
}

// RequestCostMetadataExtractor accumulates per-model cost samples derived from
// response usage metadata and pricing attributes, and publishes a t-digest
// snapshot to the Model's AttributeMap on flush.
//
// Extract is assumed to be called from a single goroutine (the
// NotificationSource event loop).
type RequestCostMetadataExtractor struct {
	typedName      plugin.TypedName
	ds             datalayer.Datastore
	state          map[string]*modelCostAccumulator
	compression    float64
	flushInterval  time.Duration
	windowDuration time.Duration
	// now, if non-nil, overrides time.Now. Left nil by
	// NewRequestCostMetadataExtractor so production uses the real clock; may
	// be assigned in-package to inject a deterministic clock for tests.
	// Reads go through clockNow().
	now func() time.Time
}

// NewRequestCostMetadataExtractor constructs an extractor wired to ds with
// the specified compression, flush interval, and window duration. Passing
// windowDuration=0 disables per-epoch t-digest resets (monotonic growth).
func NewRequestCostMetadataExtractor(ds datalayer.Datastore, compression float64, flushInterval, windowDuration time.Duration) *RequestCostMetadataExtractor {
	return &RequestCostMetadataExtractor{
		typedName:      plugin.TypedName{Type: PluginType, Name: PluginType},
		ds:             ds,
		state:          make(map[string]*modelCostAccumulator),
		compression:    compression,
		flushInterval:  flushInterval,
		windowDuration: windowDuration,
	}
}

func (e *RequestCostMetadataExtractor) TypedName() plugin.TypedName { return e.typedName }

// clockNow returns the current time, routed through the `now` override when
// set. Callers should use this instead of time.Now() directly.
func (e *RequestCostMetadataExtractor) clockNow() time.Time {
	if e.now != nil {
		return e.now()
	}
	return time.Now()
}

// Extract processes a batch of events. RequestEventType events are ignored;
// each ResponseEventType produces (at most) one cost sample, which is added
// to that model's running t-digest. Per-model snapshots are published to the
// AttributeMap when the flush interval has elapsed since the last publish.
func (e *RequestCostMetadataExtractor) Extract(ctx context.Context, events []dlsrc.Event) error {
	debugLogger := log.FromContext(ctx).V(logutil.DEBUG)

	now := e.clockNow()
	updated := make(map[string]*modelCostAccumulator)
	// Cache token prices per-model to avoid repeated lookups within this batch
	tokenPricesCache := make(map[string]*pricing.TokenPrices)

	for _, ev := range events {
		if ev.Type != dlsrc.ResponseEventType {
			continue
		}
		p, ok := ev.Payload.(dlsrc.ResponsePayload)
		if !ok {
			continue
		}
		// Distinguish "model field absent" from "model field present but
		// not a string" so a malformed upstream is visible in debug logs
		// rather than indistinguishable from a request with no model.
		rawModel, hasModel := p.Request.Body["model"]
		if !hasModel {
			continue
		}
		model, isString := rawModel.(string)
		if !isString {
			debugLogger.Info("response request body has non-string model field, skipping", "model_type", fmt.Sprintf("%T", rawModel))
			continue
		}
		if model == "" {
			continue
		}

		// Check cache first; only lookup if not already cached
		tp, ok := tokenPricesCache[model]
		if !ok {
			found := false
			tp, found = lookupTokenPrices(e.ds, model)
			if !found {
				debugLogger.Info("model has no TokenPrices attribute, skipping cost sample", "model", model)
				continue
			}
			tokenPricesCache[model] = tp
		}

		if tp == nil {
			debugLogger.Info("TokenPrices is nil, skipping cost sample", "model", model)
			continue
		}

		promptTokens, completionTokens, ok := extractTokenCounts(p)
		if !ok {
			debugLogger.Info("response missing usable usage fields, skipping", "model", model)
			continue
		}

		cost := promptTokens*tp.InputTokenPrice + completionTokens*tp.OutputTokenPrice

		acc, err := e.getOrCreateAccumulator(model, now)
		if err != nil {
			debugLogger.Info("failed to create tdigest accumulator, skipping sample", "model", model, "err", err)
			continue
		}
		if e.windowDuration > 0 && now.Sub(acc.lastWindowStart) >= e.windowDuration {
			if debugLogger.Enabled() && acc.digest.Count() > 0 {
				centroids := make([]centroidLog, 0, 100)
				acc.digest.ForEachCentroid(func(mean float64, count uint64) bool {
					centroids = append(centroids, centroidLog{Mean: mean, Count: count})
					return true
				})
				debugLogger.Info("request-cost-metadata epoch-end digest",
					"model", model,
					"epoch_end", now,
					"windowDuration", e.windowDuration,
					"count", acc.digest.Count(),
					"compression", e.compression,
					"centroids", centroids,
				)
			}
			acc.digest.Reset()
			acc.lastWindowStart = now
			debugLogger.Info("request-cost-metadata reset per-model digest at window boundary",
				"model", model,
				"windowDuration", e.windowDuration,
			)
		}
		if err := acc.digest.Add(cost); err != nil {
			debugLogger.Info("tdigest.Add returned an unexpected error, skipping sample", "model", model, "err", err)
			continue
		}
		if debugLogger.Enabled() {
			debugLogger.Info("request-cost-metadata observation",
				"x-request-id", p.Request.Headers[requestIDHeaderKey],
				"model", model,
				"response_ts", now,
				"cost", cost,
				"prompt_tokens", promptTokens,
				"completion_tokens", completionTokens,
				"digest_count", acc.digest.Count(),
				"p50", acc.digest.Quantile(0.5),
				"p95", acc.digest.Quantile(0.95),
				"p99", acc.digest.Quantile(0.99),
				"trimmed_mean_body", acc.digest.TrimmedMean(0, 0.95),
				"trimmed_mean_tail", acc.digest.TrimmedMean(0.95, 1),
			)
		}
		updated[model] = acc
	}

	// After extracting all valid samples, iterate over models that were updated
	// in this batch to decide which ones to flush.
	for model, acc := range updated {
		// flushInterval == 0 means publish on every event
		if e.flushInterval > 0 && now.Sub(acc.lastFlush) < e.flushInterval {
			continue
		}
		acc.lastFlush = now
		// Clone never fails per tdigest contract; it returns a deep copy of the digest.
		snapshot := acc.digest.Clone()
		e.ds.GetOrCreateModel(model).GetAttributes().Put(
			accumulator.CostDigestAttributeKey,
			&accumulator.CostDigest{Digest: snapshot},
		)
		debugLogger.Info("request-cost-metadata published cost digest snapshot",
			"model", model,
			"count", snapshot.Count(),
		)
	}
	return nil
}

// extractTokenCounts detects the response format and extracts prompt/completion
// token counts. Both must be present and positive; any failure returns ok=false
// so the sample is skipped.
//
// The prompt count is every input token the request was billed for and the
// completion count every output token, including reasoning tokens. Supported
// formats:
//   - Google/Gemini: usageMetadata.promptTokenCount + toolUsePromptTokenCount /
//     candidatesTokenCount + thoughtsTokenCount
//   - OpenAI:       usage.prompt_tokens / completion_tokens
//   - Anthropic:    usage.input_tokens + cache_creation_input_tokens +
//     cache_read_input_tokens / output_tokens
func extractTokenCounts(p dlsrc.ResponsePayload) (prompt, completion float64, ok bool) {
	body := p.Response.Body
	if um, ok := body["usageMetadata"].(map[string]any); ok {
		return extractGoogle(um)
	}
	if usage, ok := body["usage"].(map[string]any); ok {
		if _, has := usage["prompt_tokens"]; has {
			return extractOpenAI(usage)
		}
		if _, has := usage["input_tokens"]; has {
			return extractAnthropic(usage)
		}
	}
	return 0, 0, false
}

func extractOpenAI(usage map[string]any) (prompt, completion float64, ok bool) {
	prompt, ok = usage["prompt_tokens"].(float64)
	if !ok || prompt <= 0 {
		return 0, 0, false
	}
	completion, ok = usage["completion_tokens"].(float64)
	if !ok || completion <= 0 {
		return 0, 0, false
	}
	return prompt, completion, true
}

// extractAnthropic adds the cache write and read counts to input_tokens, which
// counts only the input after the last cache breakpoint.
func extractAnthropic(usage map[string]any) (prompt, completion float64, ok bool) {
	prompt, ok = sumTokenCounts(usage, "input_tokens", "cache_creation_input_tokens", "cache_read_input_tokens")
	if !ok || prompt <= 0 {
		return 0, 0, false
	}
	completion, ok = usage["output_tokens"].(float64)
	if !ok || completion <= 0 {
		return 0, 0, false
	}
	return prompt, completion, true
}

// extractGoogle adds the tool-use prompt count to the prompt and the thinking
// count to the completion; Gemini bills both but reports them apart from
// promptTokenCount and candidatesTokenCount. Gemini omits zero counts, so a
// response that spent its output on thinking has no candidatesTokenCount.
func extractGoogle(usageMetadata map[string]any) (prompt, completion float64, ok bool) {
	if _, has := usageMetadata["promptTokenCount"]; !has {
		return 0, 0, false
	}
	prompt, ok = sumTokenCounts(usageMetadata, "promptTokenCount", "toolUsePromptTokenCount")
	if !ok || prompt <= 0 {
		return 0, 0, false
	}
	completion, ok = sumTokenCounts(usageMetadata, "candidatesTokenCount", "thoughtsTokenCount")
	if !ok || completion <= 0 {
		return 0, 0, false
	}
	return prompt, completion, true
}

// sumTokenCounts adds the counts stored under keys. An absent key counts as 0;
// ok is false when a present value is not a non-negative number.
func sumTokenCounts(usage map[string]any, keys ...string) (total float64, ok bool) {
	for _, k := range keys {
		raw, has := usage[k]
		if !has {
			continue
		}
		v, isNum := raw.(float64)
		if !isNum || v < 0 {
			return 0, false
		}
		total += v
	}
	return total, true
}

// lookupTokenPrices fetches the *pricing.TokenPrices stored on the model's
// AttributeMap. Returns ok=false if the attribute is absent or of the wrong
// type, in which case the caller skips the cost sample (a model with no
// pricing has no defined cost to record).
//
// Note: This function uses GetOrCreateModel, which creates an empty model
// in the datastore if the model name does not exist. When a response arrives
// for an unconfigured model (no pricing), the extractor skips the cost sample
// but the empty model remains in Datastore.Models(), which may cause
// operator confusion when querying the model registry. This is harmless
// functionally but is a known side-effect.
func lookupTokenPrices(ds datalayer.Datastore, model string) (*pricing.TokenPrices, bool) {
	v, ok := ds.GetOrCreateModel(model).GetAttributes().Get(pricing.TokenPricesAttributeKey)
	if !ok {
		return nil, false
	}
	tp, ok := v.(*pricing.TokenPrices)
	if !ok {
		return nil, false
	}
	return tp, true
}

// getOrCreateAccumulator returns the per-model accumulator, creating a fresh
// t-digest on first use. lastFlush is initialized to now so the first publish
// happens after one full flushInterval, matching the requestmetadata pattern.
func (e *RequestCostMetadataExtractor) getOrCreateAccumulator(model string, now time.Time) (*modelCostAccumulator, error) {
	if acc, ok := e.state[model]; ok {
		return acc, nil
	}
	d, err := tdigest.New(tdigest.Compression(e.compression))
	if err != nil {
		return nil, err
	}
	acc := &modelCostAccumulator{digest: d, lastFlush: now, lastWindowStart: now}
	e.state[model] = acc
	return acc, nil
}
