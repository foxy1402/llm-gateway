package middleware

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"runtime/debug"
)

// statusReporter is implemented by the status-tracking writer Logger wraps
// the chain in. Recover must run INSIDE Logger (Logger(Recover(mux))) so its
// ResponseWriter is that writer: Status() != 0 means WriteHeader/Write already
// fired, i.e. the response is committed and its status can no longer change.
type statusReporter interface{ Status() int }

// Recover turns a panic into a 500 (logged with a stack) instead of letting it
// kill the connection. Two cases:
//
//   - headers not committed: write a proper 500 JSON error so the client gets
//     a parseable body and the logger records status 500, not 0;
//   - headers committed (e.g. a mid-SSE panic after a 200 went out): the status
//     is locked in, and appending an error body would graft plain text onto
//     the committed stream — abort the connection instead, so the client sees
//     the cut rather than a bogus tail.
func Recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("panic", "err", rec, "path", r.URL.Path, "stack", string(debug.Stack()))
				if sr, ok := w.(statusReporter); ok && sr.Status() != 0 {
					abortConnection(w)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]string{"message": "internal server error", "type": "gateway_error"},
				})
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// abortConnection closes the TCP connection under a committed response,
// best-effort: without hijack support (e.g. httptest's recorder) there is
// nothing to do — but never write into the committed stream.
func abortConnection(w http.ResponseWriter) {
	if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
		_ = conn.Close()
	}
}
