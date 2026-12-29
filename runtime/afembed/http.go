package afembed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// maxAnswer bounds an answer: 256 vectors of 4,096 numbers fit several times.
const maxAnswer = 64 << 20

// OpenAI calls an OpenAI-compatible /embeddings route.
type OpenAI struct {
	// BaseURL ends before /embeddings, such as http://localhost:8080/v1.
	BaseURL string
	// Name is the model's name on this server. Empty means the Spec's ID.
	Name string
	Spec Model
	// Authorize sets the request's credentials. It may be nil.
	Authorize func(*http.Request) error
	// Client is http.DefaultClient when nil. Bound calls with the context.
	Client *http.Client
	// Batch is the most texts per request, 32 when 0.
	Batch int
	// SendDims asks the server for Spec.Dims. Leave it off for servers that
	// refuse the field; the vectors are cut here either way.
	SendDims bool
}

// Model implements Embedder.
func (c *OpenAI) Model() Model { return c.Spec }

// Embed implements Embedder. It sends the batches one after another and
// returns nothing if one of them fails.
func (c *OpenAI) Embed(ctx context.Context, role Role, texts []string) (Result, error) {
	if err := c.Spec.check(texts); err != nil {
		return Result{}, err
	}
	name, batch := c.Name, c.Batch
	if name == "" {
		name = c.Spec.ID
	}
	if batch <= 0 {
		batch = 32
	}
	res := Result{Vectors: make([][]float32, 0, len(texts))}
	for start := 0; start < len(texts); start += batch {
		part := texts[start:min(start+batch, len(texts))]
		body := struct {
			Model      string   `json:"model"`
			Input      []string `json:"input"`
			Format     string   `json:"encoding_format"`
			Dimensions int      `json:"dimensions,omitempty"`
		}{Model: name, Input: make([]string, len(part)), Format: "float"}
		for i, t := range part {
			body.Input[i] = c.Spec.Text(role, t)
		}
		if c.SendDims {
			body.Dimensions = c.Spec.Dims
		}
		var ans struct {
			Data []struct {
				Index     *int      `json:"index"`
				Embedding []float32 `json:"embedding"`
			} `json:"data"`
			Usage struct {
				PromptTokens int `json:"prompt_tokens"`
			} `json:"usage"`
		}
		if err := post(ctx, c.Client, strings.TrimSuffix(c.BaseURL, "/")+"/embeddings", c.Authorize, body, &ans); err != nil {
			return Result{}, err
		}
		if len(ans.Data) != len(part) {
			return Result{}, fmt.Errorf("%w: %d vectors for %d texts", ErrBadAnswer, len(ans.Data), len(part))
		}
		vecs := make([][]float32, len(part))
		for i, d := range ans.Data {
			at := i
			if d.Index != nil {
				at = *d.Index
			}
			if at < 0 || at >= len(vecs) || vecs[at] != nil {
				return Result{}, fmt.Errorf("%w: the order of the vectors is unclear", ErrBadAnswer)
			}
			v, err := c.Spec.fit(d.Embedding)
			if err != nil {
				return Result{}, err
			}
			vecs[at] = v
		}
		res.Vectors = append(res.Vectors, vecs...)
		res.Tokens += ans.Usage.PromptTokens
	}
	return res, nil
}

// Google calls the embedContent route of a Gemini embedding model, which takes
// one text per request.
type Google struct {
	// URL is the model's full address without the method, such as
	// https://…/publishers/google/models/gemini-embedding-2.
	URL       string
	Spec      Model
	Authorize func(*http.Request) error
	Client    *http.Client
	// Parallel is the most requests at the same time per call, 8 when 0.
	Parallel int
}

// Model implements Embedder.
func (c *Google) Model() Model { return c.Spec }

// Embed implements Embedder. The first failure stops the rest.
func (c *Google) Embed(ctx context.Context, role Role, texts []string) (Result, error) {
	if err := c.Spec.check(texts); err != nil {
		return Result{}, err
	}
	parallel := c.Parallel
	if parallel <= 0 {
		parallel = 8
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	res := Result{Vectors: make([][]float32, len(texts))}
	var wg sync.WaitGroup
	var mu sync.Mutex
	slots := make(chan struct{}, parallel)
	for i, t := range texts {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-slots }()
			v, tokens, err := c.one(ctx, c.Spec.Text(role, t))
			if err != nil {
				cancel(err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			res.Vectors[i], res.Tokens = v, res.Tokens+tokens
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return Result{}, context.Cause(ctx)
	}
	return res, nil
}

func (c *Google) one(ctx context.Context, text string) ([]float32, int, error) {
	type part struct {
		Text string `json:"text"`
	}
	var body struct {
		Content struct {
			Parts []part `json:"parts"`
		} `json:"content"`
		Dims int `json:"outputDimensionality"`
	}
	body.Content.Parts, body.Dims = []part{{text}}, c.Spec.Dims
	var ans struct {
		Embedding struct {
			Values []float32 `json:"values"`
		} `json:"embedding"`
		Usage struct {
			PromptTokenCount int `json:"promptTokenCount"`
		} `json:"usageMetadata"`
	}
	if err := post(ctx, c.Client, c.URL+":embedContent", c.Authorize, body, &ans); err != nil {
		return nil, 0, err
	}
	v, err := c.Spec.fit(ans.Embedding.Values)
	return v, ans.Usage.PromptTokenCount, err
}

func post(ctx context.Context, client *http.Client, url string, authorize func(*http.Request) error, body, ans any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return errors.New("afembed: the address is not valid")
	}
	req.Header.Set("Content-Type", "application/json")
	if authorize != nil {
		if err := authorize(req); err != nil {
			return fmt.Errorf("afembed: authorize: %w", err)
		}
	}
	if client == nil {
		client = http.DefaultClient
	}
	rsp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("afembed: %w", err)
	}
	defer rsp.Body.Close()
	if rsp.StatusCode/100 != 2 {
		return &StatusError{Status: rsp.StatusCode, RetryAfter: retryAfter(rsp.Header.Get("Retry-After"))}
	}
	raw, err := io.ReadAll(io.LimitReader(rsp.Body, maxAnswer+1))
	if err != nil {
		return fmt.Errorf("afembed: %w", err)
	}
	// The decoder's error may quote the answer, so it is not passed on.
	if len(raw) > maxAnswer || json.Unmarshal(raw, ans) != nil {
		return fmt.Errorf("%w: not the expected JSON", ErrBadAnswer)
	}
	return nil
}

func retryAfter(h string) time.Duration {
	if s, err := strconv.Atoi(h); err == nil && s > 0 {
		return time.Duration(s) * time.Second
	}
	if t, err := http.ParseTime(h); err == nil {
		return max(0, time.Until(t))
	}
	return 0
}
