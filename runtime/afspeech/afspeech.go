// Package afspeech turns one finished recording into text.
//
// The caller names the routes, each a model at one provider, and their order.
// The package tries them, keeps the limits, tells speech from nothing heard and
// adds up the cost of every attempt:
//
//	client := afspeech.New(transcriber, afspeech.Options{
//		Limits:    afspeech.DefaultLimits,
//		HasSpeech: hasSpeech,
//		Invented:  afspeech.InventedThanks,
//	})
//	res, err := client.Transcribe(ctx, afspeech.Request{
//		Recording: afspeech.Recording{Data: data, Format: "ogg", Duration: length},
//		Routes:    []afspeech.Route{{Model: "vendor/large", Provider: "first"}},
//		Languages: []string{"de", "en"},
//	})
//
// A Transcriber sends one request; HTTP is one for the common JSON form of
// /audio/transcriptions.
//
// The package stores and logs nothing, and its own error messages contain neither
// the recording nor the text. A caller that needs the text again keeps it with the
// recording, for example under the recording's checksum.
package afspeech

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

// Recording is one finished recording. It is private: never log it. Its String
// and GoString show the format and the size only.
type Recording struct {
	// Data is only read, never changed or kept.
	Data []byte
	// Format is one of Formats().
	Format string
	// Duration is the length of the recording, 0 when unknown.
	Duration time.Duration
}

// String leaves the sound out.
func (r Recording) String() string {
	return fmt.Sprintf("recording (%q, %d bytes)", r.Format, len(r.Data))
}

// GoString leaves the sound out.
func (r Recording) GoString() string { return r.String() }

// Formats are the recordings Transcribe takes. The list is the caller's own copy.
func Formats() []string { return slices.Clone(formats) }

var formats = []string{"ogg", "wav", "mp3", "m4a", "flac", "aac", "webm"}

// Route is one model at one provider. Naming one provider for each attempt tells who
// answered also where a reply doesn't say it.
type Route struct {
	Model    string
	Provider string
}

// Request is one recording and where it may go.
type Request struct {
	Recording Recording
	// Routes are tried in this order. Without any the request is refused.
	Routes []Route
	// Languages are the ISO 639-1 codes the speaker is expected to use, likeliest
	// first. A region such as in "pt-BR" is left out, and what isn't a language code is
	// skipped. With none, whatever language a provider reports is accepted.
	Languages []string
}

// Outcome says whether there is text.
type Outcome string

const (
	// Heard means Result.Text has what was said.
	Heard Outcome = "heard"
	// NothingHeard means there was no speech. Result.Text is empty. Tell the person,
	// so that they can try again or type.
	NothingHeard Outcome = "nothing_heard"
)

// Result is what became of a recording. Its text is private: never log it.
type Result struct {
	Outcome Outcome
	Text    string
	// Language is an ISO 639-1 code, or empty when the provider doesn't say it.
	Language string
	// Route is who answered. It is empty when nobody was asked.
	Route Route
	// Cost is all attempts together, also failed ones and a second one for the language.
	Cost Cost
	// Attempts is how many requests were made.
	Attempts int
}

// String leaves the text out.
func (r Result) String() string {
	return fmt.Sprintf("result (%s, %d characters, %d attempts)", r.Outcome, len([]rune(r.Text)), r.Attempts)
}

// GoString leaves the text out.
func (r Result) GoString() string { return r.String() }

// Cost is in US dollars.
type Cost struct {
	USD float64
	// Complete is false when an attempt may have cost something that nobody
	// reported, for example after a time limit.
	Complete bool
}

// Reply is what a provider answered. It is private: never log it.
type Reply struct {
	Text string
	// Language is an ISO 639-1 code, or empty when the provider doesn't say it.
	Language string
	// Confidence is the lowest average log probability of any part of the text, nil
	// when unknown.
	Confidence *float64
	// USD is what the request cost, nil when unknown.
	USD *float64
}

// String leaves the text out.
func (r Reply) String() string { return fmt.Sprintf("reply (%d characters)", len([]rune(r.Text))) }

// GoString leaves the text out.
func (r Reply) GoString() string { return r.String() }

// Attempt is one request to one route.
type Attempt struct {
	Recording Recording
	Route     Route
	// Language is an ISO 639-1 code when the text is to be written in that language,
	// and empty otherwise.
	Language string
}

