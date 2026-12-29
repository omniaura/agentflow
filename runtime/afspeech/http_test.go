package afspeech

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type sent struct {
	Model    string `json:"model"`
	Language string `json:"language"`
	Format   string `json:"response_format"`
	Input    struct {
		Data   []byte `json:"data"`
		Format string `json:"format"`
	} `json:"input_audio"`
	Provider struct {
		Only []string `json:"only"`
	} `json:"provider"`
}

func serve(t *testing.T, status int, reply string) (*HTTP, *sent) {
	t.Helper()
	got := &sent{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*got = sent{}
		if err := json.NewDecoder(r.Body).Decode(got); err != nil {
			t.Error(err)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return &HTTP{URL: srv.URL, Client: srv.Client(), Fields: func(r Route) map[string]any {
		return map[string]any{"provider": map[string]any{"only": []string{r.Provider}}, "model": "other", "input_audio": "other", "language": "xx"}
	}}, got
}

func TestHTTPRequest(t *testing.T) {
	h, got := serve(t, http.StatusOK, `{"text":"Hallo."}`)
	for _, language := range []string{"", "de-AT"} {
		if _, err := h.Transcribe(t.Context(), recording(), first, language); err != nil {
			t.Fatal(err)
		}
		if got.Model != "vendor/a" || string(got.Input.Data) != secretSound || got.Input.Format != "ogg" || got.Format != "verbose_json" ||
			got.Language != code(language) || len(got.Provider.Only) != 1 || got.Provider.Only[0] != "one" {
			t.Errorf("language %q: sent %+v", language, got)
		}
	}
}

func TestHTTPReply(t *testing.T) {
	for _, tc := range []struct {
		name, reply     string
		text, language  string
		usd, confidence *float64
	}{
		{"all of it", `{"text":" Hallo.","language":"German","segments":[{"avg_logprob":-0.1},{"avg_logprob":-0.7},{}],"usage":{"cost":0.25}}`, " Hallo.", "de", usd(0.25), usd(-0.7)},
		{"text and cost", `{"text":"","usage":{"cost":0}}`, "", "", usd(0), nil},
		{"text only", `{"text":"Hi","language":"en-US"}`, "Hi", "en", nil, nil},
		{"an unknown language name is not an unexpected language", `{"text":"Hi","language":"norwegian nynorsk"}`, "Hi", "", nil, nil},
	} {
		h, _ := serve(t, http.StatusOK, tc.reply)
		got, err := h.Transcribe(t.Context(), recording(), first, "")
		if err != nil || got.Text != tc.text || got.Language != tc.language || !same(got.USD, tc.usd) || !same(got.Confidence, tc.confidence) {
			t.Errorf("%s: text %q, language %q, usd %v, confidence %v, error %v", tc.name, got.Text, got.Language, got.USD, got.Confidence, err)
		}
	}
}

func same(a, b *float64) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

func TestHTTPFailuresShowNoContent(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		status      int
		usd         *float64
	}{
		{"refused", secretText, http.StatusForbidden, usd(0)},
		{"broken server", secretText, http.StatusBadGateway, nil},
		{"no JSON", secretText, http.StatusOK, nil},
		{"no text", `{"error":"` + secretText + `","usage":{"cost":0.25}}`, http.StatusOK, usd(0.25)},
		{"too long", `{"text":"` + secretText + strings.Repeat("a", maxReplyBytes) + `"}`, http.StatusOK, nil},
	} {
		h, _ := serve(t, tc.status, tc.reply)
		got, err := h.Transcribe(t.Context(), recording(), first, "")
		if err == nil || strings.Contains(err.Error(), "4711") || strings.Contains(err.Error(), secretSound) || got.Text != "" || !same(got.USD, tc.usd) {
			t.Errorf("%s: error %v, usd %v", tc.name, err, got.USD)
		}
		var status *StatusError
		if tc.status != http.StatusOK && (!errors.As(err, &status) || status.Status != tc.status) {
			t.Errorf("%s: %v has no status", tc.name, err)
		}
	}
}

// refusing is a client that doesn't let the request leave, like one that checks whom
// it may go to.
type refusing struct{ err error }

func (r refusing) RoundTrip(*http.Request) (*http.Response, error) { return nil, r.err }

func TestClientsOwnRefusalIsReachable(t *testing.T) {
	notAllowed := errors.New("not allowed")
	h := &HTTP{URL: "https://speech.invalid/audio/transcriptions", Client: &http.Client{Transport: refusing{notAllowed}}}
	_, err := New(h, Options{}).Transcribe(context.Background(), Request{Recording: recording(), Routes: []Route{first}})
	if !errors.Is(err, notAllowed) || !errors.Is(err, ErrFailed) {
		t.Errorf("error %v", err)
	}
}
