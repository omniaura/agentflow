package afspeech

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
)

// maxReplyBytes bounds what is read of an answer.
const maxReplyBytes = 8 << 20

// HTTP is a Transcriber for services that take a recording as JSON at
// /audio/transcriptions:
//
//	{"model": "…", "input_audio": {"data": "<base64>", "format": "ogg"}, "response_format": "verbose_json"}
type HTTP struct {
	// URL is the full address.
	URL string
	// Client sends the requests and adds the credentials. Nil is http.DefaultClient.
	Client *http.Client
	// Fields are added to the body for a route. This is where the route's provider is
	// named in the way the service expects. They can't replace the recording.
	Fields func(Route) map[string]any
}

// StatusError is an answer other than 200. What the service wrote is left out,
// because it may repeat the recording or its text.
type StatusError struct{ Status int }

func (e *StatusError) Error() string { return fmt.Sprintf("afspeech: status %d", e.Status) }

// transportError keeps its cause for errors.Is and errors.As. The cause may quote what
// the service sent, such as a broken header, so its words stay out of the message.
type transportError struct{ cause error }

func (e *transportError) Error() string { return "afspeech: request failed" }
func (e *transportError) Unwrap() error { return e.cause }

var errReply = errors.New("afspeech: unreadable reply")

// Transcribe implements Transcriber.
func (h *HTTP) Transcribe(ctx context.Context, rec Recording, route Route, language string) (Reply, error) {
	body := map[string]any{}
	if h.Fields != nil {
		maps.Copy(body, h.Fields(route))
	}
	body["model"] = route.Model
	body["input_audio"] = map[string]string{"data": base64.StdEncoding.EncodeToString(rec.Data), "format": rec.Format}
	body["response_format"] = "verbose_json"
	delete(body, "language")
	if language != "" {
		body["language"] = code(language)
	}
	free := 0.0
	raw, err := json.Marshal(body)
	if err != nil {
		return Reply{USD: &free}, errors.New("afspeech: fields can't be written as JSON")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.URL, bytes.NewReader(raw))
	if err != nil {
		return Reply{USD: &free}, errors.New("afspeech: unusable address")
	}
	req.Header.Set("Content-Type", "application/json")
	client := h.Client
	if client == nil {
		client = http.DefaultClient
	}
	rsp, err := client.Do(req)
	if err != nil {
		return Reply{}, &transportError{err}
	}
	defer rsp.Body.Close()
	if rsp.StatusCode != http.StatusOK {
		// A refusal costs nothing. Behind a server's error the work may have been done.
		if rsp.StatusCode < http.StatusInternalServerError {
			return Reply{USD: &free}, &StatusError{Status: rsp.StatusCode}
		}
		return Reply{}, &StatusError{Status: rsp.StatusCode}
	}
	raw, err = io.ReadAll(io.LimitReader(rsp.Body, maxReplyBytes+1))
	if err != nil {
		return Reply{}, &transportError{err}
	}
	var got struct {
		Text     *string `json:"text"`
		Language string  `json:"language"`
		Segments []struct {
			Confidence *float64 `json:"avg_logprob"`
		} `json:"segments"`
		Usage struct {
			Cost *float64 `json:"cost"`
		} `json:"usage"`
	}
	if len(raw) > maxReplyBytes || json.Unmarshal(raw, &got) != nil || got.Text == nil {
		return Reply{USD: got.Usage.Cost}, errReply
	}
	reply := Reply{Text: *got.Text, Language: isoCode(got.Language), USD: got.Usage.Cost}
	for _, s := range got.Segments {
		if s.Confidence != nil && (reply.Confidence == nil || *s.Confidence < *reply.Confidence) {
			reply.Confidence = s.Confidence
		}
	}
	return reply, nil
}

// languageNames are the names and three-letter codes some services report.
var languageNames = map[string]string{
	"arabic": "ar", "chinese": "zh", "czech": "cs", "danish": "da", "dutch": "nl", "english": "en", "finnish": "fi",
	"french": "fr", "german": "de", "greek": "el", "hebrew": "he", "hindi": "hi", "hungarian": "hu", "indonesian": "id",
	"italian": "it", "japanese": "ja", "korean": "ko", "norwegian": "no", "polish": "pl", "portuguese": "pt",
	"romanian": "ro", "russian": "ru", "spanish": "es", "swedish": "sv", "thai": "th", "turkish": "tr",
	"ukrainian": "uk", "vietnamese": "vi",
	"ara": "ar", "chi": "zh", "zho": "zh", "cze": "cs", "ces": "cs", "dan": "da", "dut": "nl", "nld": "nl", "eng": "en",
	"fin": "fi", "fre": "fr", "fra": "fr", "ger": "de", "deu": "de", "gre": "el", "ell": "el", "heb": "he", "hin": "hi",
	"hun": "hu", "ind": "id", "ita": "it", "jpn": "ja", "kor": "ko", "nor": "no", "pol": "pl", "por": "pt", "rum": "ro",
	"ron": "ro", "rus": "ru", "spa": "es", "swe": "sv", "tha": "th", "tur": "tr", "ukr": "uk", "vie": "vi",
}

// isoCode is a two-letter code as it is, a known name or three-letter code as its
// two-letter one, and empty for anything else: an unknown name must not look like an
// unexpected language.
func isoCode(language string) string {
	c := code(language)
	if iso, ok := languageNames[c]; ok {
		return iso
	}
	if len(c) == 2 {
		return c
	}
	return ""
}