// Transcriber makes one attempt, with one request.
//
// Its errors reach the caller of Transcribe through errors.Is and errors.As. Their
// messages must not contain the recording, the text or what a provider answered. An
// attempt that failed may still have cost something: return the Reply with USD set,
// to 0 when it certainly cost nothing.
type Transcriber interface {
	Transcribe(ctx context.Context, a Attempt) (Reply, error)
}

// Limits bound a recording and the time it may take.
type Limits struct {
	// MaxBytes is the largest recording, 0 for no limit.
	MaxBytes int
	// One attempt may take Attempt, and PerMinute more for each minute of sound.
	// An Attempt of 0 is DefaultLimits.Attempt; there is no attempt without a limit.
	Attempt   time.Duration
	PerMinute time.Duration
	// AttemptUnknown is for one attempt when the length is unknown. 0 is
	// DefaultLimits.AttemptUnknown.
	AttemptUnknown time.Duration
	// All attempts together, and Options.HasSpeech, may take one full attempt and
	// Extra. An earlier deadline of the caller's context always wins.
	Extra time.Duration
}

// DefaultLimits suit a voice message.
var DefaultLimits = Limits{
	MaxBytes:       25 << 20,
	Attempt:        20 * time.Second,
	PerMinute:      10 * time.Second,
	AttemptUnknown: time.Minute,
	Extra:          25 * time.Second,
}

func (l Limits) attempt(length time.Duration) time.Duration {
	if length <= 0 {
		return l.AttemptUnknown
	}
	return l.Attempt + time.Duration(length.Minutes()*float64(l.PerMinute))
}

// Options configure a Client.
type Options struct {
	// Limits are DefaultLimits when zero.
	Limits Limits
	// HasSpeech looks at the sound before anything is sent. Without speech the result
	// is NothingHeard and nobody is asked. When it fails, nothing is sent either:
	// a broken check must not switch the protection off. Nil skips it.
	HasSpeech func(ctx context.Context, rec Recording) (bool, error)
	// Invented reports whether a reply is text that models make up for silence. Nil
	// accepts every reply that has a letter or a digit.
	Invented func(Reply) bool
	// Retry reports whether the next route may be tried after err. Nil tries it after
	// every error. It isn't asked once the caller's context is done.
	Retry func(err error) bool
}

var (
	// ErrNoRoutes means the request names no route, or one without a model or provider.
	ErrNoRoutes = errors.New("afspeech: no usable route named")
	// ErrFormat means the recording's format isn't one of Formats().
	ErrFormat = errors.New("afspeech: recording format not supported")
	// ErrTooLarge means the recording is empty or larger than Limits.MaxBytes.
	ErrTooLarge = errors.New("afspeech: recording is empty or too large")
	// ErrSpeechCheck means Options.HasSpeech failed and nothing was sent.
	ErrSpeechCheck = errors.New("afspeech: could not check the recording for speech")
	// ErrFailed means no route answered.
	ErrFailed = errors.New("afspeech: no route answered")
	// ErrTimeout means a limit of Limits was reached. It comes with ErrFailed or
	// ErrSpeechCheck.
	ErrTimeout = errors.New("afspeech: time limit reached")
)

// failure keeps causes for errors.Is and errors.As. What they say stays out of the
// message, because nobody can vouch for what is in it.
type failure struct {
	kind   error
	causes []error
}

func (f *failure) Error() string {
	if slices.Contains(f.causes, ErrTimeout) {
		return f.kind.Error() + ": time limit reached"
	}
	return f.kind.Error()
}

func (f *failure) Unwrap() []error { return append([]error{f.kind}, f.causes...) }

// Client turns recordings into text. It is safe for concurrent use when its
// Transcriber and Options are.
type Client struct {
	transcriber Transcriber
	options     Options
}

// New returns a Client that sends its requests with t.
func New(t Transcriber, o Options) *Client {
	if o.Limits == (Limits{}) {
		o.Limits = DefaultLimits
	}
	if o.Limits.Attempt <= 0 {
		o.Limits.Attempt = DefaultLimits.Attempt
	}
	if o.Limits.AttemptUnknown <= 0 {
		o.Limits.AttemptUnknown = DefaultLimits.AttemptUnknown
	}
	return &Client{transcriber: t, options: o}
}

