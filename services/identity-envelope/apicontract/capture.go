package apicontract

import "net/http"

// CaptureRequest stores each request on its ResponseWriter, so an error writer
// that is only handed the writer (the estate's many writeError(w, status, ...)
// helpers) can still fill request_id, correlation_id and instance from the
// request (ZS-API-001 §12). Mount it as the innermost router middleware, so
// handlers receive the capturing writer; RequestOf also looks through writers
// that wrap it.
func CaptureRequest(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&requestWriter{ResponseWriter: w, r: r}, r)
	})
}

type requestWriter struct {
	http.ResponseWriter
	r *http.Request
}

// Unwrap lets http.ResponseController and other wrappers reach the real writer.
func (w *requestWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// RequestOf returns the request CaptureRequest stored on w or on a writer w
// wraps, nil when there is none.
func RequestOf(w http.ResponseWriter) *http.Request {
	for i := 0; w != nil && i < 16; i++ {
		if rw, ok := w.(*requestWriter); ok {
			return rw.r
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return nil
		}
		w = u.Unwrap()
	}
	return nil
}
