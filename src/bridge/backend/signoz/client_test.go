package signoz

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/simonepri/prometheus-api-bridge/bridge/backend"
)

const (
	wantQueryPath      = "/prometheus/api/v1/query"
	wantQueryRangePath = "/prometheus/api/v1/query_range"
)

func TestQueryRangeUsesNativePrometheusAPI(t *testing.T) {
	t.Parallel()
	server := prometheusServer(t, func(request *http.Request) string {
		if request.URL.Path != wantQueryRangePath {
			t.Errorf("path = %q, want %q", request.URL.Path, wantQueryRangePath)
		}
		assertAPIKey(t, request)
		assertQuery(t, request.URL.Query(), map[string]string{
			"query": `sum(rate(cpu_total[1m])) by (pod)`,
			"start": "2023-11-14T22:13:20Z",
			"end":   "2023-11-14T22:14:20Z",
			"step":  "15",
		})
		return `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"pod":"api-0"},"values":[[1700000000,"1.5"],[1700000015,"2.5"]]}]},"warnings":["bounded result"]}`
	})

	client := newTestClient(t, server, Config{})
	result, err := client.QueryRange(context.Background(), backend.Query{
		Expression: `sum(rate(cpu_total[1m])) by (pod)`,
		Start:      time.Unix(1_700_000_000, 0),
		End:        time.Unix(1_700_000_060, 0),
		Step:       15 * time.Second,
		RangeQuery: true,
	})
	if err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
	if len(result.Series) != 1 || result.Series[0].Labels["pod"] != "api-0" {
		t.Fatalf("series = %#v", result.Series)
	}
	if len(result.Series[0].Points) != 2 || result.Series[0].Points[1].Value != 2.5 {
		t.Fatalf("points = %#v", result.Series[0].Points)
	}
	if len(result.Warnings) != 1 || result.Warnings[0] != "bounded result" {
		t.Fatalf("warnings = %#v", result.Warnings)
	}
}

func TestNullPrometheusResultBecomesEmpty(t *testing.T) {
	t.Parallel()
	for _, response := range []string{
		`{"status":"success","data":{"resultType":"matrix","result":null}}`,
		`{"status":"success","data":{"result":null,"resultType":"matrix"}}`,
	} {
		server := prometheusServer(t, func(*http.Request) string { return response })
		client := newTestClient(t, server, Config{})
		result, err := client.QueryRange(context.Background(), backend.Query{
			Expression: "up",
			Start:      time.Unix(1_700_000_000, 0),
			End:        time.Unix(1_700_000_060, 0),
			Step:       15 * time.Second,
			RangeQuery: true,
		})
		if err != nil {
			t.Fatalf("QueryRange: %v", err)
		}
		if len(result.Series) != 0 {
			t.Fatalf("series = %#v, want empty", result.Series)
		}
	}
}

func TestPrometheusResultFieldOrderIsIgnored(t *testing.T) {
	t.Parallel()
	server := prometheusServer(t, func(*http.Request) string {
		return `{"status":"success","data":{"result":[{"metric":{"pod":"api-0"},"values":[[1700000000,"1.5"]]}],"resultType":"matrix"}}`
	})

	client := newTestClient(t, server, Config{})
	result, err := client.QueryRange(context.Background(), backend.Query{
		Expression: "up",
		Start:      time.Unix(1_700_000_000, 0),
		End:        time.Unix(1_700_000_060, 0),
		Step:       15 * time.Second,
		RangeQuery: true,
	})
	if err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
	if len(result.Series) != 1 || result.Series[0].Labels["pod"] != "api-0" || len(result.Series[0].Points) != 1 {
		t.Fatalf("series = %#v", result.Series)
	}
}

func TestScalarResultTypeAndValueArePreserved(t *testing.T) {
	t.Parallel()
	server := prometheusServer(t, func(request *http.Request) string {
		if request.URL.Path != wantQueryRangePath {
			t.Errorf("path = %q, want %q", request.URL.Path, wantQueryRangePath)
		}
		return `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[1700000060,"42"]]}]}}`
	})

	client := newTestClient(t, server, Config{})
	result, err := client.QueryRange(context.Background(), backend.Query{
		Expression: "scalar(up)",
		End:        time.Unix(1_700_000_060, 0),
		Step:       time.Minute,
	})
	if err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
	if result.Type != backend.ResultTypeScalar || result.Scalar == nil || result.Scalar.Value != 42 || result.Series != nil {
		t.Fatalf("result = %#v", result)
	}
}

