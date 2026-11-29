package afopenai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"

	"github.com/omniaura/agentflow/runtime/afagent"
)

// NativeResponses is the Native provider name of messages from the
// Responses API: their data is the response's output items, as JSON.
const NativeResponses = "openai-responses"

// ResponsesModel runs agents on OpenAI's Responses API, for models such as
// reasoning models that are best served there. It implements
// afagent.Model:
//
//	model := &afopenai.ResponsesModel{Model: "o3", Reasoning: shared.ReasoningParam{Effort: shared.ReasoningEffortMedium, Summary: shared.ReasoningSummaryAuto}}
//
// It keeps no state on OpenAI's side (store is false): each assistant
// message keeps the response's output items, reasoning included, in
// Message.Native, and the next request sends them back. Reasoning summaries
// stream to Request.OnReasoning, the answer to Request.OnText.
type ResponsesModel struct {
	// Client is the API client. When nil, Complete uses one built from
	// Options, which reads OPENAI_API_KEY from the environment.
	Client  *openai.Client
	Options []option.RequestOption
	// Model is the model ID. It is required.
	Model string
	// MaxOutputTokens caps each answer, reasoning included; 0 leaves it to
	// the model.
	MaxOutputTokens int64
	// Reasoning sets a reasoning model's effort and summaries.
	Reasoning shared.ReasoningParam
	// Params, when set, adjusts each request before it is sent.
	Params func(*responses.ResponseNewParams)
}

var _ afagent.Model = (*ResponsesModel)(nil)

// Complete sends one turn of the conversation to the model.
func (m *ResponsesModel) Complete(ctx context.Context, req afagent.Request) (afagent.Response, error) {
	if m.Model == "" {
		return afagent.Response{}, errors.New("afopenai: ResponsesModel.Model is empty")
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
		r, err := client.Responses.New(ctx, params)
		if err != nil {
			return afagent.Response{}, apiError(err)
		}
		return responsesResult(r)
	}
	// Someone is listening: stream, and take the final response from the
	// event that ends the stream.
	stream := client.Responses.NewStreaming(ctx, params)
	defer stream.Close()
	type funcItem struct {
		callID, name string
		args         strings.Builder
	}
	funcItems := map[string]*funcItem{}
	var funcOrder []string
	var partialText strings.Builder
	buildPartial := func() afagent.Response {
		var calls []afagent.ToolCall
		for _, id := range funcOrder {
			fi := funcItems[id]
			if fi.callID != "" || fi.name != "" || fi.args.Len() > 0 {
				calls = append(calls, afagent.ToolCall{ID: fi.callID, Name: fi.name, Arguments: fi.args.String()})
			}
		}
		if partialText.Len() == 0 && len(calls) == 0 {
			return afagent.Response{}
		}
		return afagent.Response{
			Message: afagent.Message{
				Role:      afagent.Assistant,
				Content:   partialText.String(),
				ToolCalls: calls,
			},
		}
	}
	var final *responses.Response
	for stream.Next() {
		e := stream.Current()
		switch e.Type {
		case "response.output_text.delta":
			d := e.AsResponseOutputTextDelta().Delta
			partialText.WriteString(d)
			if req.OnText != nil {
				req.OnText(d)
			}
		case "response.reasoning_summary_text.delta":
			if req.OnReasoning != nil {
				req.OnReasoning(e.AsResponseReasoningSummaryTextDelta().Delta)
			}
		case "response.reasoning_summary_text.done":
			if req.OnReasoningDone != nil {
				req.OnReasoningDone()
			}
		case "response.output_item.added":
			added := e.AsResponseOutputItemAdded()
			if added.Item.Type == "function_call" {
				fc := added.Item.AsFunctionCall()
				fi := &funcItem{callID: fc.CallID, name: fc.Name}
				if fc.Arguments != "" {
					fi.args.WriteString(fc.Arguments)
				}
				if _, exists := funcItems[fc.ID]; !exists {
					funcOrder = append(funcOrder, fc.ID)
				}
				funcItems[fc.ID] = fi
			}
		case "response.function_call_arguments.delta":
			d := e.AsResponseFunctionCallArgumentsDelta()
			fi := funcItems[d.ItemID]
			if fi == nil {
				fi = &funcItem{}
				funcItems[d.ItemID] = fi
				funcOrder = append(funcOrder, d.ItemID)
			}
			fi.args.WriteString(d.Delta)
			if req.OnToolCallDelta != nil {
				req.OnToolCallDelta(fi.callID, fi.name, d.Delta)
			}
		case "response.function_call_arguments.done":
			d := e.AsResponseFunctionCallArgumentsDone()
			fi := funcItems[d.ItemID]
			if fi == nil {
				fi = &funcItem{}
				funcItems[d.ItemID] = fi
				funcOrder = append(funcOrder, d.ItemID)
			}
			if d.Arguments != "" {
				fi.args.Reset()
				fi.args.WriteString(d.Arguments)
			}
			if req.OnToolCallDone != nil {
				req.OnToolCallDone(fi.callID, fi.name)
			}
		case "response.completed":
			r := e.AsResponseCompleted().Response
			final = &r
		case "response.incomplete":
			r := e.AsResponseIncomplete().Response
			final = &r
		case "response.failed":
			r := e.AsResponseFailed().Response
			final = &r
		case "error":
			ev := e.AsError()
			return buildPartial(), responsesStreamError(ev.Code, ev.Message)
		}
	}
	if err := stream.Err(); err != nil {
		return buildPartial(), apiError(err)
	}
	if final == nil {
		return buildPartial(), errors.New("afopenai: the stream ended without a response")
	}
	return responsesResult(final)
}

