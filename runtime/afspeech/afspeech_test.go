package afspeech

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const (
	secretSound = "SOUND-OF-A-PERSON"
	secretText  = "my door code is 4711"
)

var (
	first  = Route{Model: "vendor/a", Provider: "one"}
	second = Route{Model: "vendor/b", Provider: "two"}
)

type call struct {
	route    Route
	language string
}

// answer is what the fake says to one request.
type answer struct {
	reply Reply
	err   error
	takes time.Duration
}

type fake struct {
	answers []answer
	calls   []call
}

func (f *fake) Transcribe(ctx context.Context, attempt Attempt) (Reply, error) {
	f.calls = append(f.calls, call{attempt.Route, attempt.Language})
	a := f.answers[len(f.calls)-1]
	if a.takes > 0 {
		select {
		case <-ctx.Done():
			return Reply{}, ctx.Err()
		case <-time.After(a.takes):
		}
	}
	return a.reply, a.err
}

func usd(v float64) *float64 { return &v }

func recording() Recording {
	return Recording{Data: []byte(secretSound), Format: "ogg", Duration: 5 * time.Second}
}

func TestTranscribe(t *testing.T) {
	broken := errors.New("broken")
	for _, tc := range []struct {
		name      string
		answers   []answer
		languages []string
		options   Options
		want      Result
		calls     []call
	}{
		{
			name:    "first route",
			answers: []answer{{reply: Reply{Text: " Hello. ", Language: "en", USD: usd(0.25)}}},
			want:    Result{Outcome: Heard, Text: "Hello.", Language: "en", Route: first, Cost: Cost{0.25, true}, Attempts: 1},
			calls:   []call{{first, ""}},
		},
		{
			name:    "second route, both paid",
			answers: []answer{{reply: Reply{USD: usd(0.5)}, err: broken}, {reply: Reply{Text: "Hello.", USD: usd(0.25)}}},
			want:    Result{Outcome: Heard, Text: "Hello.", Route: second, Cost: Cost{0.75, true}, Attempts: 2},
			calls:   []call{{first, ""}, {second, ""}},
		},
		{
			name:    "a failed attempt without a price",
			answers: []answer{{err: broken}, {reply: Reply{Text: "Hello.", USD: usd(0.25)}}},
			want:    Result{Outcome: Heard, Text: "Hello.", Route: second, Cost: Cost{0.25, false}, Attempts: 2},
			calls:   []call{{first, ""}, {second, ""}},
		},
		{
			name:    "nothing heard is an answer, nobody else is asked",
			answers: []answer{{reply: Reply{Text: " ♪ . ", USD: usd(0.25)}}},
			want:    Result{Outcome: NothingHeard, Route: first, Cost: Cost{0.25, true}, Attempts: 1},
			calls:   []call{{first, ""}},
		},
		{
			name:    "invented text is never passed on",
			answers: []answer{{reply: Reply{Text: "Thank you.", Confidence: usd(-0.4), Language: "en", USD: usd(0.25)}}},
			options: Options{Invented: InventedThanks},
			want:    Result{Outcome: NothingHeard, Route: first, Cost: Cost{0.25, true}, Attempts: 1},
			calls:   []call{{first, ""}},
		},
		{
			name:      "an expected language, written with a region",
			answers:   []answer{{reply: Reply{Text: "Olá.", Language: "pt", USD: usd(0.25)}}},
			languages: []string{"pt-BR"},
			want:      Result{Outcome: Heard, Text: "Olá.", Language: "pt", Route: first, Cost: Cost{0.25, true}, Attempts: 1},
			calls:     []call{{first, ""}},
		},
		{
			name:      "a translation: the same route once more in the likeliest language",
			answers:   []answer{{reply: Reply{Text: "Good morning.", Language: "en", USD: usd(0.25)}}, {reply: Reply{Text: "Guten Morgen.", Language: "de", USD: usd(0.5)}}},
			languages: []string{"de", "fr"},
			want:      Result{Outcome: Heard, Text: "Guten Morgen.", Language: "de", Route: first, Cost: Cost{0.75, true}, Attempts: 2},
			calls:     []call{{first, ""}, {first, "de"}},
		},
		{
			name:      "the second request for the language fails: the first text stays",
			answers:   []answer{{reply: Reply{Text: "Good morning.", Language: "en", USD: usd(0.25)}}, {err: broken}},
			languages: []string{"de"},
			want:      Result{Outcome: Heard, Text: "Good morning.", Language: "en", Route: first, Cost: Cost{0.25, false}, Attempts: 2},
			calls:     []call{{first, ""}, {first, "de"}},
		},
		{
			name:      "the likeliest language isn't usable: the next one that is",
			answers:   []answer{{reply: Reply{Text: "Good morning.", Language: "en", USD: usd(0.25)}}, {reply: Reply{Text: "Bom dia.", USD: usd(0.25)}}},
			languages: []string{"", " ", "german", "d1", "PT_br"},
			want:      Result{Outcome: Heard, Text: "Bom dia.", Language: "pt", Route: first, Cost: Cost{0.5, true}, Attempts: 2},
			calls:     []call{{first, ""}, {first, "pt"}},
		},
		{
			name:      "no usable language: any is accepted",
			answers:   []answer{{reply: Reply{Text: "Good morning.", Language: "en", USD: usd(0.25)}}},
			languages: []string{"", "german"},
			want:      Result{Outcome: Heard, Text: "Good morning.", Language: "en", Route: first, Cost: Cost{0.25, true}, Attempts: 1},
			calls:     []call{{first, ""}},
		},
		{
			name:      "no language reported",
			answers:   []answer{{reply: Reply{Text: "Guten Morgen.", USD: usd(0.25)}}},
			languages: []string{"de"},
			want:      Result{Outcome: Heard, Text: "Guten Morgen.", Route: first, Cost: Cost{0.25, true}, Attempts: 1},
			calls:     []call{{first, ""}},
		},
		{
			name:    "no speech in the sound: nothing is sent",
			options: Options{HasSpeech: func(context.Context, Recording) (bool, error) { return false, nil }},
			want:    Result{Outcome: NothingHeard, Cost: Cost{0, true}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fake{answers: tc.answers}
			got, err := New(f, tc.options).Transcribe(t.Context(), Request{Recording: recording(), Routes: []Route{first, second}, Languages: tc.languages})
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("result\n %#v, text %q, %+v\nwant\n %#v, text %q, %+v", got, got.Text, got.Cost, tc.want, tc.want.Text, tc.want.Cost)
			}
			if !slices.Equal(f.calls, tc.calls) {
				t.Errorf("calls %v, want %v", f.calls, tc.calls)
			}
		})
	}
}