func TestInstantVectorQueryRunsAsSinglePointRange(t *testing.T) {
	t.Parallel()
	expression := `avg(avg_over_time(cpu[1d])) by (pod) / sum(rate(cpu_total[5m])) by (pod)`
	server := prometheusServer(t, func(request *http.Request) string {
		if request.URL.Path != wantQueryRangePath {
			t.Errorf("path = %q, want %q", request.URL.Path, wantQueryRangePath)
		}
		assertQuery(t, request.URL.Query(), map[string]string{
			"query": expression,
			"start": "2023-11-14T22:14:20Z",
			"end":   "2023-11-14T22:14:20Z",
			"step":  "86400",
		})
		return `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"pod":"api-0"},"values":[[1700000060,"0.5"]]}]},"warnings":["partial"]}`
	})

	client := newTestClient(t, server, Config{})
	result, err := client.QueryRange(context.Background(), backend.Query{
		Expression: expression,
		Start:      time.Unix(1_700_000_000, 0),
		End:        time.Unix(1_700_000_060, 0),
		Step:       time.Minute,
	})
	if err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
	if result.Type != backend.ResultTypeVector || len(result.Series) != 1 || result.Series[0].Labels["pod"] != "api-0" {
		t.Fatalf("result = %#v", result)
	}
	if len(result.Series[0].Points) != 1 || result.Series[0].Points[0].Value != 0.5 {
		t.Fatalf("points = %#v", result.Series[0].Points)
	}
	if len(result.Warnings) != 1 || result.Warnings[0] != "partial" {
		t.Fatalf("warnings = %#v", result.Warnings)
	}
}

func TestInstantQueryStepCoversItsLongestWindow(t *testing.T) {
	t.Parallel()
	for expression, want := range map[string]string{
		`up`:                      "1",
		`rate(cpu_total[1500ms])`: "2",
		`max_over_time(rate(cpu_total[5m])[2h:1m])`: "7200",
	} {
		server := prometheusServer(t, func(request *http.Request) string {
			if got := request.URL.Query().Get("step"); got != want {
				t.Errorf("%s: step = %q, want %q", expression, got, want)
			}
			return `{"status":"success","data":{"resultType":"matrix","result":[]}}`
		})
		client := newTestClient(t, server, Config{})
		_, err := client.QueryRange(context.Background(), backend.Query{
			Expression: expression,
			End:        time.Unix(1_700_000_060, 0),
			Step:       time.Minute,
		})
		if err != nil {
			t.Fatalf("%s: QueryRange: %v", expression, err)
		}
	}
}

func TestInstantQueryWithoutRangeFormUsesInstantEndpoint(t *testing.T) {
	t.Parallel()
	for _, expression := range []string{`"label"`, `up{`} {
		server := prometheusServer(t, func(request *http.Request) string {
			if request.URL.Path != wantQueryPath {
				t.Errorf("%s: path = %q, want %q", expression, request.URL.Path, wantQueryPath)
			}
			return `{"status":"success","data":{"resultType":"vector","result":[]}}`
		})
		client := newTestClient(t, server, Config{})
		_, err := client.QueryRange(context.Background(), backend.Query{
			Expression: expression,
			End:        time.Unix(1_700_000_060, 0),
			Step:       time.Minute,
		})
		if err != nil {
			t.Fatalf("%s: QueryRange: %v", expression, err)
		}
	}
}

func TestSinglePointRangeRejectsExtraPoints(t *testing.T) {
	t.Parallel()
	server := prometheusServer(t, func(*http.Request) string {
		return `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[1700000000,"1"],[1700000060,"2"]]}]}}`
	})
	client := newTestClient(t, server, Config{})
	_, err := client.QueryRange(context.Background(), backend.Query{
		Expression: "up",
		End:        time.Unix(1_700_000_060, 0),
		Step:       time.Minute,
	})
	if err == nil {
		t.Fatal("QueryRange accepted a multi-point result for an instant query")
	}
}

func TestInstantRangeSelectorIsPassedThrough(t *testing.T) {
	t.Parallel()
	server := prometheusServer(t, func(request *http.Request) string {
		if request.URL.Path != wantQueryPath {
			t.Errorf("path = %q, want %q", request.URL.Path, wantQueryPath)
		}
		assertQuery(t, request.URL.Query(), map[string]string{
			"query": `kube_pod_labels{namespace="bridge-test"}[30m]`,
			"time":  "2023-11-14T22:14:20Z",
		})
		return `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"pod":"api-0"},"values":[[1699998260,"1"],[1700000060,"2"]]}]}}`
	})

	client := newTestClient(t, server, Config{})
	result, err := client.QueryRange(context.Background(), backend.Query{
		Expression: `kube_pod_labels{namespace="bridge-test"}[30m]`,
		Start:      time.Unix(1_699_998_260, 0),
		End:        time.Unix(1_700_000_060, 0),
		Step:       time.Minute,
	})
	if err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
	if len(result.Series) != 1 || len(result.Series[0].Points) != 2 {
		t.Fatalf("series = %#v", result.Series)
	}
}

