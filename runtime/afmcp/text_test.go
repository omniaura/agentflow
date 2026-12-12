package afmcp

import "testing"

func TestEncodeTextResult(t *testing.T) {
	res := []TextResource{{"repo:a", ""}, {"repo:b", "<雪>"}}
	want := `{"result":["ok"],"resources":[{"uri":"repo:a","text":""},{"uri":"repo:b","text":"\u003c雪\u003e"}]}`
	b, err := EncodeTextResult([]string{"ok"}, res, len(want))
	if err != nil || string(b) != want {
		t.Fatalf("%s %v", b, err)
	}
	b, err = EncodeTextResult("ok", nil, 50)
	if err != nil || string(b) != `{"result":"ok"}` {
		t.Fatal(string(b), err)
	}
	for _, v := range []struct {
		r []TextResource
		n int
	}{
		{res, len(want) - 1}, {res, 10}, {nil, -1}, {[]TextResource{{"", "a"}}, 100},
		{[]TextResource{{"a", "\xff"}}, 100},
	} {
		if b, err := EncodeTextResult([]string{"ok"}, v.r, v.n); err == nil || b != nil {
			t.Fatal("expected rejection")
		}
	}
}