func TestRefusedBeforeAnythingIsSent(t *testing.T) {
	big := recording()
	big.Data = make([]byte, 11)
	odd := recording()
	odd.Format = "exe"
	small := Limits{MaxBytes: 10, Attempt: time.Second, Extra: time.Second}
	broken := errors.New("broken check")
	checked := func(ok bool, err error) Options {
		return Options{HasSpeech: func(context.Context, Recording) (bool, error) { return ok, err }}
	}
	for _, tc := range []struct {
		name    string
		req     Request
		options Options
		want    []error
	}{
		{"no routes", Request{Recording: recording()}, Options{}, []error{ErrNoRoutes}},
		{"a route without a provider", Request{Recording: recording(), Routes: []Route{first, {Model: "vendor/a"}}}, Options{}, []error{ErrNoRoutes}},
		{"unknown format", Request{Recording: odd, Routes: []Route{first}}, Options{}, []error{ErrFormat}},
		{"too large", Request{Recording: big, Routes: []Route{first}}, Options{Limits: small}, []error{ErrTooLarge}},
		{"empty", Request{Recording: Recording{Format: "ogg"}, Routes: []Route{first}}, Options{}, []error{ErrTooLarge}},
		{"the speech check fails", Request{Recording: recording(), Routes: []Route{first}}, checked(false, broken), []error{ErrSpeechCheck, broken}},
		{"the speech check fails and says yes", Request{Recording: recording(), Routes: []Route{first}}, checked(true, broken), []error{ErrSpeechCheck, broken}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fake{}
			res, err := New(f, tc.options).Transcribe(t.Context(), tc.req)
			for _, want := range tc.want {
				if !errors.Is(err, want) {
					t.Errorf("error %v, want %v", err, want)
				}
			}
			if len(f.calls) != 0 || res != (Result{Cost: Cost{0, true}}) {
				t.Errorf("%d calls, result %#v", len(f.calls), res)
			}
		})
	}
}