func TestFractionalStepIsPreserved(t *testing.T) {
	t.Parallel()
	server := prometheusServer(t, func(request *http.Request) string {
		if got := request.URL.Query().Get("step"); got != "0.5" {
			t.Errorf("step = %q, want 0.5", got)
		}
		return `{"status":"success","data":{"resultType":"matrix","result":[]}}`
	})

	client := newTestClient(t, server, Config{})
	_, err := client.QueryRange(context.Background(), backend.Query{
		Expression: "up",
		Start:      time.Unix(1_700_000_000, 0),
		End:        time.Unix(1_700_000_001, 0),
		Step:       500 * time.Millisecond,
		RangeQuery: true,
	})
	if err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
}

func TestQuerySeriesUsesPromQLSelectors(t *testing.T) {
	t.Parallel()
	queries := make(chan string, 2)
	server := prometheusServer(t, func(request *http.Request) string {
		if request.URL.Path != wantQueryRangePath {
			t.Errorf("path = %q, want %q", request.URL.Path, wantQueryRangePath)
		}
		queries <- request.URL.Query().Get("query")
		return `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"__name__":"http_requests_total","namespace":"api"},"values":[[1700000000,"1"]]}]}}`
	})

	client := newTestClient(t, server, Config{})
	result, err := client.QuerySeries(context.Background(), backend.SeriesQuery{
		Matchers: []string{`http_requests_total{namespace="api"}`, `http_requests_total`},
		Start:    time.Unix(1_700_000_000, 0),
		End:      time.Unix(1_700_000_060, 0),
	})
	if err != nil {
		t.Fatalf("QuerySeries: %v", err)
	}
	if len(result.Series) != 1 || result.Series[0]["__name__"] != "http_requests_total" {
		t.Fatalf("series = %#v", result.Series)
	}
	if first, second := <-queries, <-queries; first != `http_requests_total{namespace="api"}` || second != "http_requests_total" {
		t.Fatalf("queries = %q, %q", first, second)
	}
}

func TestResponseBodyIsBounded(t *testing.T) {
	t.Parallel()
	server := prometheusServer(t, func(*http.Request) string {
		return `{"status":"success","padding":"` + strings.Repeat("x", 128) + `"}`
	})
	client := newTestClient(t, server, Config{MaxResponseBytes: 64})
	_, err := client.QueryRange(context.Background(), backend.Query{Expression: "up", Step: time.Minute})
	if !errors.Is(err, backend.ErrResponseLimit) {
		t.Fatalf("error = %v", err)
	}
}

