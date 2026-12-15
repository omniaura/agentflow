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

func TestEditor(t *testing.T) {
	source := ".title Music\n🎵 <!song.name> <!tempo> <!tempo int> <?drums bool>Kick<else>Keys</drums>"
	out := Evaluate(Request{source, "{}"})
	if out.Sample != `{"drums":true,"song":{"name":"example"},"tempo":1}` {
		t.Fatal(out.Sample, out.Error)
	}
	if got := Evaluate(Request{source, out.Sample}); got.Output != "🎵 example 1 1 Kick" {
		t.Fatal(got.Output, got.Error)
	}
	var b strings.Builder
	types := map[string]bool{}
	for _, part := range out.Highlights {
		types[part[0]] = true
		b.WriteString(part[1])
	}
	if b.String() != source || !types["function"] || !types["type"] || !types["variable"] {
		t.Fatal(out.Highlights)
	}
}

func TestPreviewConditionsAndLoops(t *testing.T) {
	for _, tc := range []struct{ source, values, want string }{
		{`<?level eq "advanced">expert<else>new</level>`, `{"level":"advanced"}`, "expert"},
		{`<?count lt 10>small<else>large</count>`, `{"count":11}`, "large"},
		{`<?user><!user.name></user>`, `{"user":{"name":"Kim"}}`, "Kim"},
		{`<*names []string as name>Hello <!name>!</names>`, `{"names":["A","B"]}`, "Hello A!Hello B!"},
		{`<*items []Item as item><!item.name></items>`, `{"items":[]}`, ""},
	} {
		source := ".title Test\n" + tc.source
		out := Evaluate(Request{source, tc.values})
		if out.Error != "" || out.Output != tc.want {
			t.Errorf("%s: %s %s", tc.source, out.Output, out.Error)
		}
		if generated := Evaluate(Request{source, out.Sample}); generated.Error != "" {
			t.Errorf("%s %s %s", tc.source, out.Sample, generated.Error)
		}
	}
}

func TestProjectSnapshot(t *testing.T) {
	in := Request{".title Intro\nHello.\n\n.agent helper\n.system Intro\n.tools look\n", "{}"}
	files := map[string]string{"a/chat.af": in.Source, "b/tool.af": ".tool look\nLooks.\n"}
	if got := EvaluateProject(in, "a/chat.af", files); got.Error == "" {
		t.Fatal("resolved across directories")
	}
	files["a/tool.af"] = files["b/tool.af"]
	if got := EvaluateProject(in, "a/chat.af", files); got.Error != "" || got.Output != "Hello." {
		t.Fatal(got.Output, got.Error)
	}
	if got := EvaluateProject(in, "a/other.af", files); got.Error == "" {
		t.Fatal("resolved outside snapshot")
	}
}

func TestPreviewLoopBudget(t *testing.T) {
	source := ".title Test\n<*xs []string as x><*ys []string as y><!y></ys></xs>"
	items := "[" + strings.Repeat(`"",`, 399) + `""]`
	out := Evaluate(Request{source, `{"xs":` + items + `,"ys":` + items + `}`})
	if !strings.Contains(out.Error, "steps") {
		t.Fatal(out.Error)
	}
}

func TestEditorReviewCases(t *testing.T) {
	src := ".title Rating\n<!rating float>"
	out := Evaluate(Request{src, "{}"})
	if got := Evaluate(Request{src, out.Sample}); out.Sample != `{"rating":1.5}` || got.Output != "1.5" {
		t.Fatalf("%s %q %s", out.Sample, got.Output, got.Error)
	}
	if got := Evaluate(Request{".title Level\n<?level eq 'advanced'>expert<else>new</level>", `{"level":"advanced"}`}); got.Output != "expert" {
		t.Fatal(got.Error, got.Output)
	}
	loop := "<*xs []string as x>Hi<else>Bye</xs>"
	for _, body := range []string{loop, "<?ok bool>" + loop + "</ok>"} {
		if got := Evaluate(Request{".title Demo\n" + body, `{"ok":false,"xs":[]}`}); got.Error == "" {
			t.Fatal("invalid loop accepted", body)
		}
	}
}
