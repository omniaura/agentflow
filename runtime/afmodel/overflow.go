package afmodel

import (
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"github.com/omniaura/agentflow/runtime/afagent"
)

var providerWindowPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)maximum context length is\s+([0-9][0-9,]*)\s+tokens`),
	regexp.MustCompile(`(?i)prompt is too long:\s*[0-9,]+\s+tokens\s*>\s*([0-9][0-9,]*)`),
}

type rawJSONProviderError interface {
	RawJSON() string
}

// ParseContextLimit extracts a provider-reported context window token limit
// from err (including any wrapped RawJSON() payload) when present (requiring >= 64 tokens).
func ParseContextLimit(err error) (int32, bool) {
	if err == nil {
		return 0, false
	}
	var rj rawJSONProviderError
	if errors.As(err, &rj) {
		if n, ok := ParseContextLimitText(rj.RawJSON()); ok {
			return n, true
		}
	}
	return ParseContextLimitText(err.Error())
}

// ParseContextLimitText extracts a provider-reported context window token limit
// from error text when present (requiring >= 64 tokens).
func ParseContextLimitText(text string) (int32, bool) {
	for _, pattern := range providerWindowPatterns {
		match := pattern.FindStringSubmatch(text)
		if len(match) != 2 {
			continue
		}
		n, err := strconv.ParseInt(strings.ReplaceAll(match[1], ",", ""), 10, 32)
		if err != nil || n < 64 {
			continue
		}
		return int32(n), true
	}
	return 0, false
}

// IsStreamContextRejectionEnvelope reports whether raw is a JSON streaming
// error envelope with an explicit context-length or 400/413/invalid_request
// code.
func IsStreamContextRejectionEnvelope(raw string) bool {
	var envelope struct {
		Code    json.RawMessage `json:"code"`
		Message string          `json:"message"`
		Type    string          `json:"type"`
		Error   json.RawMessage `json:"error"`
	}
	if json.Unmarshal([]byte(raw), &envelope) != nil {
		return false
	}
	if len(envelope.Error) > 0 && len(envelope.Code) == 0 {
		nested := envelope.Error
		if json.Unmarshal(nested, &envelope) != nil {
			return false
		}
	}
	code := strings.TrimSpace(string(envelope.Code))
	if code == "null" {
		code = ""
	}
	return code == `"context_length_exceeded"` ||
		code == `"400"` || code == "400" ||
		code == `"413"` || code == "413" ||
		(code == "" && envelope.Type == "invalid_request_error")
}

// IsHTTPContextOverflow reports whether an HTTP status and provider body
// represent an explicit context-window overflow rejection (including HTTP 200
// SSE error envelopes).
func IsHTTPContextOverflow(status int, body string) bool {
	if (status == 0 || status == 200) && IsStreamContextRejectionEnvelope(body) {
		status = 400
	}
	if status != 400 && status != 413 {
		return false
	}
	lower := strings.ToLower(body)
	return strings.Contains(lower, "context_length_exceeded") ||
		strings.Contains(lower, "maximum context length") ||
		strings.Contains(lower, "prompt is too long") ||
		strings.Contains(lower, "exceeds the context window") ||
		strings.Contains(lower, "exceed the context window")
}

// IsContextOverflow reports whether err is an explicit provider context-window
// overflow rejection across *afagent.ModelError, OpenAI streaming envelopes,
// and wrapped SDK errors carrying RawJSON().
func IsContextOverflow(err error) bool {
	if err == nil {
		return false
	}
	var me *afagent.ModelError
	if errors.As(err, &me) {
		body := me.Error()
		var rj rawJSONProviderError
		if !errors.As(me.Err, &rj) || (rj != nil && strings.TrimSpace(rj.RawJSON()) == "") {
			var outer rawJSONProviderError
			if errors.As(err, &outer) && strings.TrimSpace(outer.RawJSON()) != "" {
				rj = outer
			} else {
				rj = nil
			}
		}
		if rj != nil {
			if raw := rj.RawJSON(); raw != "" {
				if (me.Status == 0 || me.Status == 200) && IsStreamContextRejectionEnvelope(raw) {
					return IsHTTPContextOverflow(400, raw+" "+body)
				}
				body = raw + " " + body
			}
		}
		return IsHTTPContextOverflow(me.Status, body)
	}
	var rj rawJSONProviderError
	if errors.As(err, &rj) {
		if raw := rj.RawJSON(); raw != "" && IsStreamContextRejectionEnvelope(raw) {
			status := 0
			var statusErr interface{ StatusCode() int }
			if errors.As(err, &statusErr) {
				status = statusErr.StatusCode()
			}
			if status == 0 || status == 200 {
				status = 400
			}
			return IsHTTPContextOverflow(status, raw+" "+err.Error())
		}
	}
	text := strings.TrimPrefix(err.Error(), "afopenai: ")
	raw, ok := strings.CutPrefix(text, "received error while streaming: ")
	if !ok || !IsStreamContextRejectionEnvelope(raw) {
		return false
	}
	return IsHTTPContextOverflow(400, raw)
}

// DefaultUnstructuredContextRecoveryMinChars is the minimum outgoing request
// size for treating a bodyless HTTP 400 as a likely context-window rejection.
const DefaultUnstructuredContextRecoveryMinChars = 512_000

// IsUnstructuredContextRejection reports whether a bodyless HTTP 400 on a very
// large outgoing request (>= minChars) should be treated as a likely context
// rejection.
func IsUnstructuredContextRejection(status int, rawJSON, code, message string, requestChars, minChars int) bool {
	if requestChars < minChars || status != 400 {
		return false
	}
	return strings.TrimSpace(rawJSON) == "" &&
		strings.TrimSpace(code) == "" &&
		strings.TrimSpace(message) == ""
}

// IsUnstructuredContextRejectionError inspects err for a bodyless HTTP 400
// *afagent.ModelError on a very large outgoing request.
func IsUnstructuredContextRejectionError(err error, requestChars int) bool {
	if err == nil || requestChars < DefaultUnstructuredContextRecoveryMinChars {
		return false
	}
	var me *afagent.ModelError
	if !errors.As(err, &me) || me.Status != 400 {
		return false
	}
	raw := ""
	var rj rawJSONProviderError
	if errors.As(me.Err, &rj) && strings.TrimSpace(rj.RawJSON()) != "" {
		raw = rj.RawJSON()
	} else if errors.As(err, &rj) {
		raw = rj.RawJSON()
	}
	msg := ""
	if me.Err != nil {
		msg = strings.TrimSpace(me.Err.Error())
		if isStatusOnly400(msg) {
			msg = ""
		}
	}
	return IsUnstructuredContextRejection(me.Status, raw, "", msg, requestChars, DefaultUnstructuredContextRecoveryMinChars)
}

func isStatusOnly400(msg string) bool {
	lower := strings.ToLower(msg)
	if lower == "400" || lower == "400 bad request" || lower == "http 400 bad request" {
		return true
	}
	if (strings.HasPrefix(lower, "post ") || strings.HasPrefix(lower, "get ")) && strings.HasSuffix(lower, `": 400 bad request`) {
		return true
	}
	return false
}