func TestNormalizedResultIsBoundedDuringDecode(t *testing.T) {
	t.Parallel()
	server := prometheusServer(t, func(*http.Request) string {
		return `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"pod":"a"},"values":[[1700000000,"1"],[1700000060,"2"]]},{"metric":{"pod":"b"},"values":[[1700000000,"3"]]}]}}`
	})

	for _, test := range []struct {
		name       string
		maxSeries  int
		maxSamples int
	}{
		{name: "series", maxSeries: 1, maxSamples: 10},
		{name: "samples", maxSeries: 10, maxSamples: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := newTestClient(t, server, Config{MaxSeries: test.maxSeries, MaxSamples: test.maxSamples})
			_, err := client.QueryRange(context.Background(), backend.Query{Expression: "up", Step: time.Minute})
			if !errors.Is(err, backend.ErrResponseLimit) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestSeriesDiscoveryIsBoundedAcrossMatchers(t *testing.T) {
	t.Parallel()
	requestCount := 0
	server := prometheusServer(t, func(*http.Request) string {
		requestCount++
		return fmt.Sprintf(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"pod":"pod-%d"},"values":[[1700000000,"1"]]}]}}`, requestCount)
	})
	client := newTestClient(t, server, Config{MaxSeries: 1})
	_, err := client.QuerySeries(context.Background(), backend.SeriesQuery{
		Matchers: []string{"metric_one", "metric_two"},
		Start:    time.Unix(1_700_000_000, 0),
		End:      time.Unix(1_700_000_060, 0),
	})
	if !errors.Is(err, backend.ErrResponseLimit) {
		t.Fatalf("error = %v", err)
	}
}

func TestBackendErrorBodyIsNotReturned(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.WriteHeader(http.StatusInternalServerError)
		_, _ = response.Write([]byte(`{"status":"error","error":"api-key=secret"}`))
	}))
	t.Cleanup(server.Close)
	client := newTestClient(t, server, Config{})
	_, err := client.QueryRange(context.Background(), backend.Query{Expression: "up", Step: time.Minute})
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("error = %v", err)
	}
}

func TestTransportErrorDoesNotExposeQuery(t *testing.T) {
	t.Parallel()
	transportError := errors.New("dial failed")
	client, err := New(Config{
		URL:    "https://signoz.example.test",
		APIKey: "test-key",
	}, &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return nil, transportError
	})})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	_, err = client.QueryRange(context.Background(), backend.Query{
		Expression: `secret_metric{tenant="sensitive-tenant"}`,
		End:        time.Unix(1_700_000_060, 0),
		Step:       time.Minute,
	})
	if err == nil {
		t.Fatal("QueryRange succeeded")
	}
	if strings.Contains(err.Error(), "sensitive-tenant") || strings.Contains(err.Error(), "query=") {
		t.Fatalf("transport error exposed query: %v", err)
	}
	if !errors.Is(err, transportError) {
		t.Fatalf("transport error lost wrapped cause: %v", err)
	}
}

func TestNewRejectsRedirectsForSuppliedHTTPClient(t *testing.T) {
	t.Parallel()
	var targetRequests atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		targetRequests.Add(1)
	}))
	t.Cleanup(target.Close)
	source := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		http.Redirect(response, request, target.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(source.Close)

	suppliedClient := source.Client()
	client, err := New(Config{URL: source.URL, APIKey: "signoz-secret"}, suppliedClient)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = client.QueryRange(context.Background(), backend.Query{Expression: "up", Step: time.Minute})
	if !errors.Is(err, backend.ErrRedirect) {
		t.Fatalf("QueryRange error = %v, want redirect rejection", err)
	}
	if targetRequests.Load() != 0 {
		t.Fatalf("redirect target received %d request(s), want 0", targetRequests.Load())
	}
	if suppliedClient.CheckRedirect != nil {
		t.Fatal("New mutated the supplied HTTP client")
	}
}

func TestBaseURLPathPrefixIsPreserved(t *testing.T) {
	t.Parallel()
	var paths []string
	server := prometheusServer(t, func(request *http.Request) string {
		paths = append(paths, request.URL.Path)
		return `{"status":"success","data":{"resultType":"matrix","result":[]}}`
	})
	client, err := New(Config{
		URL:    server.URL + "/signoz/",
		APIKey: "test-key",
	}, server.Client())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := client.QueryRange(context.Background(), backend.Query{
		Expression: `"label"`,
		End:        time.Unix(1_700_000_060, 0),
		Step:       time.Minute,
	}); err != nil {
		t.Fatalf("instant QueryRange: %v", err)
	}
	if _, err := client.QueryRange(context.Background(), backend.Query{
		Expression: "up",
		Start:      time.Unix(1_700_000_000, 0),
		End:        time.Unix(1_700_000_060, 0),
		Step:       time.Minute,
		RangeQuery: true,
	}); err != nil {
		t.Fatalf("range QueryRange: %v", err)
	}
	want := []string{"/signoz" + wantQueryPath, "/signoz" + wantQueryRangePath}
	if len(paths) != len(want) || paths[0] != want[0] || paths[1] != want[1] {
		t.Fatalf("paths = %v, want %v", paths, want)
	}
}

func TestNewRequiresAPIKey(t *testing.T) {
	t.Parallel()
	if _, err := New(Config{URL: "https://example.test"}, nil); err == nil {
		t.Fatal("New succeeded without API key")
	}
}

func prometheusServer(t *testing.T, response func(*http.Request) string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(response(request)))
	}))
	t.Cleanup(server.Close)
	return server
}

func newTestClient(t *testing.T, server *httptest.Server, config Config) *Client {
	t.Helper()
	config.URL = server.URL
	config.APIKey = "test-key"
	client, err := New(config, server.Client())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return client
}

func assertAPIKey(t *testing.T, request *http.Request) {
	t.Helper()
	if got := request.Header.Get("SIGNOZ-API-KEY"); got != "test-key" {
		t.Errorf("SIGNOZ-API-KEY = %q", got)
	}
}

func assertQuery(t *testing.T, parameters url.Values, expected map[string]string) {
	t.Helper()
	for name, want := range expected {
		if got := parameters.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (transport roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}
