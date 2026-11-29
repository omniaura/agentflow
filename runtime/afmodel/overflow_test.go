package afmodel

import (
	"errors"
	"testing"

	"github.com/omniaura/agentflow/runtime/afagent"
)

type stubRawErr struct {
	msg string
	raw string
}

func (e stubRawErr) Error() string   { return e.msg }
func (e stubRawErr) RawJSON() string { return e.raw }

func TestIsContextOverflowAndParseLimit(t *testing.T) {
	// OpenAI 400 context_length_exceeded wrapped in ModelError.
	err := &afagent.ModelError{
		Status: 400,
		Err:    errors.New("This model's maximum context length is 128,000 tokens"),
	}
	if !IsContextOverflow(err) {
		t.Fatal("expected context overflow")
	}
	if limit, ok := ParseContextLimit(err); !ok || limit != 128000 {
		t.Fatalf("ParseContextLimit = (%d, %v), want (128000, true)", limit, ok)
	}

	// Anthropic HTTP 200 SSE event: error envelope.
	sseErr := &afagent.ModelError{
		Status: 200,
		Err: stubRawErr{
			msg: "POST 200 OK",
			raw: `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 215000 tokens > 200000 maximum"}}`,
		},
	}
	if !IsContextOverflow(sseErr) {
		t.Fatal("expected Anthropic HTTP-200 SSE context overflow")
	}
	if limit, ok := ParseContextLimit(sseErr); !ok || limit != 200000 {
		t.Fatalf("ParseContextLimit(sseErr) = (%d, %v), want (200000, true)", limit, ok)
	}

	// OpenAI streaming plain error prefix (both flat and nested {"error":{...}}).
	streamErr := errors.New(`received error while streaming: {"code":"context_length_exceeded","message":"maximum context length is 32768 tokens"}`)
	if !IsContextOverflow(streamErr) {
		t.Fatal("expected OpenAI streaming context overflow")
	}
	nestedStreamErr := errors.New(`received error while streaming: {"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"maximum context length is 32768 tokens"}}`)
	if !IsContextOverflow(nestedStreamErr) {
		t.Fatal("expected nested OpenAI streaming context overflow")
	}

	// HTTP 413 with invalid_request_error envelope or quoted "413" code.
	err413 := &afagent.ModelError{
		Status: 413,
		Err: stubRawErr{
			msg: "413 Request Entity Too Large",
			raw: `{"type":"error","error":{"type":"invalid_request_error","message":"request body too big"}}`,
		},
	}
	if !IsContextOverflow(err413) {
		t.Fatal("expected HTTP 413 invalid_request_error envelope to be treated as context overflow")
	}
	quoted413 := &afagent.ModelError{
		Status: 413,
		Err: stubRawErr{
			msg: "413",
			raw: `{"code":"413","message":"payload too large"}`,
		},
	}
	if !IsContextOverflow(quoted413) {
		t.Fatal("expected HTTP 413 quoted code envelope to be treated as context overflow")
	}

	// Auth / rate-limit errors must NOT match.
	authErr := &afagent.ModelError{Status: 401, Err: errors.New("context_length_exceeded")}
	if IsContextOverflow(authErr) {
		t.Fatal("401 must not be treated as context overflow")
	}

	// Unstructured bodyless 400 check.
	if !IsUnstructuredContextRejection(400, "", "", "", 600_000, 512_000) {
		t.Fatal("expected unstructured context rejection for huge prompt")
	}
	if IsUnstructuredContextRejection(400, "", "", "", 10_000, 512_000) {
		t.Fatal("small prompt must not match unstructured context rejection")
	}
}
