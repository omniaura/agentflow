package gen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMCPCommand(t *testing.T) {
	dir := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	reject := func(args ...string) {
		t.Helper()
		cmd := CMD()
		cmd.SetArgs(append([]string{"mcp", "--dir", dir}, args...))
		if cmd.Execute() == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	must(os.WriteFile(filepath.Join(dir, "support_af.go"), []byte("package support\nvar SupportToolsetSpecs=[]int{}\ntype SupportDispatcher struct{}"), 0600))
	reject("../Support")
	reject("Other")
	reject("Support", "--check")
	must(generateMCP(dir, "Support", false))
	dest := filepath.Join(dir, "Support_mcp.gen.go")
	b, err := os.ReadFile(dest)
	must(err)
	if !strings.Contains(string(b), "func NewSupportMCPServer(") {
		t.Fatal(string(b))
	}
	must(generateMCP(dir, "Support", true))
	must(os.WriteFile(dest, []byte("package mine"), 0600))
	reject("Support")
	must(os.Remove(dest))
	must(os.Symlink("support_af.go", dest))
	reject("Support")
}
