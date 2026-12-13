package bench

import (
	"strings"
	"testing"
)

func TestEvaluate(t *testing.T) {
	source := ".title Music\n<!song.name> at <!tempo int> BPM. <?drums bool>Kick<else>Keys</drums>"
	out := Evaluate(Request{source, `{"song":{"name":"Beach"},"tempo":91,"drums":false}`})
	if out.Error != "" || out.Output != "Beach at 91 BPM. Keys" || !strings.Contains(out.Code, "type Music struct") {
		t.Fatalf("%+v", out)
	}
	for _, values := range []string{`{}`, `[]`, `{}{}`, `{"song":{"name":"A"},"tempo":1.1}`} {
		if got := Evaluate(Request{source, values}); got.Error == "" || got.Code == "" {
			t.Errorf("bad input %s: %+v", values, got)
		}
	}
}

func TestDeclarationAndLimit(t *testing.T) {
	out := Evaluate(Request{".tool play\n.param bpm int\nPlay the track.", "{}"})
	if out.Error != "" || !strings.Contains(out.Code, "PlayArgs") || !strings.Contains(strings.Join(out.Docs, " "), "tool play") {
		t.Fatalf("%+v", out)
	}
	if Evaluate(Request{strings.Repeat("x", MaxBytes+1), "{}"}).Error == "" {
		t.Fatal("oversized input")
	}
}

func TestLaterType(t *testing.T) {
	out := Evaluate(Request{".title Count\n<!count> then <!count int>", `{"count":5}`})
	if out.Error != "" || out.Output != "5 then 5" {
		t.Fatalf("%+v", out)
	}
}

func TestInputNames(t *testing.T) {
	const template = ".title Progress\n<!main_writer.current_streak int>"
	for _, values := range []string{
		`{"main_writer":{"current_streak":7,"currentStreak":0}}`,
		`{"mainWriter":{"currentStreak":7}}`,
		`{"MainWriter":{"CurrentStreak":7}}`,
	} {
		out := Evaluate(Request{template, values})
		if out.Error != "" || out.Output != "7" {
			t.Errorf("%s: %s %s (%v)", values, out.Error, out.Output, out.Docs)
		}
	}
}

func TestConditionalFrames(t *testing.T) {
	bad := Evaluate(Request{".title Invalid\n<?ok bool>A<else>B<else>C</ok>", `{"ok":true}`})
	if bad.Error == "" {
		t.Fatal("duplicate else accepted", bad.Output)
	}
	for _, inner := range []string{
		`<?level eq "advanced">expert<else>new</level>`,
		`<*names []string as name>Hello <!name>!</names>`,
	} {
		src := ".title Guard\n<?ok bool>" + inner + "<else>skip</ok>"
		out := Evaluate(Request{src, `{"ok":false}`})
		if out.Error != "" || out.Output != "skip" {
			t.Errorf("inactive %s: %s %s", inner, out.Output, out.Error)
		}
		if got := Evaluate(Request{src, `{"ok":true}`}); got.Error == "" {
			t.Errorf("active %s accepted", inner)
		}
	}
}
