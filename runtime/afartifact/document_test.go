package afartifact

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func ExampleDocument_Validate() {
	d := Document{"First take", "example.score.v1", json.RawMessage(`{"tempo":120}`)}
	fmt.Println(d.Validate(1024))
	// Output: <nil>
}
func TestDocument(t *testing.T) {
	d := Document{"Title", "example.score", json.RawMessage(" {}")}
	if d.Validate(3) != nil || d.Validate(2) == nil {
		t.Fatal("size boundary")
	}
	for _, bad := range []Document{{" ", "a.b", d.Data}, {"a\nb", "a.b", d.Data}, {"a", "a..b", d.Data}, {"a", "a.b", nil}, {"a", "a.b", json.RawMessage("[]")}, {"a", "a.b", json.RawMessage("{}{}")}} {
		if bad.Validate(10) == nil {
			t.Errorf("accepted %v", bad)
		}
	}
	if _, err := json.Marshal(Schema()); err != nil {
		t.Fatal(err)
	}
}
func TestNamespace(t *testing.T) {
	a, err := Namespace("a/b")
	b, other := Namespace("a_b")
	if err != nil || other != nil || a == b || strings.Contains(a, "/") {
		t.Fatal(a, b)
	}
	if _, err := Namespace(""); err == nil {
		t.Fatal("empty client")
	}
}
