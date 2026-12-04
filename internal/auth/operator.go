package auth

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"
)

type operatorErrorResponse struct {
	Error string `json:"error"`
}

// OperatorMiddleware protects operator-only endpoints.
// It does not resolve or inject a tenant.
func OperatorMiddleware(operatorKey string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			presentedKey, ok := operatorBearer(r.Header.Get("Authorization"))

			if !ok || operatorKey == "" ||
				subtle.ConstantTimeCompare(
					[]byte(presentedKey),
					[]byte(operatorKey),
				) != 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(operatorErrorResponse{
					Error: "unauthorized",
				})
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

func operatorBearer(header string) (string, bool) {
	const prefix = "Bearer "

	if len(header) <= len(prefix) ||
		!strings.EqualFold(header[:len(prefix)], prefix) {
		return "", false
	}

	key := header[len(prefix):]
	if strings.TrimSpace(key) == "" {
		return "", false
	}

	return key, true
}
