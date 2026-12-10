package gogen_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestCodingGoldensCompile type-checks the coding agents' golden outputs
// against this module's runtime packages, so generated code that doesn't
// compile, such as an unused import, fails here and not in a user's build.
func TestCodingGoldensCompile(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go vet")
	}
	for _, name := range []string{"coding_agents", "coding_virtual_only"} {
		t.Run(name, func(t *testing.T) {
			src, err := os.ReadFile(filepath.Join("testdata", name, "output.golden.go"))
			if err != nil {
				t.Fatal(err)
			}
			// Inside the module, so the runtime packages resolve; under
			// testdata, so ./... never sees it.
			dir, err := os.MkdirTemp("testdata", "compile-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.RemoveAll(dir) })
			if err := os.WriteFile(filepath.Join(dir, "gen.go"), src, 0o644); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command("go", "vet", "./"+filepath.ToSlash(dir)).CombinedOutput()
			if err != nil {
				t.Fatalf("the generated code doesn't compile: %v\n%s", err, out)
			}
		})
	}
}
