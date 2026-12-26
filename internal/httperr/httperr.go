// Package httperr writes the single REST error envelope used across the HTTP
// surface, so the
// {"statusCode","message","requestId"} shape stays defined in one place.
package httperr

import (
	"encoding/json"
	"net/http"
)

// body is the JSON error envelope. It holds only int+string fields so
// json.Marshal cannot fail (keeps errchkjson satisfied).
type body struct {
	StatusCode int    `json:"statusCode"`
	Message    string `json:"message"`
	// RequestID joins the client's report to our log lines (GraphQL errors carry
	// it in extensions.requestId).
	RequestID string `json:"requestId,omitempty"`
}

// Write sends a JSON error response: {"statusCode":code,"message":msg}, plus the
// request id the server middleware has put on the response.
// Callers that need extra headers (e.g. WWW-Authenticate) must set them before
// calling Write, since this writes the status code and body.
func Write(w http.ResponseWriter, code int, msg string) {
	payload, err := json.Marshal(body{StatusCode: code, Message: msg, RequestID: w.Header().Get("X-Request-Id")})
	if err != nil {
		// Unreachable for a scalar-only struct, but keeps the encoding honest.
		http.Error(w, msg, code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(payload)
}
