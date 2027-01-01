package tracing

import (
	"net/http"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Handler instruments only the event routes. Use the route template,
// never the raw URL, route parameters, headers or body.
func Handler(route string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !Enabled(r.Context()) || r.Method != http.MethodPost {
			next(w, r)
			return
		}
		ctx := Resume(r.Context(), r.Header.Get("traceparent"))
		ctx, span := Start(ctx, "POST "+route,
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(attribute.String("http.route", route), attribute.String("http.request.method", "POST")))
		response := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			span.SetAttributes(attribute.Int("http.response.status_code", response.status))
			End(span, response.status >= 500)
		}()
		next(response, r.WithContext(ctx))
	}
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}
