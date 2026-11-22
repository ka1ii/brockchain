package peer

import (
	"brockchain/internal/chain"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"
)

type Option func(*Node)

// WithLogger supplies the node's structured event logger.
func WithLogger(logger *slog.Logger) Option {
	return func(node *Node) {
		if logger != nil {
			node.logger = logger
		}
	}
}

type loggedResponse struct {
	http.ResponseWriter
	status int
}

func (w *loggedResponse) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *loggedResponse) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(data)
}

func (n *Node) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		response := &loggedResponse{ResponseWriter: w}
		next.ServeHTTP(response, r)
		status := response.status
		if status == 0 {
			status = http.StatusOK
		}
		level := slog.LevelDebug
		if status >= 500 {
			level = slog.LevelError
		} else if status >= 400 {
			level = slog.LevelWarn
		}
		n.logger.Log(r.Context(), level, "HTTP request completed",
			"method", r.Method, "path", r.URL.Path, "status", status,
			"duration", time.Since(started))
	})
}

func (n *Node) logRejection(kind string, err error, attributes ...any) {
	if err == nil {
		return
	}
	level := slog.LevelWarn
	if errors.Is(err, chain.ErrPersistence) {
		level = slog.LevelError
	}
	attributes = append(attributes, "error", err)
	n.logger.Log(context.Background(), level, kind+" rejected", attributes...)
}
