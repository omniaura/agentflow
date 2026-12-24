package afartifact

import (
	"encoding/json"
	"fmt"
	"testing"
)

func ExampleNewProfile() {
	p, _ := NewProfile("studio", "Live sets", []ProfileLink{{Title: "Set", URL: "https://example.org/show"}})
	fmt.Println(p.Handle, p.Links[0].Title)
	// Output: studio Set
}

func TestPublicProfile(t *testing.T) {
	for _, handle := range []string{"", "..", "a/b", "@artist", "a\n"} {
		if _, err := NewProfile(handle, "", nil); err == nil {
			t.Fatalf("accepted %q", handle)
		}
	}
	p, err := NewProfile("Artist_1", "", []ProfileLink{
		{"x", "https://example.org@elsewhere.com"}, {"x", "http://example.org"}, {"x", "javascript:alert(1)"}, {"x", "/relative"}, {" ", "https://example.org"},
	})
	data, _ := json.Marshal(p)
	if err != nil || string(data) != `{"handle":"Artist_1","bio":"","links":[]}` {
		t.Fatalf("%s: %v", data, err)
	}
	if _, err = json.Marshal(ProfileLookupSchema()); err != nil {
		t.Fatal(err)
	}
}
