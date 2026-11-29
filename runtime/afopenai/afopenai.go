// Package afopenai runs agentflow agents on OpenAI's Chat Completions API,
// or any gateway that speaks it, through the official OpenAI Go SDK. Model
// implements afagent.Model:
//
//	agent := &SupportAgent{Model: &afopenai.Model{Model: modelID}, Tools: impl}
//
// Point Options at another base URL (option.WithBaseURL) to use an
// OpenAI-compatible gateway. A structured output (Request.Output) is sent as
// a strict json_schema response_format.
//
// ResponsesModel runs agents on the Responses API instead, for reasoning
// models.
package afopenai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/shared"

	"github.com/omniaura/agentflow/runtime/afagent"
)

// Model is a chat model.
type Model struct {
	// Client is the API client. When nil, Complete uses one built from
	// Options, which reads OPENAI_API_KEY from the environment.
	Client  *openai.Client
	Options []option.RequestOption
	// Model is the model ID. It is required.
	Model string
	// MaxCompletionTokens caps each answer; 0 leaves it to the model.
	MaxCompletionTokens int64
	// Params, when set, adjusts each request before it is sent: to set
	// reasoning effort, tool_choice or parallel tool calls, for example.
	Params func(*openai.ChatCompletionNewParams)
}

// errorPrefix marks failed tool results, which Chat Completions has no
// field for.
const errorPrefix = "Error: "

// Complete sends one turn of the conversation to the model.
func (m *Model) Complete(ctx context.Context, req afagent.Request) (afagent.Response, error) {
	if m.Model == "" {
		return afagent.Response{}, errors.New("afopenai: Model.Model is empty")
	}
	params, err := m.params(req)
	if err != nil {
		return afagent.Response{}, err
	}
	client := m.Client
	if client == nil {
		c := openai.NewClient(m.Options...)
		client = &c
	}
	if !wantsStream(req) {
		cc, err := client.Chat.Completions.New(ctx, params)
		if err != nil {
			return afagent.Response{}, apiError(err)
		}
		return response(cc)
	}
	// Someone is listening: stream, and accumulate the same completion.
	params.StreamOptions.IncludeUsage = openai.Bool(true)
	stream := client.Chat.Completions.NewStreaming(ctx, params)
	defer stream.Close()
	var acc openai.ChatCompletionAccumulator
	type seenCall struct {
		id, name string
	}
	seenCalls := map[int64]seenCall{}
	inReasoning := false
	finishReasoning := func() {
		if inReasoning {
			inReasoning = false
			if req.OnReasoningDone != nil {
				req.OnReasoningDone()
			}
		}
	}
	defer finishReasoning()
	for stream.Next() {
		chunk := stream.Current()
		if !acc.AddChunk(chunk) {
			return partialChatResponse(&acc.ChatCompletion), errors.New("afopenai: the stream sent an inconsistent chunk")
		}
		for _, c := range chunk.Choices {
			if c.Index != 0 {
				continue
			}
			if reasoning := chatReasoningDelta(c.Delta); reasoning != "" {
				inReasoning = true
				if req.OnReasoning != nil {
					req.OnReasoning(reasoning)
				}
			}
			if c.Delta.Content != "" {
				finishReasoning()
				if req.OnText != nil {
					req.OnText(c.Delta.Content)
				}
			}
			for _, tc := range c.Delta.ToolCalls {
				finishReasoning()
				cur := seenCalls[tc.Index]
				if tc.ID != "" {
					cur.id = tc.ID
				}
				if tc.Function.Name != "" {
					cur.name = tc.Function.Name
				}
				seenCalls[tc.Index] = cur
				if req.OnToolCallDelta != nil && (tc.ID != "" || tc.Function.Name != "" || tc.Function.Arguments != "") {
					req.OnToolCallDelta(cur.id, cur.name, tc.Function.Arguments)
				}
			}
		}
	}
	if err := stream.Err(); err != nil {
		return partialChatResponse(&acc.ChatCompletion), apiError(err)
	}
	finishReasoning()
	if req.OnToolCallDone != nil && len(seenCalls) > 0 {
		for _, idx := range slices.Sorted(maps.Keys(seenCalls)) {
			c := seenCalls[idx]
			req.OnToolCallDone(c.id, c.name)
		}
	}
	return response(&acc.ChatCompletion)
}

func wantsStream(req afagent.Request) bool {
	return req.OnText != nil || req.OnReasoning != nil || req.OnReasoningDone != nil || req.OnToolCallDelta != nil || req.OnToolCallDone != nil
}

