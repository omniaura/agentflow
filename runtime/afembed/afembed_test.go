package afembed

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func yes(t *testing.T, ok bool, got any) {
	t.Helper()
	if !ok {
		t.Errorf("unexpected: %v", got)
	}
}

func noError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func equal(t *testing.T, want, got any) {
	t.Helper()
	if !reflect.DeepEqual(want, got) {
		t.Errorf("want %v, got %v", want, got)
	}
}

func near(t *testing.T, want, got []float32) {
	t.Helper()
	for i := range want {
		if len(want) != len(got) || math.Abs(float64(want[i]-got[i])) > 1e-6 {
			t.Fatalf("want %v, got %v", want, got)
		}
	}
}

func serve(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s.URL
}

func TestSpaceKeepsModelsAndLengthsApart(t *testing.T) {
	equal(t, "embeddinggemma-2/768", EmbeddingGemma2(768).Space())
	yes(t, EmbeddingGemma2(768).Space() != EmbeddingGemma2(512).Space(), "the lengths share a space")
	yes(t, EmbeddingGemma2(768).Space() != GeminiEmbedding2(768).Space(), "the models share a space")
}

func TestOpenAI(t *testing.T) {
	var inputs [][]string
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		equal(t, "/v1/embeddings", r.URL.Path)
		equal(t, "Bearer k", r.Header.Get("Authorization"))
		var b struct {
			Model string
			Input []string
			Dims  int `json:"dimensions"`
		}
		noError(t, json.NewDecoder(r.Body).Decode(&b))
		equal(t, "served-name", b.Model)
		equal(t, 2, b.Dims)
		inputs = append(inputs, b.Input)
		if len(b.Input) == 2 { // out of order, longer than wanted, not normalized
			_, _ = io.WriteString(w, `{"data":[{"index":1,"embedding":[0,5,9]},{"index":0,"embedding":[3,4,9]}],"usage":{"prompt_tokens":7}}`)
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"embedding":[2,0,0]}],"usage":{"prompt_tokens":3}}`)
	})
	c := &OpenAI{BaseURL: url + "/v1/", Name: "served-name", Spec: EmbeddingGemma2(2), Batch: 2, SendDims: true, Authorize: func(r *http.Request) error { r.Header.Set("Authorization", "Bearer k"); return nil }}
	res, err := c.Embed(context.Background(), Document, []string{"a", "b", "c"})
	noError(t, err)
	equal(t, [][]string{{"title: none | text: a", "title: none | text: b"}, {"title: none | text: c"}}, inputs)
	equal(t, 10, res.Tokens)
	near(t, []float32{.6, .8}, res.Vectors[0])
	near(t, []float32{0, 1}, res.Vectors[1])
	near(t, []float32{1, 0}, res.Vectors[2])
	inputs = nil
	_, err = c.Embed(context.Background(), Query, []string{"a"})
	noError(t, err)
	equal(t, [][]string{{"task: search result | query: a"}}, inputs)
}

func TestUnusableAnswersAreRefused(t *testing.T) {
	for name, answer := range map[string]string{
		"too few":        `{"data":[{"index":0,"embedding":[1,0]}]}`,
		"same index":     `{"data":[{"index":0,"embedding":[1,0]},{"index":0,"embedding":[1,0]}]}`,
		"unknown index":  `{"data":[{"index":0,"embedding":[1,0]},{"index":2,"embedding":[1,0]}]}`,
		"negative index": `{"data":[{"index":0,"embedding":[1,0]},{"index":-1,"embedding":[1,0]}]}`,
		"too short":      `{"data":[{"index":0,"embedding":[1,0]},{"index":1,"embedding":[1]}]}`,
		"zero":           `{"data":[{"index":0,"embedding":[1,0]},{"index":1,"embedding":[0,0]}]}`,
		"null":           `{"data":[{"index":0,"embedding":[1,0]},{"index":1,"embedding":null}]}`,
		"no JSON":        `my secret text`,
	} {
		t.Run(name, func(t *testing.T) {
			url := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, answer) })
			res, err := (&OpenAI{BaseURL: url, Spec: Model{ID: "m", Dims: 2}}).Embed(context.Background(), Document, []string{"a", "b"})
			yes(t, errors.Is(err, ErrBadAnswer), err)
			yes(t, !strings.Contains(err.Error(), "secret"), err)
			yes(t, res.Vectors == nil, res)
		})
	}
	for _, x := range []float64{math.NaN(), math.Inf(1)} {
		_, err := Model{ID: "m", Dims: 1}.fit([]float32{float32(x)})
		yes(t, errors.Is(err, ErrBadAnswer), err)
	}
}

func TestNothingIsSentForAnEmptyText(t *testing.T) {
	url := serve(t, func(http.ResponseWriter, *http.Request) { t.Error("a request was sent") })
	for _, e := range []Embedder{&OpenAI{BaseURL: url, Spec: Model{ID: "m", Dims: 2}}, &Google{URL: url + "/m", Spec: Model{ID: "m", Dims: 2}}} {
		_, err := e.Embed(context.Background(), Query, []string{"a", " \n"})
		yes(t, errors.Is(err, ErrEmptyText), err)
	}
	_, err := (&OpenAI{BaseURL: url}).Embed(context.Background(), Query, []string{"a"})
	yes(t, err != nil, "no error")
}

func TestErrorsDoNotRepeatTheText(t *testing.T) {
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "3")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.Copy(w, r.Body)
	})
	for _, e := range []Embedder{&OpenAI{BaseURL: url, Spec: Model{ID: "m", Dims: 2}}, &Google{URL: url + "/m", Spec: Model{ID: "m", Dims: 2}}} {
		_, err := e.Embed(context.Background(), Query, []string{"secret"})
		var s *StatusError
		yes(t, errors.As(err, &s), err)
		equal(t, 3*time.Second, s.RetryAfter)
		yes(t, s.Temporary(), "not true")
		yes(t, !strings.Contains(err.Error(), "secret"), err)
	}
	yes(t, !(&StatusError{Status: 400}).Temporary(), "not false")
}

func TestGoogle(t *testing.T) {
	var now, most atomic.Int32
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		n := now.Add(1)
		defer now.Add(-1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		time.Sleep(5 * time.Millisecond)
		yes(t, strings.HasSuffix(r.URL.Path, "/gemini-embedding-2:embedContent"), "not true")
		var b struct {
			Content struct{ Parts []struct{ Text string } }
			Dims    int `json:"outputDimensionality"`
		}
		noError(t, json.NewDecoder(r.Body).Decode(&b))
		equal(t, 2, b.Dims)
		v := `[1,0]`
		if strings.HasSuffix(b.Content.Parts[0].Text, "query: b") {
			v = `[0,1]`
		}
		_, _ = io.WriteString(w, `{"embedding":{"values":`+v+`},"usageMetadata":{"promptTokenCount":2}}`)
	})
	c := &Google{URL: url + "/gemini-embedding-2", Spec: GeminiEmbedding2(2), Parallel: 2}
	res, err := c.Embed(context.Background(), Query, []string{"a", "b", "a", "b", "a"})
	noError(t, err)
	equal(t, [][]float32{{1, 0}, {0, 1}, {1, 0}, {0, 1}, {1, 0}}, res.Vectors)
	equal(t, 10, res.Tokens)
	yes(t, most.Load() <= 2, most.Load())
}

func TestGoogleStopsAtTheFirstFailure(t *testing.T) {
	var calls atomic.Int32
	url := serve(t, func(w http.ResponseWriter, _ *http.Request) { calls.Add(1); w.WriteHeader(http.StatusForbidden) })
	texts := make([]string, 200)
	for i := range texts {
		texts[i] = "x"
	}
	_, err := (&Google{URL: url + "/m", Spec: Model{ID: "m", Dims: 2}, Parallel: 2}).Embed(context.Background(), Document, texts)
	var s *StatusError
	yes(t, errors.As(err, &s), err)
	yes(t, !s.Temporary(), "not false")
	yes(t, calls.Load() < 100, calls.Load())
}

func TestCancelledCall(t *testing.T) {
	url := serve(t, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // the server notices a closed connection only after the body
		<-r.Context().Done()
	})
	for _, e := range []Embedder{&OpenAI{BaseURL: url, Spec: Model{ID: "m", Dims: 2}}, &Google{URL: url + "/m", Spec: Model{ID: "m", Dims: 2}}} {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		_, err := e.Embed(ctx, Query, []string{"a"})
		cancel()
		yes(t, errors.Is(err, context.DeadlineExceeded), err)
	}
}
