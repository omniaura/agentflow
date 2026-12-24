package afartifact

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
)

// Profile is a public creator projection. Callers supply only links the owner
// explicitly put on their public profile. Never infer links from a file list.
type Profile struct {
	Handle string        `json:"handle"`
	Bio    string        `json:"bio"`
	Links  []ProfileLink `json:"links"`
}

type ProfileLink struct {
	Title string `json:"title"`
	URL   string `json:"url"`
}

const handlePattern = "^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$"

var handleRE = regexp.MustCompile(handlePattern)

// ProfileLookupSchema generates the input for a public creator lookup tool.
func ProfileLookupSchema() map[string]any {
	return map[string]any{
		"type": "object", "additionalProperties": false, "required": []string{"handle"},
		"properties": map[string]any{"handle": map[string]any{"type": "string", "pattern": handlePattern}},
	}
}

// NewProfile projects public text and HTTPS links. The host resolves identity,
// applies visibility policy and verifies ownership before crediting an artifact.
func NewProfile(handle, bio string, links []ProfileLink) (Profile, error) {
	if !handleRE.MatchString(handle) {
		return Profile{}, errors.New("invalid creator handle")
	}
	p := Profile{Handle: handle, Bio: bio, Links: []ProfileLink{}}
	for _, link := range links {
		u, err := url.Parse(link.URL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.Contains(link.URL, "\\") || strings.TrimSpace(link.Title) == "" {
			continue
		}
		p.Links = append(p.Links, link)
	}
	return p, nil
}