func chatReasoningDelta(delta openai.ChatCompletionChunkChoiceDelta) string {
	raw := delta.RawJSON()
	if raw == "" || !strings.Contains(raw, "reasoning") {
		return ""
	}
	var extra struct {
		ReasoningContent string `json:"reasoning_content"`
		Reasoning        string `json:"reasoning"`
	}
	if err := json.Unmarshal([]byte(raw), &extra); err != nil {
		return ""
	}
	if extra.ReasoningContent != "" {
		return extra.ReasoningContent
	}
	return extra.Reasoning
}

func partialChatResponse(cc *openai.ChatCompletion) afagent.Response {
	u := cc.Usage
	resp := afagent.Response{Usage: afagent.Usage{
		InputTokens:       int(u.PromptTokens),
		CachedInputTokens: int(u.PromptTokensDetails.CachedTokens),
		OutputTokens:      int(u.CompletionTokens),
		ReasoningTokens:   int(u.CompletionTokensDetails.ReasoningTokens),
	}}
	if len(cc.Choices) > 0 {
		c := cc.Choices[0]
		resp.FinishReason = c.FinishReason
		var calls []afagent.ToolCall
		for _, tc := range c.Message.ToolCalls {
			if tc.Type == "function" || tc.Type == "" {
				calls = append(calls, afagent.ToolCall{ID: tc.ID, Name: tc.Function.Name, Arguments: tc.Function.Arguments})
			}
		}
		if c.Message.Content != "" || len(calls) > 0 {
			resp.Message = afagent.Message{Role: afagent.Assistant, Content: c.Message.Content, ToolCalls: calls}
		}
	}
	return resp
}

func (m *Model) params(req afagent.Request) (openai.ChatCompletionNewParams, error) {
	p := openai.ChatCompletionNewParams{Model: shared.ChatModel(m.Model)}
	if m.MaxCompletionTokens > 0 {
		p.MaxCompletionTokens = openai.Int(m.MaxCompletionTokens)
	}
	if req.PromptCacheKey != "" {
		p.PromptCacheKey = openai.String(req.PromptCacheKey)
	}
	if req.System != "" {
		p.Messages = append(p.Messages, openai.SystemMessage(req.System))
	}
	for i, msg := range req.Messages {
		switch msg.Role {
		case afagent.User:
			u, err := userMessage(msg)
			if err != nil {
				return p, fmt.Errorf("afopenai: message %d: %w", i, err)
			}
			p.Messages = append(p.Messages, u)
		case afagent.Assistant:
			p.Messages = append(p.Messages, assistant(msg))
		case afagent.Tool:
			content := msg.Content
			if msg.IsError {
				content = errorPrefix + content
			}
			p.Messages = append(p.Messages, openai.ToolMessage(content, msg.ToolCallID))
		default:
			return p, fmt.Errorf("afopenai: message %d has unknown role %q", i, msg.Role)
		}
	}
	for _, t := range req.Tools {
		var schema shared.FunctionParameters
		if err := json.Unmarshal(t.Schema, &schema); err != nil {
			return p, fmt.Errorf("afopenai: tool %s: schema: %w", t.Name, err)
		}
		fn := shared.FunctionDefinitionParam{Name: t.Name, Parameters: schema}
		if t.Description != "" {
			fn.Description = openai.String(t.Description)
		}
		p.Tools = append(p.Tools, openai.ChatCompletionFunctionTool(fn))
	}
	if req.NoToolCalls && len(p.Tools) > 0 {
		p.ToolChoice.OfAuto = openai.String(string(openai.ChatCompletionToolChoiceOptionAutoNone))
	}
	if req.Output != nil {
		var schema map[string]any
		if err := json.Unmarshal(req.Output.Schema, &schema); err != nil {
			return p, fmt.Errorf("afopenai: output %s: schema: %w", req.Output.Name, err)
		}
		format := shared.ResponseFormatJSONSchemaJSONSchemaParam{Name: req.Output.Name, Schema: schema, Strict: openai.Bool(!req.Output.NonStrict)}
		if req.Output.Description != "" {
			format.Description = openai.String(req.Output.Description)
		}
		p.ResponseFormat.OfJSONSchema = &shared.ResponseFormatJSONSchemaParam{JSONSchema: format}
	}
	if m.Params != nil {
		m.Params(&p)
	}
	return p, nil
}

