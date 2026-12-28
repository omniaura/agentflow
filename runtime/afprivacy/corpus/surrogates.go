package corpus

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/omniaura/agentflow/runtime/afprivacy"
)

type syntheticPerson struct {
	full     string
	first    string
	last     string
	initials string
}

// Neutral synthetic surrogates (RFC 2606 domains, NANP 555-01xx fiction numbers,
// RFC 5737 TEST-NET IPs, generic names/streets) so natural-mode training never leaks
// real identities or invents routable contact info.
var (
	syntheticPeople = []syntheticPerson{
		{full: "Alex Rivera", first: "Alex", last: "Rivera", initials: "AR"},
		{full: "Jordan Patel", first: "Jordan", last: "Patel", initials: "JP"},
		{full: "Samira Chen", first: "Samira", last: "Chen", initials: "SC"},
		{full: "Devon Brooks", first: "Devon", last: "Brooks", initials: "DB"},
		{full: "Casey Morgan", first: "Casey", last: "Morgan", initials: "CM"},
		{full: "Taylor Kim", first: "Taylor", last: "Kim", initials: "TK"},
		{full: "Riley Santos", first: "Riley", last: "Santos", initials: "RS"},
		{full: "Avery Quinn", first: "Avery", last: "Quinn", initials: "AQ"},
	}
	syntheticEmails = []string{
		"alex@example.com",
		"jordan@example.org",
		"samira@example.net",
		"devon@example.com",
		"casey@example.org",
		"taylor@example.net",
	}
	syntheticPhones = []string{
		"555-0142",
		"555-0187",
		"555-0119",
		"555-0164",
		"555-0133",
		"555-0195",
	}
	syntheticAddresses = []string{
		"142 Oak Ave, Springfield",
		"280 Maple St, Riverside",
		"75 Cedar Rd, Fairview",
		"410 Pine Ln, Madison",
	}
	syntheticHandles = []string{
		"@alex_r",
		"@jordan_p",
		"@samira_c",
		"@devon_b",
		"@casey_m",
		"@taylor_k",
	}
	syntheticIPs = []string{
		"192.0.2.10",
		"198.51.100.24",
		"203.0.113.42",
	}
)

type rewriter struct {
	mode    Mode
	byBase  map[string]int
	counter map[afprivacy.Kind]int
}

func newRewriter(mode Mode) *rewriter {
	return &rewriter{
		mode:    mode,
		byBase:  map[string]int{},
		counter: map[afprivacy.Kind]int{},
	}
}

var reFormSuffix = regexp.MustCompile(`^([A-Za-z]+_\d{6})((?:_[a-z0-9]+)*)$`)

// rewrite replaces every afprivacy placeholder emitted by sess in text with either
// canonical typed brackets (ModePlaceholder) or clean synthetic surrogates (ModeSynthetic),
// consistently across all turns/fields of one record.
func (r *rewriter) rewrite(sess *afprivacy.Session, text string) string {
	vals := sess.Values(text)
	if len(vals) == 0 {
		return text
	}

	// Longest placeholder first so Person_123456_first matches before Person_123456.
	slices.SortFunc(vals, func(a, b afprivacy.Value) int {
		if len(a.Placeholder) != len(b.Placeholder) {
			return len(b.Placeholder) - len(a.Placeholder)
		}
		return strings.Compare(a.Placeholder, b.Placeholder)
	})

	repls := make([]string, 0, len(vals)*2)
	for _, v := range vals {
		if v.Kind == afprivacy.Text {
			continue
		}
		target := r.render(v.Placeholder, v.Kind)
		repls = append(repls, v.Placeholder, target)
	}
	if len(repls) == 0 {
		return text
	}
	return strings.NewReplacer(repls...).Replace(text)
}

func (r *rewriter) indexFor(base string, kind afprivacy.Kind) int {
	key := strings.ToLower(base)
	if idx, ok := r.byBase[key]; ok {
		return idx
	}
	r.counter[kind]++
	idx := r.counter[kind]
	r.byBase[key] = idx
	return idx
}

func (r *rewriter) render(placeholder string, kind afprivacy.Kind) string {
	base, suffix := placeholder, ""
	if m := reFormSuffix.FindStringSubmatch(placeholder); m != nil {
		base, suffix = m[1], m[2]
	}
	idx := r.indexFor(base, kind)

	if r.mode == ModePlaceholder {
		label := string(kind)
		if label == "" {
			label = "PRIVATE"
		}
		if suffix != "" {
			return fmt.Sprintf("[%s_%d%s]", label, idx, suffix)
		}
		return fmt.Sprintf("[%s_%d]", label, idx)
	}

	// ModeSynthetic: natural surrogates for conversational fields, explicit redaction
	// markers for secrets, financial IDs, signed URLs, and crypto addresses.
	switch kind {
	case afprivacy.Person:
		p := syntheticPeople[(idx-1)%len(syntheticPeople)]
		switch suffix {
		case "_first":
			return p.first
		case "_last":
			return p.last
		case "_initials":
			return p.initials
		default:
			if idx > len(syntheticPeople) {
				return fmt.Sprintf("%s %d", p.full, idx)
			}
			return p.full
		}
	case afprivacy.Email:
		email := syntheticEmails[(idx-1)%len(syntheticEmails)]
		if suffix == "_domain" {
			if _, dom, ok := strings.Cut(email, "@"); ok {
				return dom
			}
		}
		if idx > len(syntheticEmails) {
			return fmt.Sprintf("user%d@example.com", idx)
		}
		return email
	case afprivacy.Phone:
		phone := syntheticPhones[(idx-1)%len(syntheticPhones)]
		switch suffix {
		case "_last4":
			return phone[len(phone)-4:]
		case "_area":
			return "555"
		default:
			return phone
		}
	case afprivacy.Address:
		return syntheticAddresses[(idx-1)%len(syntheticAddresses)]
	case Handle:
		if idx > len(syntheticHandles) {
			return fmt.Sprintf("@user_%d", idx)
		}
		return syntheticHandles[(idx-1)%len(syntheticHandles)]
	case afprivacy.IP:
		return syntheticIPs[(idx-1)%len(syntheticIPs)]
	case SignedURL:
		return fmt.Sprintf("https://example.com/redacted-link-%d", idx)
	case Crypto:
		return fmt.Sprintf("[REDACTED_WALLET_%d]", idx)
	case UserID:
		return fmt.Sprintf("user_%d", idx)
	case afprivacy.Secret:
		return "[REDACTED_SECRET]"
	case afprivacy.Card:
		return "[REDACTED_CARD]"
	case afprivacy.SSN:
		return "[REDACTED_SSN]"
	case afprivacy.IBAN:
		return "[REDACTED_IBAN]"
	case afprivacy.Account:
		return fmt.Sprintf("[REDACTED_ACCOUNT_%d]", idx)
	default:
		return fmt.Sprintf("[REDACTED_%d]", idx)
	}
}
