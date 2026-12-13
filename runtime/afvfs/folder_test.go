package afvfs_test

import (
	"context"
	"fmt"
	"github.com/omniaura/agentflow/runtime/afvfs"
	"testing"
)

func ExampleFolder_Open() {
	folder := afvfs.Folder{"SKILL.md": "See refs/style.md", "refs/style.md": "Write clearly."}
	workspace, _, err := folder.Open(context.Background(), "SKILL.md", afvfs.Limits{})
	if err != nil {
		panic(err)
	}
	data, _ := workspace.ReadFile(context.Background(), "/refs/style.md")
	fmt.Println(string(data))
	// Output: Write clearly.
}

func TestFolder(t *testing.T) {
	ctx := context.Background()
	f := afvfs.Folder{"SKILL.md": "a", "ref": "b"}
	w, r, e := f.Open(ctx, "SKILL.md", afvfs.Limits{})
	if e != nil || len(r) != 64 {
		t.Fatal(r, e)
	}
	_, same, _ := (afvfs.Folder{"ref": "b", "SKILL.md": "a"}).Open(ctx, "SKILL.md", afvfs.Limits{})
	if same != r {
		t.Fatal("order changed revision")
	}
	f["ref"] = "c"
	_, next, _ := f.Open(ctx, "SKILL.md", afvfs.Limits{})
	b, _ := w.ReadFile(ctx, "ref")
	if next == r || string(b) != "b" {
		t.Fatal("snapshot changed")
	}
	for _, name := range []string{"../x", "/x", "a//b", "ref/x", "a/./b", "a\\b"} {
		f[name] = "x"
		if _, _, e = f.Open(ctx, "SKILL.md", afvfs.Limits{}); e == nil {
			t.Fatal(name)
		}
		delete(f, name)
	}
	if _, _, e = f.Open(ctx, "missing", afvfs.Limits{}); e == nil {
		t.Fatal("missing entry")
	}
	if _, _, e = f.Open(ctx, "SKILL.md", afvfs.Limits{MaxFiles: 1}); e == nil {
		t.Fatal("limit")
	}
}
