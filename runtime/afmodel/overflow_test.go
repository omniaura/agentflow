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

type stubStatusRawErr struct {
	msg    string
	raw    string
	status int
}

func (e stubStatusRawErr) Error() string   { return e.msg }
func (e stubStatusRawErr) RawJSON() string { return e.raw }
func (e stubStatusRawErr) StatusCode() int { return e.status }

type outerRawWrapper struct {
	raw string
	err error
}

func (e outerRawWrapper) Error() string   { return e.err.Error() }
func (e outerRawWrapper) RawJSON() string { return e.raw }
func (e outerRawWrapper) Unwrap() error   { return e.err }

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

	// Nested HTTP 200 error envelope with explicit JSON null code.
	nullCodeSSE := &afagent.ModelError{
		Status: 200,
		Err: stubRawErr{
			msg: "POST 200 OK",
			raw: `{"type":"error","error":{"type":"invalid_request_error","code":null,"message":"prompt is too long: 215000 tokens > 200000 maximum"}}`,
		},
	}
	if !IsContextOverflow(nullCodeSSE) {
		t.Fatal("expected nested HTTP 200 envelope with null code to be treated as context overflow")
	}

	// OpenAI streaming plain error prefix (bare, nested, and afopenai-wrapped).
	streamErr := errors.New(`received error while streaming: {"code":"context_length_exceeded","message":"maximum context length is 32768 tokens"}`)
	if !IsContextOverflow(streamErr) {
		t.Fatal("expected OpenAI streaming context overflow")
	}
	nestedStreamErr := errors.New(`received error while streaming: {"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"maximum context length is 32768 tokens"}}`)
	if !IsContextOverflow(nestedStreamErr) {
		t.Fatal("expected nested OpenAI streaming context overflow")
	}
	adapterStreamErr := errors.New(`afopenai: received error while streaming: {"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"maximum context length is 32768 tokens"}}`)
	if !IsContextOverflow(adapterStreamErr) {
		t.Fatal("expected afopenai-wrapped streaming context overflow")
	}

	// Unwrapped RawJSON() provider error without ModelError.
	rawOnlyErr := stubRawErr{
		msg: "request failed",
		raw: `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"maximum context length is 32768 tokens"}}`,
	}
	if !IsContextOverflow(rawOnlyErr) {
		t.Fatal("expected wrapped RawJSON() error without ModelError to match")
	}

	// Generic HTTP 413 payload-size rejections must NOT match; explicit context-overflow 413 MUST match.
	err413 := &afagent.ModelError{
		Status: 413,
		Err: stubRawErr{
			msg: "413 Request Entity Too Large",
			raw: `{"type":"error","error":{"type":"invalid_request_error","message":"request body too big"}}`,
		},
	}
	if IsContextOverflow(err413) {
		t.Fatal("generic HTTP 413 request body too big must not be treated as context overflow")
	}
	quoted413 := &afagent.ModelError{
		Status: 413,
		Err: stubRawErr{
			msg: "413",
			raw: `{"code":"413","message":"payload too large"}`,
		},
	}
	if IsContextOverflow(quoted413) {
		t.Fatal("generic HTTP 413 payload too large must not be treated as context overflow")
	}
	context413 := &afagent.ModelError{
		Status: 413,
		Err: stubRawErr{
			msg: "413",
			raw: `{"code":"413","message":"prompt is too long: 215000 tokens > 200000 maximum"}`,
		},
	}
	if !IsContextOverflow(context413) {
		t.Fatal("HTTP 413 with explicit prompt-is-too-long body must be treated as context overflow")
	}

	// Auth / rate-limit errors must NOT match, including unwrapped RawJSON()+StatusCode() errors
	// and outer RawJSON() wrappers around a non-overflow ModelError.
	authErr := &afagent.ModelError{Status: 401, Err: errors.New("context_length_exceeded")}
	if IsContextOverflow(authErr) {
		t.Fatal("401 must not be treated as context overflow")
	}
	status429Raw := stubStatusRawErr{
		msg:    "rate limited",
		status: 429,
		raw:    `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"maximum context length is 32768 tokens"}}`,
	}
	if IsContextOverflow(status429Raw) {
		t.Fatal("429 RawJSON+StatusCode error must not be treated as context overflow")
	}
	outerWrap := outerRawWrapper{
		raw: `{"error":{"type":"invalid_request_error","code":"context_length_exceeded"}}`,
		err: &afagent.ModelError{
			Status: 400,
			Err: stubRawErr{
				msg: "400 Bad Request",
				raw: `{"error":{"type":"invalid_request_error","message":"invalid tool parameter"}}`,
			},
		},
	}
	if IsContextOverflow(outerWrap) {
		t.Fatal("outer RawJSON wrapper must not override ModelError.Err RawJSON payload")
	}
	emptyInnerWrap := outerRawWrapper{
		raw: `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"maximum context length is 32768 tokens"}}`,
		err: &afagent.ModelError{
			Status: 400,
			Err: stubRawErr{
				msg: "400 Bad Request",
				raw: "",
			},
		},
	}
	if !IsContextOverflow(emptyInnerWrap) {
		t.Fatal("outer RawJSON wrapper should be used when inner RawJSON is empty")
	}

	// Unstructured bodyless 400 check.
	if !IsUnstructuredContextRejection(400, "", "", "", 600_000, 512_000) {
		t.Fatal("expected unstructured context rejection for huge prompt")
	}
	if IsUnstructuredContextRejection(400, "", "", "", 10_000, 512_000) {
		t.Fatal("small prompt must not match unstructured context rejection")
	}

	// Empty outer RawJSON wrapper must not mask a structured inner ModelError payload.
	emptyOuterStructuredInner := outerRawWrapper{
		raw: "",
		err: &afagent.ModelError{
			Status: 400,
			Err: stubRawErr{
				msg: "400 Bad Request",
				raw: `{"error":{"type":"invalid_request_error","message":"invalid tool schema"}}`,
			},
		},
	}
	if IsUnstructuredContextRejectionError(emptyOuterStructuredInner, DefaultUnstructuredContextRecoveryMinChars) {
		t.Fatal("structured inner RawJSON must not be classified as an unstructured bodyless 400")
	}

	// Whitespace-only inner RawJSON must fall back to outer RawJSON in IsContextOverflow.
	whitespaceInnerWrap := outerRawWrapper{
		raw: `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"maximum context length is 32768 tokens"}}`,
		err: &afagent.ModelError{
			Status: 400,
			Err: stubRawErr{
				msg: "400 Bad Request",
				raw: "   \n\t ",
			},
		},
	}
	if !IsContextOverflow(whitespaceInnerWrap) {
		t.Fatal("whitespace-only inner RawJSON must fall back to outer overflow payload")
	}

	// Diagnostic error ending in "400 Bad Request" without RawJSON must not be classified as bodyless.
	diagnostic400 := &afagent.ModelError{Status: 400, Err: errors.New("invalid tool schema: 400 Bad Request")}
	if IsUnstructuredContextRejectionError(diagnostic400, DefaultUnstructuredContextRecoveryMinChars) {
		t.Fatal("diagnostic 400 message must not be treated as bodyless")
	}
	transport400 := &afagent.ModelError{Status: 400, Err: errors.New(`Post "https://api.openai.com/v1/chat/completions": 400 Bad Request`)}
	if !IsUnstructuredContextRejectionError(transport400, DefaultUnstructuredContextRecoveryMinChars) {
		t.Fatal("bodyless HTTP transport 400 must be recognized on huge requests")
	}
}
