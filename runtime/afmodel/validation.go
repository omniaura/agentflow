package afmodel

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"unicode"

	"github.com/omniaura/agentflow/runtime/afagent"
)

const (
	// DefaultMaxToolValidationRecoveries is the recommended cap on
	// provider-side tool_use_failed self-correction retries per turn.
	DefaultMaxToolValidationRecoveries = 2

	maxValidationReasonChars = 240
)

var functionDeclarationPathPattern = regexp.MustCompile(`(?i)function_declarations\s*\[`)

// IsToolCallValidationError detects upstream HTTP 400/422 rejections caused by
// the model emitting a tool call that failed the provider's argument/schema
// validator (for example Groq/Cerebras/OpenRouter "tool_use_failed" or
// "tool call validation failed"). Context-window rejections and server-side
// tool-definition errors (such as function_declarations[...]) are excluded.
func IsToolCallValidationError(err error) (string, bool) {
	if err == nil {
		return "", false
	}

	var me *afagent.ModelError
	if errors.As(err, &me) && (me == nil || me.Err == nil) {
		return "", false
	}
	if IsContextOverflow(err) {
		return "", false
	}

	status := 0
	rawJSON := ""
	code := ""
	msg := ""

	if me != nil {
		status = me.Status
		msg = me.Err.Error()
	}
	if status == 0 {
		var statusErr interface{ StatusCode() int }
		if errors.As(err, &statusErr) {
			status = statusErr.StatusCode()
		}
	}
	if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity {
		return "", false
	}

	var rj rawJSONProviderError
	if errors.As(err, &rj) {
		rawJSON = rj.RawJSON()
	}
	if rawJSON != "" {
		c, m := parseProviderValidationEnvelope(rawJSON)
		if c != "" {
			code = c
		}
		if m != "" {
			msg = m
		}
	}
	if msg == "" {
		msg = err.Error()
	}

	combined := code + " " + msg + " " + rawJSON
	if functionDeclarationPathPattern.MatchString(combined) {
		return "", false
	}
	lower := strings.ToLower(combined)
	matched := strings.EqualFold(strings.TrimSpace(code), "tool_use_failed") ||
		strings.Contains(lower, "tool call validation failed") ||
		strings.Contains(lower, "failed to validate tool call") ||
		strings.Contains(lower, `"tool_use_failed"`)
	if !matched {
		return "", false
	}
	reason := sanitizeValidationReason(msg)
	if reason == "" {
		reason = "provider rejected tool call arguments against the tool schema"
	}
	return reason, true
}

func parseProviderValidationEnvelope(raw string) (code, message string) {
	var env struct {
		Code    json.RawMessage `json:"code"`
		Message string          `json:"message"`
		Error   json.RawMessage `json:"error"`
	}
	if json.Unmarshal([]byte(raw), &env) != nil {
		return "", ""
	}
	if len(env.Error) > 0 && len(env.Code) == 0 && env.Message == "" {
		nested := env.Error
		if json.Unmarshal(nested, &env) != nil {
			return "", ""
		}
	}
	var c string
	if json.Unmarshal(env.Code, &c) == nil {
		code = c
	}
	return code, env.Message
}

func sanitizeValidationReason(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(trimmed), maxValidationReasonChars))
	lastSpace := false
	for _, r := range trimmed {
		if b.Len() >= maxValidationReasonChars {
			break
		}
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		b.WriteRune(r)
		lastSpace = false
	}
	return strings.TrimSpace(b.String())
}

// ToolCallValidationFeedbackPrompt builds the corrective user prompt fed back
// into an agent loop after IsToolCallValidationError matches.
func ToolCallValidationFeedbackPrompt(reason string) string {
	reason = sanitizeValidationReason(reason)
	if reason == "" {
		reason = "provider rejected tool call arguments against the tool schema"
	}
	return "Your previous tool call was rejected by the tool schema validator (" + reason + "). Retry with a strict, valid JSON object whose fields match the tool's declared parameter schema (no NaN/Infinity tokens or missing required fields), or answer directly if no tool call is needed."
}
