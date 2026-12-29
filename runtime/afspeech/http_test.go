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
	for _, language := range []string{"", "de"} {
		if _, err := h.Transcribe(t.Context(), Attempt{recording(), first, language}); err != nil {
			t.Fatal(err)
		}
		if got.Model != "vendor/a" || string(got.Input.Data) != secretSound || got.Input.Format != "ogg" || got.Format != "verbose_json" ||
			got.Language != language || len(got.Provider.Only) != 1 || got.Provider.Only[0] != "one" {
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
		{"a three-letter code", `{"text":"Hi","language":"eng"}`, "Hi", "en", nil, nil},
		{"signs are no language", `{"text":"Hi","language":"??"}`, "Hi", "", nil, nil},
		{"an unknown three-letter code", `{"text":"Hi","language":"xyz"}`, "Hi", "", nil, nil},
		{"an unknown language name is not an unexpected language", `{"text":"Hi","language":"norwegian nynorsk"}`, "Hi", "", nil, nil},
	} {
		h, _ := serve(t, http.StatusOK, tc.reply)
		got, err := h.Transcribe(t.Context(), Attempt{Recording: recording(), Route: first})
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
		{"time limit of the service", secretText, http.StatusRequestTimeout, nil},
		{"accepted for later", `{"text":"` + secretText + `","usage":{"cost":0.25}}`, http.StatusAccepted, nil},
		{"no content", "", http.StatusNoContent, nil},
		{"a price in a broken reply", `{"usage":{"cost":0.25},"text":{"said":"` + secretText + `"}}`, http.StatusOK, nil},
		{"no JSON", secretText, http.StatusOK, nil},
		{"no text", `{"error":"` + secretText + `","usage":{"cost":0.25}}`, http.StatusOK, usd(0.25)},
		{"too long", `{"text":"` + secretText + strings.Repeat("a", maxReplyBytes) + `"}`, http.StatusOK, nil},
	} {
		h, _ := serve(t, tc.status, tc.reply)
		got, err := h.Transcribe(t.Context(), Attempt{Recording: recording(), Route: first})
		if err == nil || strings.Contains(err.Error(), "4711") || strings.Contains(err.Error(), secretSound) || got.Text != "" || !same(got.USD, tc.usd) {
			t.Errorf("%s: error %v, usd %v", tc.name, err, got.USD)
		}
		var status *StatusError
		if tc.status != http.StatusOK && (!errors.As(err, &status) || status.Status != tc.status) {
			t.Errorf("%s: %v has no status", tc.name, err)
		}
	}
}

// A redirect would hand the recording to whoever it names.
func TestRedirectsAreNotFollowed(t *testing.T) {
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		reached := 0
		other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached++ }))
		named := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL, status)
		}))
		follow := func(*http.Request, []*http.Request) error { return nil }
		for name, client := range map[string]*http.Client{"no client": nil, "a client that follows": {CheckRedirect: follow}} {
			h := &HTTP{URL: named.URL, Client: client}
			got, err := h.Transcribe(t.Context(), Attempt{Recording: recording(), Route: first})
			var answer *StatusError
			if reached != 0 || !errors.As(err, &answer) || answer.Status != status || got.USD != nil {
				t.Errorf("%d, %s: other server reached %d times, error %v, usd %v", status, name, reached, err, got.USD)
			}
			if client != nil && client.CheckRedirect == nil {
				t.Error("the caller's client was changed")
			}
		}
		other.Close()
		named.Close()
	}
}

// brokenBody fails while it is read.
type brokenBody struct{ err error }

func (b brokenBody) Read([]byte) (int, error) { return 0, b.err }
func (b brokenBody) Close() error             { return nil }

type answering struct{ body io.ReadCloser }

func (a answering) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: a.body}, nil
}

// A broken connection may quote what the service sent.
func TestTransportErrorsShowNoContent(t *testing.T) {
	quoting := errors.New("malformed header: " + secretText)
	for name, rt := range map[string]http.RoundTripper{"request": refusing{quoting}, "body": answering{brokenBody{quoting}}} {
		h := &HTTP{URL: "https://speech.invalid/audio/transcriptions", Client: &http.Client{Transport: rt}}
		_, err := h.Transcribe(t.Context(), Attempt{Recording: recording(), Route: first})
		if !errors.Is(err, quoting) || strings.Contains(err.Error(), secretText) {
			t.Errorf("%s: %v", name, err)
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
