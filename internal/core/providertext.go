package core

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
)

// Nothing a provider writes into an error reaches a log, the stored state or an answer of vibemon's own: it can echo
// the credential the request carried. What may be said of a refusal there is its status, a code of the lists below and
// vibemon's own words. A provider's answer to a proxied request is passed to the harness as it is, which needs it.

// errorCodes are OAuth's error codes and the error types and codes of the Messages and Codex APIs.
var errorCodes = []string{
	"invalid_request", "invalid_client", "invalid_grant", "unauthorized_client", "unsupported_grant_type", "invalid_scope",
	"invalid_request_error", "authentication_error", "billing_error", "permission_error", "not_found_error",
	"request_too_large", "rate_limit_error", "api_error", "timeout_error", "overloaded_error",
	"usage_limit_reached", "usage_not_included", "insufficient_quota", "rate_limit_exceeded",
}

// errorCode is the first code of errorCodes that a refusal's body names, "" for none: {"error":"..."} as OAuth has
// it, {"error":{"type":"...","code":"..."}} as the APIs have it.
func errorCode(body []byte) string {
	var answer struct {
		Error json.RawMessage `json:"error"`
	}
	_ = json.Unmarshal(body, &answer)
	var named [2]string
	if json.Unmarshal(answer.Error, &named[0]) != nil {
		var object struct {
			Type string `json:"type"`
			Code string `json:"code"`
		}
		_ = json.Unmarshal(answer.Error, &object)
		named = [2]string{object.Type, object.Code}
	}
	for _, code := range named {
		if slices.Contains(errorCodes, code) {
			return code
		}
	}
	return ""
}

// limitWindow is the listed name of the window a harness's limit line speaks of: the line itself is not stored.
func limitWindow(line string) string {
	for _, window := range []string{"session limit", "weekly limit"} {
		if strings.Contains(strings.ToLower(line), window) {
			return window
		}
	}
	return "usage limit"
}

// statusAndCode says how a provider refused: "HTTP 400 invalid_grant".
func statusAndCode(status int, body []byte) string {
	said := "HTTP " + strconv.Itoa(status)
	if code := errorCode(body); code != "" {
		said += " " + code
	}
	return said
}