func TestEveryKnownFormatIsTaken(t *testing.T) {
	for _, format := range []string{"ogg", "wav", "mp3", "m4a", "flac", "aac", "webm"} {
		rec := recording()
		rec.Format = format
		f := &fake{answers: []answer{{reply: Reply{Text: "Hello.", USD: usd(0)}}}}
		if _, err := New(f, Options{}).Transcribe(t.Context(), Request{Recording: rec, Routes: []Route{first}}); err != nil {
			t.Errorf("%s: %v", format, err)
		}
	}
}

type creditError struct{ said string }

func (e *creditError) Error() string { return e.said }

// What a caller's own Transcriber returned stays reachable. Nothing it says gets into
// the message.
func TestFailureReachesTheCallersErrorsWithoutTheirWords(t *testing.T) {
	notAllowed := errors.New("no permitted company for: " + secretText)
	f := &fake{answers: []answer{
		{reply: Reply{Text: secretText, USD: usd(0.25)}, err: fmt.Errorf("wrapped: %w", &creditError{said: "no credits; got " + secretSound + " " + secretText})},
		{reply: Reply{USD: usd(0)}, err: notAllowed},
	}}
	res, err := New(f, Options{}).Transcribe(t.Context(), Request{Recording: recording(), Routes: []Route{first, second}})
	var credit *creditError
	if !errors.Is(err, ErrFailed) || !errors.Is(err, notAllowed) || !errors.As(err, &credit) {
		t.Fatalf("lost a cause: %v", err)
	}
	if err.Error() != ErrFailed.Error() || errors.Is(err, ErrTimeout) {
		t.Errorf("message %q", err)
	}
	if res.Text != "" || res.Outcome != "" || res.Route != (Route{}) || res.Cost != (Cost{0.25, true}) || res.Attempts != 2 {
		t.Errorf("result %#v %+v", res, res.Cost)
	}
}

func TestRetryDecidesAboutTheNextRoute(t *testing.T) {
	credit := &creditError{said: "no credits"}
	f := &fake{answers: []answer{{err: credit}}}
	o := Options{Retry: func(err error) bool { return !errors.Is(err, credit) }}
	if _, err := New(f, o).Transcribe(t.Context(), Request{Recording: recording(), Routes: []Route{first, second}}); !errors.Is(err, credit) || len(f.calls) != 1 {
		t.Errorf("%d calls, %v", len(f.calls), err)
	}
}

// Printing one of the private values by mistake shows no content.
func TestPrintingShowsNoContent(t *testing.T) {
	speechCheck := &failure{kind: ErrSpeechCheck, causes: []error{errors.New(secretText)}}
	for _, v := range []any{
		recording(), Reply{Text: secretText}, Result{Outcome: Heard, Text: secretText}, speechCheck, &StatusError{Status: 500},
	} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
			if _, isError := v.(error); isError && verb == "%#v" {
				continue // Go syntax of an error shows its fields; errors are printed with the others
			}
			if got := fmt.Sprintf(verb, v); strings.Contains(got, secretText) || strings.Contains(got, secretSound) || strings.Contains(got, "83 79 85") {
				t.Errorf("%s of %T shows content: %s", verb, v, got)
			}
		}
	}
}

