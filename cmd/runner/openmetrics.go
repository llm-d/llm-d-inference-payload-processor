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

package runner

import (
	"fmt"
	"net/http"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"k8s.io/client-go/rest"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// metricsPath is where controller-runtime's metrics server serves the registry.
const metricsPath = "/metrics"

// newMetricsServerOptions configures the metrics server: the metrics port, and
// /metrics served with OpenMetrics, behind authentication when auth is on.
func newMetricsServerOptions(port int, auth bool) metricsserver.Options {
	return metricsserver.Options{
		BindAddress:    fmt.Sprintf(":%d", port),
		FilterProvider: openMetricsFilterProvider(auth),
	}
}

// openMetricsFilterProvider returns the metrics server's FilterProvider.
//
// Trace exemplars only exist in the OpenMetrics format. controller-runtime v0.24
// builds its /metrics handler without EnableOpenMetrics and has no option to
// change that, so the filter serves /metrics from a handler that negotiates
// OpenMetrics instead; scrapers that don't ask for it still get the classic
// format. controller-runtime runs the filter over every handler it mounts, so
// other paths go to the handler it built. With auth on, the authentication and
// authorization filter wraps the result as before.
//
// controller-runtime v0.25 adds Options.HandlerOpts; once this module is on it,
// setting EnableOpenMetrics there replaces this filter.
func openMetricsFilterProvider(auth bool) func(*rest.Config, *http.Client) (metricsserver.Filter, error) {
	return func(c *rest.Config, httpClient *http.Client) (metricsserver.Filter, error) {
		var authFilter metricsserver.Filter
		if auth {
			var err error
			if authFilter, err = filters.WithAuthenticationAndAuthorization(c, httpClient); err != nil {
				return nil, fmt.Errorf("failed to create the metrics auth filter: %w", err)
			}
		}
		openMetrics := promhttp.HandlerFor(ctrlmetrics.Registry, promhttp.HandlerOpts{
			ErrorHandling:     promhttp.HTTPErrorOnError,
			EnableOpenMetrics: true,
		})
		return func(log logr.Logger, next http.Handler) (http.Handler, error) {
			var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != metricsPath {
					next.ServeHTTP(w, r)
					return
				}
				openMetrics.ServeHTTP(w, r)
			})
			if authFilter == nil {
				return handler, nil
			}
			return authFilter(log, handler)
		}, nil
	}
}
