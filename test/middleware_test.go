package observability_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/trace"

	"github.com/standards-lab/go-observability"
)

func serveThrough(t *testing.T, mw func(http.Handler) http.Handler, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /users/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, "user "+r.PathValue("id"))
	})
	rec := httptest.NewRecorder()
	mw(mux).ServeHTTP(rec, req)
	return rec
}

func wantResponse(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusAccepted {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusAccepted)
	}
	if got := rec.Body.String(); got != "user 42" {
		t.Errorf("body = %q, want %q", got, "user 42")
	}
}

func TestNewMiddleware_WrapsHandler(t *testing.T) {
	cfg := finalizedConfig(t, 1)
	mw := observability.NewMiddleware(cfg)

	rec := serveThrough(t, mw, httptest.NewRequest(http.MethodGet, "/users/42", nil))
	wantResponse(t, rec)
}

func TestNewMiddleware_InstrumentsRequests(t *testing.T) {
	tel, exporter, reader := startTelemetry(t, 1)
	mw := observability.NewMiddleware(finalizedConfig(t, 1))

	const traceID = "0af7651916cd43dd8448eb211c80319c"
	const parentSpanID = "b7ad6b7169203331"
	req := httptest.NewRequest(http.MethodGet, "/users/42", nil)
	req.Header.Set("traceparent", "00-"+traceID+"-"+parentSpanID+"-01")

	rec := serveThrough(t, mw, req)
	wantResponse(t, rec)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect: %v", err)
	}
	if !hasMetric(rm, "http.server.request.duration") {
		t.Errorf("collected %s, want http.server.request.duration among them", metricNames(rm))
	}

	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}

	spans := exporter.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("exported %d spans, want 1", len(spans))
	}
	span := spans[0]
	if span.Name != "GET /users/{id}" {
		t.Errorf("span name = %q, want %q", span.Name, "GET /users/{id}")
	}
	if span.SpanKind != trace.SpanKindServer {
		t.Errorf("span kind = %v, want server", span.SpanKind)
	}
	if got := span.SpanContext.TraceID().String(); got != traceID {
		t.Errorf("trace id = %s, want %s (the incoming traceparent)", got, traceID)
	}
	if got := span.Parent.SpanID().String(); got != parentSpanID {
		t.Errorf("parent span id = %s, want %s (the incoming traceparent)", got, parentSpanID)
	}
	wantAttribute(t, span.Resource, "service.name", "app")
}

func TestNewMiddleware_ConstructedBeforeStartStillInstruments(t *testing.T) {
	if _, span := otel.Tracer("premise").Start(context.Background(), "premise"); span.IsRecording() {
		t.Fatal("a recording TracerProvider is installed before construction; the test would prove nothing")
	}
	mw := observability.NewMiddleware(finalizedConfig(t, 1))

	tel, exporter, _ := startTelemetry(t, 1)

	rec := serveThrough(t, mw, httptest.NewRequest(http.MethodGet, "/users/42", nil))
	wantResponse(t, rec)

	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	spans := exporter.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("exported %d spans from a middleware built before Start, want 1", len(spans))
	}
	if spans[0].Name != "GET /users/{id}" {
		t.Errorf("span name = %q, want %q", spans[0].Name, "GET /users/{id}")
	}
}

const metricsOptIn = "OTEL_GO_X_HTTP_METRICS_OPTIN"

var bodySizeMetrics = []string{"http.server.request.body.size", "http.server.response.body.size"}

func collectServed(t *testing.T) metricdata.ResourceMetrics {
	t.Helper()
	_, _, reader := startTelemetry(t, 1)
	mw := observability.NewMiddleware(finalizedConfig(t, 1))

	req := httptest.NewRequest(http.MethodGet, "http://api.example.com:8443/users/42", nil)
	wantResponse(t, serveThrough(t, mw, req))

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect: %v", err)
	}
	return rm
}

func TestNewMiddleware_ServerMetricsCarryNoServerAddressOrPort(t *testing.T) {
	t.Setenv(metricsOptIn, "")
	rm := collectServed(t)

	if !hasMetric(rm, "http.server.request.duration") {
		t.Fatalf("collected %s, want http.server.request.duration among them", metricNames(rm))
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			sets := dataPointAttributes(m.Data)
			if len(sets) == 0 {
				t.Errorf("%s has no data points whose attributes the test reads", m.Name)
			}
			for _, set := range sets {
				for _, key := range []attribute.Key{"server.address", "server.port"} {
					if v, ok := set.Value(key); ok {
						t.Errorf("%s carries %s = %s, want it absent", m.Name, key, v.String())
					}
				}
			}
		}
	}
}

func TestNewMiddleware_RecordsNoBodySizeMetricsByDefault(t *testing.T) {
	t.Setenv(metricsOptIn, "")
	rm := collectServed(t)

	for _, name := range bodySizeMetrics {
		if hasMetric(rm, name) {
			t.Errorf("collected %s with %s unset, want it absent", name, metricsOptIn)
		}
	}
}

func TestNewMiddleware_RecordsBodySizeMetricsWhenOptedIn(t *testing.T) {
	t.Setenv(metricsOptIn, strings.Join(bodySizeMetrics, ","))
	rm := collectServed(t)

	for _, name := range bodySizeMetrics {
		if !hasMetric(rm, name) {
			t.Errorf("collected %s with %s listing %s, want it among them", metricNames(rm), metricsOptIn, name)
		}
	}
}

func dataPointAttributes(data metricdata.Aggregation) []attribute.Set {
	var sets []attribute.Set
	switch d := data.(type) {
	case metricdata.Histogram[float64]:
		for _, dp := range d.DataPoints {
			sets = append(sets, dp.Attributes)
		}
	case metricdata.Histogram[int64]:
		for _, dp := range d.DataPoints {
			sets = append(sets, dp.Attributes)
		}
	case metricdata.Sum[int64]:
		for _, dp := range d.DataPoints {
			sets = append(sets, dp.Attributes)
		}
	case metricdata.Sum[float64]:
		for _, dp := range d.DataPoints {
			sets = append(sets, dp.Attributes)
		}
	}
	return sets
}

func hasMetric(rm metricdata.ResourceMetrics, name string) bool {
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == name {
				return true
			}
		}
	}
	return false
}

func metricNames(rm metricdata.ResourceMetrics) []string {
	var names []string
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			names = append(names, m.Name)
		}
	}
	return names
}
