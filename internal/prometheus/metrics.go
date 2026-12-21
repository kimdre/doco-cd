package prometheus

import (
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/kimdre/doco-cd/internal/graceful"
	"github.com/kimdre/doco-cd/internal/logger"
)

const (
	MetricsNamespace = "doco_cd"  // Namespace for all metrics
	MetricsPath      = "/metrics" // Path for exposing metrics via HTTP
)

// RegisterServer registers the Prometheus metrics server.
func RegisterServer(bindAddress string, port uint16, tlsCertFile string, tlsKeyFile string, log *logger.Logger) {
	protocol := "http"
	if tlsCertFile != "" && tlsKeyFile != "" {
		protocol = "https"
	}

	server := newServer(bindAddress, port)
	log.Info("serving prometheus metrics",
		slog.String("address", server.Addr),
		slog.Int("http_port", int(port)),
		slog.String("protocol", protocol),
		slog.String("path", MetricsPath),
	)

	graceful.RegisterServer(graceful.NewHttpServer("prometheus", server, tlsCertFile, tlsKeyFile))
}

func newServer(bindAddress string, port uint16) *http.Server {
	mux := http.NewServeMux()
	mux.Handle(MetricsPath, Handler())

	return &http.Server{
		Addr:              net.JoinHostPort(bindAddress, strconv.Itoa(int(port))),
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		Handler:           mux,
	}
}
