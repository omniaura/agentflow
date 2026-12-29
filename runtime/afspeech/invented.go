package afspeech

import (
	"regexp"
	"strings"
	"unicode"
)

// TranscriptNote is for the model that reads the text.
const TranscriptNote = "This text was written down from a voice recording by software. It may contain mistakes or be translated, and it does not show tone, music or other sounds."

// ReplyLanguageNote may follow TranscriptNote. It only helps when the model can see
// how the person usually writes, which the caller knows.
const ReplyLanguageNote = "Reply in the language the person usually writes in."

// inventedConfidence is where "Thank you." for silence and a spoken one part, as
// measured with Whisper large v3.
const inventedConfidence = -0.22

// InventedThanks is an Options.Invented for Whisper models. For silence, noise and
// music they often write "you" or "Thank you.". It takes exactly these for invented,
// and only with a low confidence, so a few real ones are lost too. It knows no other
// language. It does not replace Options.HasSpeech.
func InventedThanks(r Reply) bool {
	switch words(r.Text) {
	case "you", "thank you":
		return r.Confidence != nil && *r.Confidence < inventedConfidence
	}
	return false
}

// sounds are descriptions such as *music*, [applause] or (rain).
var sounds = regexp.MustCompile(`\*[^*]*\*|\[[^\]]*\]|\([^)]*\)`)

// words is text in lower case without punctuation and descriptions of sounds.
func words(text string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(sounds.ReplaceAllString(text, " ")), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsNumber(r)
	}), " ")
}