func responsesStreamError(code, msg string) error {
	err := fmt.Errorf("afopenai: stream error: %s", msg)
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "rate_limit_exceeded":
		return &afagent.ModelError{Status: 429, Err: err}
	case "server_error", "service_unavailable", "overloaded":
		return &afagent.ModelError{Status: 503, Err: err}
	default:
		return err
	}
}

func (m *ResponsesModel) params(req afagent.Request) (responses.ResponseNewParams, error) {
	p := responses.ResponseNewParams{Model: shared.ResponsesModel(m.Model), Store: openai.Bool(false), Reasoning: m.Reasoning}
	if m.MaxOutputTokens > 0 {
		p.MaxOutputTokens = openai.Int(m.MaxOutputTokens)
	}
	if req.PromptCacheKey != "" {
		p.PromptCacheKey = openai.String(req.PromptCacheKey)
	}
	if req.System != "" {
		p.Instructions = openai.String(req.System)
	}
	if m.Reasoning.Effort != "" || m.Reasoning.Summary != "" {
		// Without stored state, reasoning travels back encrypted.
		p.Include = append(p.Include, responses.ResponseIncludableReasoningEncryptedContent)
	}
	var input responses.ResponseInputParam
	for i, msg := range req.Messages {
		switch msg.Role {
		case afagent.User:
			item, err := responsesUserItem(msg)
			if err != nil {
				return p, fmt.Errorf("afopenai: message %d: %w", i, err)
			}
			input = append(input, item)
		case afagent.Assistant:
			items, err := assistantItems(msg)
			if err != nil {
				return p, fmt.Errorf("afopenai: message %d: %w", i, err)
			}
			input = append(input, items...)
		case afagent.Tool:
			content := msg.Content
			if msg.IsError {
				content = errorPrefix + content
			}
			out := responses.ResponseInputItemParamOfFunctionCallOutput(content)
			out.OfFunctionCallOutput.CallID = openai.String(msg.ToolCallID)
			input = append(input, out)
		default:
			return p, fmt.Errorf("afopenai: message %d has unknown role %q", i, msg.Role)
		}
	}
	p.Input.OfInputItemList = input
	for _, t := range req.Tools {
		var schema map[string]any
		if err := json.Unmarshal(t.Schema, &schema); err != nil {
			return p, fmt.Errorf("afopenai: tool %s: schema: %w", t.Name, err)
		}
		// Not strict: optional parameters aren't in required, which
		// strict mode rejects. The tool's decoder checks the arguments.
		tool := responses.ToolParamOfFunction(t.Name, schema, false)
		if t.Description != "" {
			tool.OfFunction.Description = openai.String(t.Description)
		}
		p.Tools = append(p.Tools, tool)
	}
	if req.NoToolCalls && len(p.Tools) > 0 {
		p.ToolChoice.OfToolChoiceMode = param.NewOpt(responses.ToolChoiceOptionsNone)
	}
	if req.Output != nil {
		var schema map[string]any
		if err := json.Unmarshal(req.Output.Schema, &schema); err != nil {
			return p, fmt.Errorf("afopenai: output %s: schema: %w", req.Output.Name, err)
		}
		format := &responses.ResponseFormatTextJSONSchemaConfigParam{Name: req.Output.Name, Schema: schema, Strict: openai.Bool(!req.Output.NonStrict)}
		if req.Output.Description != "" {
			format.Description = openai.String(req.Output.Description)
		}
		p.Text.Format.OfJSONSchema = format
	}
	if m.Params != nil {
		m.Params(&p)
	}
	return p, nil
}