func userMessage(msg afagent.Message) (openai.ChatCompletionMessageParamUnion, error) {
	if len(msg.Parts) == 0 {
		return openai.UserMessage(msg.Content), nil
	}
	parts := make([]openai.ChatCompletionContentPartUnionParam, 0, len(msg.Parts)+1)
	if msg.Content != "" {
		parts = append(parts, openai.TextContentPart(msg.Content))
	}
	for _, part := range msg.Parts {
		switch part.Kind {
		case afagent.PartText:
			if part.Text != "" {
				parts = append(parts, openai.TextContentPart(part.Text))
			}
		case afagent.PartImage:
			url := part.URL
			if url == "" && len(part.Data) > 0 {
				mime := part.MIMEType
				if mime == "" {
					mime = "image/png"
				}
				url = "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(part.Data)
			}
			if url == "" {
				return openai.ChatCompletionMessageParamUnion{}, errors.New("image part has neither url nor data")
			}
			parts = append(parts, openai.ImageContentPart(openai.ChatCompletionContentPartImageImageURLParam{URL: url}))
		case afagent.PartFile:
			var fp openai.ChatCompletionContentPartFileFileParam
			switch {
			case len(part.Data) > 0:
				fp.FileData = openai.String(fileDataURI(part.Data, part.MIMEType))
			case strings.HasPrefix(part.URL, "data:"):
				fp.FileData = openai.String(part.URL)
			case part.URL != "":
				return openai.ChatCompletionMessageParamUnion{}, errors.New("file part url is not supported by chat completions; provide data or a data: URI instead")
			default:
				return openai.ChatCompletionMessageParamUnion{}, errors.New("file part has neither url nor data")
			}
			if part.Filename != "" {
				fp.Filename = openai.String(part.Filename)
			}
			parts = append(parts, openai.FileContentPart(fp))
		default:
			return openai.ChatCompletionMessageParamUnion{}, fmt.Errorf("unknown content part kind %q", part.Kind)
		}
	}
	if len(parts) == 0 {
		return openai.ChatCompletionMessageParamUnion{}, errors.New("user message has no content")
	}
	return openai.UserMessage(parts), nil
}

func fileDataURI(data []byte, mime string) string {
	mime = strings.TrimSpace(mime)
	if mime == "" {
		mime = "application/pdf"
	}
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
}

func assistant(msg afagent.Message) openai.ChatCompletionMessageParamUnion {
	var a openai.ChatCompletionAssistantMessageParam
	if msg.Content != "" {
		a.Content.OfString = openai.String(msg.Content)
	}
	for _, c := range msg.ToolCalls {
		args := c.Arguments
		if args == "" {
			args = "{}"
		}
		a.ToolCalls = append(a.ToolCalls, openai.ChatCompletionMessageToolCallUnionParam{
			OfFunction: &openai.ChatCompletionMessageFunctionToolCallParam{
				ID:       c.ID,
				Function: openai.ChatCompletionMessageFunctionToolCallFunctionParam{Name: c.Name, Arguments: args},
			},
		})
	}
	return openai.ChatCompletionMessageParamUnion{OfAssistant: &a}
}

func response(cc *openai.ChatCompletion) (afagent.Response, error) {
	u := cc.Usage
	resp := afagent.Response{Usage: afagent.Usage{
		InputTokens:       int(u.PromptTokens),
		CachedInputTokens: int(u.PromptTokensDetails.CachedTokens),
		OutputTokens:      int(u.CompletionTokens),
		ReasoningTokens:   int(u.CompletionTokensDetails.ReasoningTokens),
	}}
	if len(cc.Choices) == 0 {
		return resp, errors.New("afopenai: the response has no choices")
	}
	choice := cc.Choices[0]
	resp.FinishReason = choice.FinishReason
	switch {
	case choice.FinishReason == "length":
		return resp, fmt.Errorf("afopenai: finish reason length: %w", afagent.ErrTruncated)
	case choice.FinishReason == "content_filter":
		return resp, fmt.Errorf("afopenai: finish reason content_filter: %w", afagent.ErrRefused)
	case choice.Message.Refusal != "":
		return resp, fmt.Errorf("afopenai: %w: %s", afagent.ErrRefused, choice.Message.Refusal)
	}
	resp.Message = afagent.Message{Role: afagent.Assistant, Content: choice.Message.Content}
	for _, c := range choice.Message.ToolCalls {
		if c.Type != "function" {
			return resp, fmt.Errorf("afopenai: unsupported %s tool call %s", c.Type, c.ID)
		}
		resp.Message.ToolCalls = append(resp.Message.ToolCalls, afagent.ToolCall{ID: c.ID, Name: c.Function.Name, Arguments: c.Function.Arguments})
	}
	return resp, nil
}

var _ afagent.Model = (*Model)(nil)

// apiError wraps a failed request, as an *afagent.ModelError with the
// status and Retry-After hint when the API answered with an error.
func apiError(err error) error {
	err = fmt.Errorf("afopenai: %w", err)
	var e *openai.Error
	if !errors.As(err, &e) {
		return err
	}
	me := &afagent.ModelError{Status: e.StatusCode, Err: err}
	if e.Response != nil {
		me.RetryAfter = afagent.RetryAfter(e.Response.Header)
	}
	return me
}