func TestTimeLimits(t *testing.T) {
	limits := Limits{Attempt: 20 * time.Second, PerMinute: 10 * time.Second, AttemptUnknown: time.Minute, Extra: 25 * time.Second}
	slow := answer{takes: time.Hour}
	quick := answer{takes: time.Second, reply: Reply{Text: "Hello.", USD: usd(0.25)}}
	english := answer{takes: 15 * time.Second, reply: Reply{Text: "Good morning.", Language: "en", USD: usd(0.25)}}
	for _, tc := range []struct {
		name     string
		length   time.Duration
		answers  []answer
		deadline time.Duration // the caller's own
		took     time.Duration
		want     error // nil: a text
		check    time.Duration
	}{
		{name: "one attempt depends on the length", length: 3 * time.Minute, answers: []answer{slow, quick}, took: 51 * time.Second},
		{name: "unknown length", answers: []answer{slow, quick}, took: 61 * time.Second},
		{name: "all attempts together", length: time.Minute, answers: []answer{slow, slow}, took: 55 * time.Second, want: ErrTimeout},
		{name: "the second request for the language counts too", length: time.Nanosecond, answers: []answer{slow, english, slow}, took: 45 * time.Second},
		{name: "the speech check counts too", length: time.Minute, check: time.Hour, took: 55 * time.Second, want: ErrSpeechCheck},
		{name: "the caller's earlier deadline cuts one attempt", length: 3 * time.Minute, answers: []answer{slow}, deadline: 8 * time.Second, took: 8 * time.Second, want: context.DeadlineExceeded},
		{name: "the caller's earlier deadline cuts all attempts", length: time.Minute, answers: []answer{slow, slow}, deadline: 40 * time.Second, took: 40 * time.Second, want: context.DeadlineExceeded},
		{name: "a later deadline changes nothing", length: time.Minute, answers: []answer{slow, slow}, deadline: time.Hour, took: 55 * time.Second, want: ErrTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				if tc.deadline > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.deadline)
					defer cancel()
				}
				o := Options{Limits: limits}
				if tc.check > 0 {
					o.HasSpeech = func(ctx context.Context, _ Recording) (bool, error) {
						<-ctx.Done()
						return true, ctx.Err()
					}
				}
				rec := recording()
				rec.Duration = tc.length
				start := time.Now()
				f := &fake{answers: tc.answers}
				res, err := New(f, o).Transcribe(ctx, Request{Recording: rec, Routes: []Route{first, second}, Languages: []string{"de"}})
				if took := time.Since(start); took != tc.took {
					t.Errorf("took %v, want %v", took, tc.took)
				}
				if tc.want == nil && (err != nil || res.Outcome != Heard) || tc.want != nil && !errors.Is(err, tc.want) {
					t.Errorf("%#v, error %v, want %v", res, err, tc.want)
				}
				if tc.deadline > 0 && tc.deadline < time.Hour && errors.Is(err, ErrFailed) {
					t.Errorf("the caller's own deadline is reported as %v", err)
				}
				if len(f.calls) > 0 && res.Cost.Complete {
					t.Error("the cost of a cut attempt is unknown, but reported as complete")
				}
			})
		})
	}
}

// Setting one limit must not leave an attempt without any time.
func TestLimitsLeftOutHaveTime(t *testing.T) {
	for _, tc := range []struct{ length, took time.Duration }{
		{5 * time.Second, DefaultLimits.Attempt},
		{0, DefaultLimits.AttemptUnknown},
	} {
		synctest.Test(t, func(t *testing.T) {
			rec := recording()
			rec.Duration = tc.length
			start := time.Now()
			f := &fake{answers: []answer{{takes: time.Hour}}}
			_, err := New(f, Options{Limits: Limits{MaxBytes: 100}}).Transcribe(t.Context(), Request{Recording: rec, Routes: []Route{first}})
			if took := time.Since(start); took != tc.took || !errors.Is(err, ErrTimeout) {
				t.Errorf("length %v: %v after %v, want %v", tc.length, err, took, tc.took)
			}
		})
	}
}

