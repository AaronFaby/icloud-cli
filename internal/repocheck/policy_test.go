package repocheck

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}

func TestReleaseWorkflowGates(t *testing.T) {
	root := moduleRoot(t)
	build, err := os.ReadFile(filepath.Join(root, ".github/workflows/build-binaries.yml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(build)
	for _, want := range []string{"gofmt -l", "sha256sum -c", "mapfile -t assets", "HOMEBREW_TAP_TOKEN is required to dispatch the Homebrew formula bump"} {
		if !strings.Contains(text, want) {
			t.Fatalf("build workflow missing %q", want)
		}
	}
	if strings.Contains(text, `sha256sum "dist/`) {
		t.Fatal("checksum must be generated inside the archive directory")
	}
	if strings.Contains(text, "exit 0") {
		t.Fatal("a missing Homebrew token must fail the release job")
	}
	assertPinnedActions(t, text)

	retry, err := os.ReadFile(filepath.Join(root, ".github/workflows/retry-homebrew-dispatch.yml"))
	if err != nil {
		t.Fatal(err)
	}
	retryText := string(retry)
	if !strings.Contains(retryText, `^v[0-9]+\.[0-9]+\.[0-9]+([-.][0-9A-Za-z.]+)?$`) || !strings.Contains(retryText, `refs/tags/${TAG}^{commit}`) {
		t.Fatal("retry workflow does not validate the release tag before resolving it")
	}
	assertPinnedActions(t, retryText)
}

func assertPinnedActions(t *testing.T, workflow string) {
	t.Helper()
	for _, line := range strings.Split(workflow, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.Contains(trimmed, "uses:") {
			continue
		}
		_, ref, ok := strings.Cut(trimmed, "@")
		ref, _, _ = strings.Cut(ref, " ")
		if !ok || len(ref) != 40 || strings.Trim(ref, "0123456789abcdef") != "" {
			t.Fatalf("action is not pinned to a commit SHA: %s", trimmed)
		}
	}
}

func TestMarkdownHasNoMachineLocalPaths(t *testing.T) {
	root := moduleRoot(t)
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == ".gocache" || d.Name() == ".gomodcache") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".md") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(b), "/Users/") || strings.Contains(string(b), "/private/tmp/") {
			t.Errorf("%s contains a machine-local path", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCLITestsIsolateHomeAndLogging(t *testing.T) {
	root := moduleRoot(t)
	entries, err := os.ReadDir(filepath.Join(root, "internal/cli"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(root, "internal/cli", entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		text := string(b)
		if strings.Contains(text, "func TestMain(") && strings.Contains(text, `os.Setenv("ICLOUD_CLI_LOG", "off")`) && strings.Contains(text, `os.Setenv("HOME", dir)`) && strings.Contains(text, `os.Setenv("XDG_CACHE_HOME", dir)`) {
			return
		}
	}
	t.Fatal("cli tests must disable logging and isolate HOME before any test runs")
}

func TestNoBareExitErrorAssert(t *testing.T) {
	root := moduleRoot(t)
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == ".gocache" || d.Name() == ".gomodcache") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			assert, ok := n.(*ast.TypeAssertExpr)
			if !ok {
				return true
			}
			star, ok := assert.Type.(*ast.StarExpr)
			if !ok {
				return true
			}
			sel, ok := star.X.(*ast.SelectorExpr)
			if ok && sel.Sel.Name == "ExitError" {
				t.Errorf("%s uses a bare *ExitError type assert", fset.Position(assert.Pos()))
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
