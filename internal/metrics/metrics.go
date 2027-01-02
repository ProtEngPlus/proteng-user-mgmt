// Package metrics declares the Prometheus metrics of user-mgmt
package metrics

import (
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const (
	LoginSuccess = "success"
	LoginFailure = "failure"
)

var httpBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}

var (
	httpRequestDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "proteng",
		Subsystem: "user_mgmt",
		Name:      "http_request_duration_seconds",
		Help:      "Duration of HTTP requests handled by user-mgmt",
		Buckets:   httpBuckets,
	}, []string{"method", "path", "status"})

	loginAttempts = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "proteng",
		Subsystem: "user_mgmt",
		Name:      "login_attempts_total",
		Help:      "Login attempts by result",
	}, []string{"result"})
)

func init() {
	prometheus.MustRegister(httpRequestDuration, loginAttempts)
	loginAttempts.WithLabelValues(LoginSuccess)
	loginAttempts.WithLabelValues(LoginFailure)
}

func Handler() gin.HandlerFunc {
	h := promhttp.Handler()
	return func(c *gin.Context) {
		h.ServeHTTP(c.Writer, c.Request)
	}
}

func Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()

		// the matched route, never the URL, so an id in the path cannot create a new label
		path := c.FullPath()
		if path == "" {
			path = "unmatched"
		}
		httpRequestDuration.
			WithLabelValues(c.Request.Method, path, strconv.Itoa(c.Writer.Status())).
			Observe(time.Since(start).Seconds())
	}
}

func ObserveLogin(result string) {
	if result != LoginSuccess {
		result = LoginFailure
	}
	loginAttempts.WithLabelValues(result).Inc()
}