func responsesUserItem(msg afagent.Message) (responses.ResponseInputItemUnionParam, error) {
	if len(msg.Parts) == 0 {
		return responses.ResponseInputItemParamOfMessage(msg.Content, responses.EasyInputMessageRoleUser), nil
	}
	list := make(responses.ResponseInputMessageContentListParam, 0, len(msg.Parts)+1)
	if msg.Content != "" {
		list = append(list, responses.ResponseInputContentParamOfInputText(msg.Content))
	}
	for _, part := range msg.Parts {
		switch part.Kind {
		case afagent.PartText:
			if part.Text != "" {
				list = append(list, responses.ResponseInputContentParamOfInputText(part.Text))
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
				return responses.ResponseInputItemUnionParam{}, errors.New("image part has neither url nor data")
			}
			img := responses.ResponseInputContentParamOfInputImage(responses.ResponseInputImageDetailAuto)
			img.OfInputImage.ImageURL = openai.String(url)
			list = append(list, img)
		case afagent.PartFile:
			fp := &responses.ResponseInputFileParam{}
			switch {
			case len(part.Data) > 0:
				fp.FileData = openai.String(fileDataURI(part.Data, part.MIMEType))
			case strings.HasPrefix(part.URL, "data:"):
				fp.FileData = openai.String(part.URL)
			case part.URL != "":
				fp.FileURL = openai.String(part.URL)
			default:
				return responses.ResponseInputItemUnionParam{}, errors.New("file part has neither url nor data")
			}
			if part.Filename != "" {
				fp.Filename = openai.String(part.Filename)
			}
			list = append(list, responses.ResponseInputContentUnionParam{OfInputFile: fp})
		default:
			return responses.ResponseInputItemUnionParam{}, fmt.Errorf("unknown content part kind %q", part.Kind)
		}
	}
	if len(list) == 0 {
		return responses.ResponseInputItemUnionParam{}, errors.New("user message has no content")
	}
	return responses.ResponseInputItemParamOfMessage(list, responses.EasyInputMessageRoleUser), nil
}

// assistantItems are the input items of an assistant message: the output
// items the Responses API gave it, as they were, or else ones built from
// its text and tool calls, as a message from another provider needs.
func assistantItems(msg afagent.Message) ([]responses.ResponseInputItemUnionParam, error) {
	if n := msg.Native; n != nil && n.Provider == NativeResponses {
		var raw []json.RawMessage
		if err := json.Unmarshal(n.Data, &raw); err != nil {
			return nil, fmt.Errorf("native output items: %w", err)
		}
		items := make([]responses.ResponseInputItemUnionParam, 0, len(raw))
		for _, r := range raw {
			var item struct {
				Type             string  `json:"type"`
				EncryptedContent *string `json:"encrypted_content"`
			}
			if err := json.Unmarshal(r, &item); err != nil {
				return nil, fmt.Errorf("native output item: %w", err)
			}
			// Nothing is stored on OpenAI's side, so reasoning can only go
			// back encrypted; without that, the API rejects its ID.
			if item.Type == "reasoning" && item.EncryptedContent == nil {
				continue
			}
			items = append(items, param.Override[responses.ResponseInputItemUnionParam](r))
		}
		return items, nil
	}
	var items []responses.ResponseInputItemUnionParam
	if msg.Content != "" {
		items = append(items, responses.ResponseInputItemParamOfMessage(msg.Content, responses.EasyInputMessageRoleAssistant))
	}
	for _, c := range msg.ToolCalls {
		args := c.Arguments
		if args == "" {
			args = "{}"
		}
		items = append(items, responses.ResponseInputItemParamOfFunctionCall(args, c.ID, c.Name))
	}
	return items, nil
}

func responsesResult(r *responses.Response) (afagent.Response, error) {
	resp := afagent.Response{
		Usage: afagent.Usage{
			InputTokens:       int(r.Usage.InputTokens),
			CachedInputTokens: int(r.Usage.InputTokensDetails.CachedTokens),
			OutputTokens:      int(r.Usage.OutputTokens),
			ReasoningTokens:   int(r.Usage.OutputTokensDetails.ReasoningTokens),
		},
	}
	switch r.Status {
	case responses.ResponseStatusIncomplete:
		reason := r.IncompleteDetails.Reason
		if reason == "content_filter" {
			return resp, fmt.Errorf("afopenai: incomplete: %s: %w", reason, afagent.ErrRefused)
		}
		return resp, fmt.Errorf("afopenai: incomplete: %s: %w", reason, afagent.ErrTruncated)
	case responses.ResponseStatusFailed:
		msg := r.Error.Message
		if msg == "" {
			msg = "no reason given"
		}
		return resp, fmt.Errorf("afopenai: response failed: %s", msg)
	case responses.ResponseStatusCancelled:
		return resp, errors.New("afopenai: response cancelled")
	}
	msg := afagent.Message{Role: afagent.Assistant}
	var text strings.Builder
	raw := make([]json.RawMessage, 0, len(r.Output))
	for _, item := range r.Output {
		raw = append(raw, json.RawMessage(item.RawJSON()))
		switch item.Type {
		case "message":
			for _, c := range item.AsMessage().Content {
				switch c.Type {
				case "output_text":
					text.WriteString(c.Text)
				case "refusal":
					return resp, fmt.Errorf("afopenai: %w: %s", afagent.ErrRefused, c.Refusal)
				}
			}
		case "function_call":
			fc := item.AsFunctionCall()
			msg.ToolCalls = append(msg.ToolCalls, afagent.ToolCall{ID: fc.CallID, Name: fc.Name, Arguments: fc.Arguments})
		}
	}
	msg.Content = text.String()
	data, err := json.Marshal(raw)
	if err != nil {
		return resp, err
	}
	msg.Native = &afagent.Native{Provider: NativeResponses, Data: data}
	resp.Message = msg
	if len(msg.ToolCalls) > 0 {
		resp.FinishReason = "tool_calls"
	} else {
		resp.FinishReason = "stop"
	}
	return resp, nil
}