// Transcribe turns a recording into text. The Result is also meaningful with an
// error: it says what the failed attempts cost.
//
// The first request names no language, because models make up whole sentences for
// silence when they are told one. When the provider reports a language that isn't
// expected, the same route is asked once more for the likeliest one. If that fails,
// or there is no time left for it, the first text stays.
//
// When ctx ends, its error is returned as it is.
func (c *Client) Transcribe(ctx context.Context, req Request) (Result, error) {
	res := Result{Cost: Cost{Complete: true}}
	if len(req.Routes) == 0 || slices.ContainsFunc(req.Routes, func(r Route) bool {
		return strings.TrimSpace(r.Model) == "" || strings.TrimSpace(r.Provider) == ""
	}) {
		return res, ErrNoRoutes
	}
	if !slices.Contains(formats, req.Recording.Format) {
		return res, ErrFormat
	}
	limits := c.options.Limits
	if n := len(req.Recording.Data); n == 0 || limits.MaxBytes > 0 && n > limits.MaxBytes {
		return res, ErrTooLarge
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	attempt := limits.attempt(req.Recording.Duration)
	all, cancel := context.WithTimeout(ctx, attempt+limits.Extra)
	defer cancel()

	if c.options.HasSpeech != nil {
		speech, err := c.options.HasSpeech(all, req.Recording)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return res, ctxErr
		}
		if err != nil || all.Err() != nil {
			// An answer after the time limit may be one that the limit cut short.
			return res, &failure{kind: ErrSpeechCheck, causes: withTimeout(all, err)}
		}
		if !speech {
			res.Outcome = NothingHeard
			return res, nil
		}
	}

	languages := codes(req.Languages)
	var causes []error
	for _, route := range req.Routes {
		reply, err := c.ask(all, attempt, Attempt{Recording: req.Recording, Route: route}, &res)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return res, ctxErr
		}
		if err != nil {
			causes = append(causes, err...)
			if all.Err() != nil || c.options.Retry != nil && !c.options.Retry(errors.Join(err...)) {
				break
			}
			continue
		}
		res.Route = route
		if c.nothing(reply) {
			res.Outcome = NothingHeard
			return res, nil
		}
		if unexpected(reply.Language, languages) && all.Err() == nil {
			again, err := c.ask(all, attempt, Attempt{Recording: req.Recording, Route: route, Language: languages[0]}, &res)
			if ctxErr := ctx.Err(); ctxErr != nil {
				res.Route = Route{}
				return res, ctxErr
			}
			if err == nil && !c.nothing(again) {
				reply = again
				if reply.Language == "" {
					reply.Language = languages[0]
				}
			}
		}
		res.Outcome, res.Text, res.Language = Heard, strings.TrimSpace(reply.Text), code(reply.Language)
		return res, nil
	}
	return res, &failure{kind: ErrFailed, causes: causes}
}

// ask makes one attempt and adds its cost.
func (c *Client) ask(ctx context.Context, limit time.Duration, a Attempt, res *Result) (Reply, []error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	res.Attempts++
	reply, err := c.transcriber.Transcribe(ctx, a)
	if usd := reply.USD; usd != nil && *usd >= 0 && !math.IsInf(*usd, 0) { // NaN isn't >= 0
		res.Cost.USD += *usd
	} else {
		res.Cost.Complete = false
	}
	if err != nil {
		return Reply{}, withTimeout(ctx, err)
	}
	return reply, nil
}

// withTimeout is err, if there is one, and ErrTimeout when ctx ran into a limit.
func withTimeout(ctx context.Context, err error) (causes []error) {
	if err != nil {
		causes = append(causes, err)
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		causes = append(causes, ErrTimeout)
	}
	return causes
}

func (c *Client) nothing(r Reply) bool {
	return words(r.Text) == "" || c.options.Invented != nil && c.options.Invented(r)
}

func unexpected(reported string, expected []string) bool {
	return reported != "" && len(expected) > 0 && !slices.Contains(expected, code(reported))
}

// codes are the usable ones of languages, without regions.
func codes(languages []string) (usable []string) {
	for _, l := range languages {
		if c := code(l); twoLetters(c) {
			usable = append(usable, c)
		}
	}
	return usable
}

func twoLetters(s string) bool {
	return len(s) == 2 && s[0] >= 'a' && s[0] <= 'z' && s[1] >= 'a' && s[1] <= 'z'
}

// code is the language of a tag such as "pt-BR".
func code(tag string) string {
	tag, _, _ = strings.Cut(strings.ToLower(strings.TrimSpace(tag)), "-")
	tag, _, _ = strings.Cut(tag, "_")
	return tag
}