// A speech check that ignores its deadline and then says "no speech" was cut short.
func TestLateSpeechCheckIsNoAnswer(t *testing.T) {
	for _, speech := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			f := &fake{}
			o := Options{HasSpeech: func(context.Context, Recording) (bool, error) {
				time.Sleep(time.Hour)
				return speech, nil
			}}
			res, err := New(f, o).Transcribe(t.Context(), Request{Recording: recording(), Routes: []Route{first}})
			if !errors.Is(err, ErrSpeechCheck) || !errors.Is(err, ErrTimeout) || res.Outcome != "" || len(f.calls) != 0 {
				t.Errorf("says %v: %v, %#v, %d calls", speech, err, res, len(f.calls))
			}
		})
	}
}

// ignoring answers late and doesn't look at its context.
type ignoring struct{ calls int }

func (i *ignoring) Transcribe(context.Context, Attempt) (Reply, error) {
	i.calls++
	time.Sleep(time.Hour)
	return Reply{Text: "Good morning.", Language: "en", USD: usd(0.25)}, nil
}

func TestNoSecondRequestForTheLanguageWithoutTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		i := &ignoring{}
		res, err := New(i, Options{}).Transcribe(t.Context(), Request{Recording: recording(), Routes: []Route{first}, Languages: []string{"de"}})
		if err != nil || i.calls != 1 || res.Attempts != 1 || res.Text != "Good morning." {
			t.Errorf("%d calls, %#v, %v", i.calls, res, err)
		}
	})
}

// A price that can't be one must not lower or spoil the sum.
func TestImpossibleCosts(t *testing.T) {
	for _, bad := range []float64{-1, math.NaN(), math.Inf(1), math.Inf(-1)} {
		f := &fake{answers: []answer{{reply: Reply{USD: &bad}, err: errors.New("broken")}, {reply: Reply{Text: "Hello.", USD: usd(0.25)}}}}
		res, err := New(f, Options{}).Transcribe(t.Context(), Request{Recording: recording(), Routes: []Route{first, second}})
		if err != nil || res.Cost != (Cost{0.25, false}) {
			t.Errorf("%v: %+v, %v", bad, res.Cost, err)
		}
	}
}

func TestFormatsIsACopy(t *testing.T) {
	Formats()[0] = "exe"
	if Formats()[0] != "ogg" {
		t.Error("the list can be changed from outside")
	}
}

func TestCallerStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(3*time.Second, cancel)
		f := &fake{answers: []answer{{takes: time.Hour}}}
		start := time.Now()
		res, err := New(f, Options{}).Transcribe(ctx, Request{Recording: recording(), Routes: []Route{first, second}})
		if !errors.Is(err, context.Canceled) || time.Since(start) != 3*time.Second || len(f.calls) != 1 || res.Cost.Complete {
			t.Errorf("%v after %v, %d calls, %+v", err, time.Since(start), len(f.calls), res.Cost)
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := New(&fake{}, Options{}).Transcribe(ctx, Request{Recording: recording(), Routes: []Route{first}}); !errors.Is(err, context.Canceled) {
		t.Errorf("already stopped: %v", err)
	}
}

func TestInventedThanks(t *testing.T) {
	for _, tc := range []struct {
		text       string
		confidence *float64
		want       bool
	}{
		{"you", usd(-0.7), true},
		{" Thank you.", usd(-0.4), true},
		{"*wind* Thank you!", usd(-0.4), true},
		{"Thank you.", usd(-0.1), false},
		{"Thank you.", nil, false},
		{"Thank you, tomorrow at five.", usd(-0.9), false},
		{"Yes.", usd(-0.9), false},
	} {
		if got := InventedThanks(Reply{Text: tc.text, Confidence: tc.confidence}); got != tc.want {
			t.Errorf("%q: %v, want %v", tc.text, got, tc.want)
		}
	}
}

func TestWordsInEveryScript(t *testing.T) {
	for text, want := range map[string]string{
		"": "", " . ♪ - ": "", "*Loud rain*": "", "[Musik] (Applaus)": "", "はい。": "はい", "네.": "네", "17:30": "17 30", "हाँ।": "हाँ",
	} {
		if got := words(text); got != want {
			t.Errorf("%q: %q, want %q", text, got, want)
		}
	}
}
