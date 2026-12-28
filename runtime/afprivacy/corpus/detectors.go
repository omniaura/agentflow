package corpus

import (
	"context"
	"regexp"
	"strings"

	"github.com/omniaura/agentflow/runtime/afprivacy"
)

// defaultAllowedHandles lists common public/brand/code annotations that are not personal handles.
var defaultAllowedHandles = []string{
	"ditto", "heyditto", "heydittoai", "omniaura",
	"param", "returns", "return", "deprecated", "override", "todo", "fixme",
	"ts-ignore", "ts-expect-error", "ts-nocheck", "eslint-disable", "jsx",
	"media", "keyframes", "import", "layer", "supports", "font-face", "property",
	"click", "change", "submit", "input", "here", "channel", "everyone",
}

var (
	// Signed/authenticated URLs carrying query tokens, AWS/GCP/B2 signatures, or bearer secrets.
	reSignedURL = regexp.MustCompile(`https?://[^\s"'<>)\]]+\?(?:[^\s"'<>)\]]*&)?(?:X-Amz-Signature|X-Goog-Signature|Signature|sig|token|access_token|auth|api_key|apikey|Authorization|b2_download_token|key)=[^\s"'<>)\]]+`)

	// EVM 0x40-hex wallet address (must be exact 40 hex chars bounded by non-hex).
	reEVMAddr = regexp.MustCompile(`(?:^|[^0-9A-Za-z])(0x[0-9a-fA-F]{40})(?:[^0-9A-Za-z]|$)`)

	// Bech32 Bitcoin mainnet address.
	reBTCAddr = regexp.MustCompile(`(?:^|[^0-9A-Za-z])(bc1[ac-hj-np-z02-9]{25,87})(?:[^0-9A-Za-z]|$)`)

	// Cued SS58 / Solana / Base58 wallet addresses (require nearby wallet/key cue to avoid false positives on base58 IDs).
	reCuedBase58 = regexp.MustCompile(`(?i)\b(?:wallet|coldkey|hotkey|ss58|solana|pubkey|public\s+key|deposit\s+address|btc\s+address|eth\s+address)\b[^\n]{0,24}?([1-9A-HJ-NP-Za-km-z]{32,52})\b`)

	// Social @handles (3-30 chars, not part of an email address or path).
	reHandle = regexp.MustCompile(`(?:^|[\s(\[{"',;:])(@[A-Za-z][A-Za-z0-9_]{2,29})(?:$|[\s)\]}"',.;:!?])`)

	// Labelled internal user / Firebase / account UIDs.
	reLabelledUID = regexp.MustCompile(`(?i)\b(?:uid|user_id|userId|owner_uid|firebase_uid)\s*[:=]\s*["']?([A-Za-z0-9_-]{12,64})["']?`)

	// Sensitive-turn classifiers (used only for DropPolicy, never printed).
	reAuthSecretFlow = regexp.MustCompile(`(?i)\b(?:one[- ]time\s+(?:code|passcode|password)|2fa\s+code|verification\s+code\s+is\s+\d{4,8}|recovery\s+codes?|backup\s+codes?|reset\s+your\s+password|otp\s+is\s+\d{4,8}|master\s+password)\b`)
	reCryptoSeedCue  = regexp.MustCompile(`(?i)\b(?:seed\s+phrase|mnemonic\s+phrase|recovery\s+phrase|12[- ]word\s+(?:seed|phrase)|24[- ]word\s+(?:seed|phrase)|private\s+key\s+is)\b`)
	reFinancialCue   = regexp.MustCompile(`(?i)\b(?:routing\s+number\s*[:#]?\s*\d{9}|checking\s+account\s*#?\s*\d{6,}|tax\s+return|w-?2\s+form|1099-?(?:nec|misc|k)?\s+form|social\s+security\s+number|cvv\s*[:#]?\s*\d{3,4})\b`)
	reMedicalCue     = regexp.MustCompile(`(?i)\b(?:hipaa|patient\s+id|medical\s+record\s+number|mrn\s*[:#]?\s*\d|lab\s+results?\s+(?:for|show)|prescription\s+(?:for|refill)|diagnosed\s+with|blood\s+test\s+results?|insurance\s+member\s+id|rx\s*#\s*\d)\b`)
	rePrivateDMCue   = regexp.MustCompile(`(?i)\b(?:sms\s+export|imessage\s+dump|whatsapp\s+chat\s+export|private\s+dm\s+thread|rcs\s+message\s+history)\b`)
)

// CorpusRules returns an afprivacy.Detector that catches corpus-specific private values
// beyond afprivacy.Rules(): signed URLs with auth params, crypto wallet addresses,
// social @handles (outside allowHandles), and labelled user IDs.
func CorpusRules(allowHandles map[string]bool) afprivacy.Detector {
	return afprivacy.DetectorFunc(func(_ context.Context, text string) ([]afprivacy.Span, error) {
		var spans []afprivacy.Span

		for _, m := range reSignedURL.FindAllStringIndex(text, -1) {
			spans = append(spans, afprivacy.Span{Start: m[0], End: m[1], Kind: SignedURL})
		}

		for _, m := range reEVMAddr.FindAllStringSubmatchIndex(text, -1) {
			spans = append(spans, afprivacy.Span{Start: m[2], End: m[3], Kind: Crypto})
		}

		for _, m := range reBTCAddr.FindAllStringSubmatchIndex(text, -1) {
			spans = append(spans, afprivacy.Span{Start: m[2], End: m[3], Kind: Crypto})
		}

		for _, m := range reCuedBase58.FindAllStringSubmatchIndex(text, -1) {
			spans = append(spans, afprivacy.Span{Start: m[2], End: m[3], Kind: Crypto})
		}

		for _, m := range reLabelledUID.FindAllStringSubmatchIndex(text, -1) {
			val := text[m[2]:m[3]]
			// Skip obvious placeholder/schema strings.
			if strings.Contains(strings.ToLower(val), "example") || strings.Contains(strings.ToLower(val), "placeholder") {
				continue
			}
			spans = append(spans, afprivacy.Span{Start: m[2], End: m[3], Kind: UserID})
		}

		for _, m := range reHandle.FindAllStringSubmatchIndex(text, -1) {
			start, end := m[2], m[3]
			raw := strings.ToLower(strings.TrimPrefix(text[start:end], "@"))
			if allowHandles[raw] {
				continue
			}
			// Ignore scoped npm packages like @types/node or @ditto/sdk.
			if end < len(text) && text[end] == '/' {
				continue
			}
			spans = append(spans, afprivacy.Span{Start: start, End: end, Kind: Handle})
		}

		return spans, nil
	})
}

type sensitivityTracker struct {
	hasAuthSecret bool
	hasCryptoSeed bool
	hasFinancial  bool
	hasMedical    bool
	hasPrivateDM  bool
}

func (t *sensitivityTracker) observe(text string) {
	if !t.hasAuthSecret && reAuthSecretFlow.MatchString(text) {
		t.hasAuthSecret = true
	}
	if !t.hasCryptoSeed && reCryptoSeedCue.MatchString(text) {
		t.hasCryptoSeed = true
	}
	if !t.hasFinancial && reFinancialCue.MatchString(text) {
		t.hasFinancial = true
	}
	if !t.hasMedical && reMedicalCue.MatchString(text) {
		t.hasMedical = true
	}
	if !t.hasPrivateDM && rePrivateDMCue.MatchString(text) {
		t.hasPrivateDM = true
	}
}
