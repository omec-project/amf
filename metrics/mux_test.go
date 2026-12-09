// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"net/http"
	"net/http/httptest"
	_ "net/http/pprof" // registers /debug/pprof/ on http.DefaultServeMux, as the AMF binary does
	"sync"
	"testing"
)

// TestTheMetricsPortServesNoProfiles: the AMF imports net/http/pprof, which registers its
// profiles on http.DefaultServeMux. The metrics port serves its own mux, so a scrape of it
// reaches /metrics and /healthz and not the goroutine and heap profiles.
// registerHealthOnce: the AMF registers /healthz once at start, and a second registration of
// the pattern panics, so a repeated run of the test (-count) registers it only the first time.
var registerHealthOnce sync.Once

func TestTheMetricsPortServesNoProfiles(t *testing.T) {
	registerHealthOnce.Do(func() { RegisterHealth(func() (bool, string) { return true, "serving" }) })

	for _, c := range []struct {
		path string
		want int
	}{
		{"/metrics", http.StatusOK},
		{"/healthz", http.StatusOK},
		{"/debug/pprof/", http.StatusNotFound},
		{"/debug/pprof/goroutine", http.StatusNotFound},
	} {
		recorder := httptest.NewRecorder()
		metricsServer().Handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, c.path, nil))
		if recorder.Code != c.want {
			t.Errorf("GET %s on the metrics port = %d, want %d", c.path, recorder.Code, c.want)
		}
	}
}
