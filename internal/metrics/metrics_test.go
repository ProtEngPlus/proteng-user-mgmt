package metrics

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
)

func newRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(Middleware())
	r.GET("/users/:id", func(c *gin.Context) { c.Status(http.StatusOK) })
	return r
}

func do(r *gin.Engine, path string) {
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
}

func sampleCount(t *testing.T, labels ...string) uint64 {
	t.Helper()
	observer, err := httpRequestDuration.GetMetricWithLabelValues(labels...)
	require.NoError(t, err)
	metric, ok := observer.(prometheus.Metric)
	require.True(t, ok)
	written := &dto.Metric{}
	require.NoError(t, metric.Write(written))
	return written.GetHistogram().GetSampleCount()
}

func TestMiddlewareLabelsTheMatchedRoute(t *testing.T) {
	httpRequestDuration.Reset()
	r := newRouter()

	do(r, "/users/6ace642b5a7fb80ad50b5a5d")
	do(r, "/users/000000000000000000000000")

	require.Equal(t, 1, testutil.CollectAndCount(httpRequestDuration))
	require.Equal(t, uint64(2), sampleCount(t, http.MethodGet, "/users/:id", "200"))
}

func TestMiddlewareKeepsUnmatchedPathsOnOneLabel(t *testing.T) {
	httpRequestDuration.Reset()
	r := newRouter()

	do(r, "/not-a-route")
	do(r, "/another-missing-route")

	require.Equal(t, 1, testutil.CollectAndCount(httpRequestDuration))
	require.Equal(t, uint64(2), sampleCount(t, http.MethodGet, "unmatched", "404"))
}

func TestObserveLogin(t *testing.T) {
	loginAttempts.Reset()

	ObserveLogin(LoginSuccess)
	ObserveLogin(LoginFailure)
	ObserveLogin("anything else")

	require.Equal(t, 1.0, testutil.ToFloat64(loginAttempts.WithLabelValues(LoginSuccess)))
	require.Equal(t, 2.0, testutil.ToFloat64(loginAttempts.WithLabelValues(LoginFailure)))
	require.Equal(t, 2, testutil.CollectAndCount(loginAttempts))
}

func TestHandlerServesTheRegisteredMetrics(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/metrics", Handler())
	ObserveLogin(LoginSuccess)

	recorder := httptest.NewRecorder()
	r.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Body.String(), "proteng_user_mgmt_login_attempts_total")
}
