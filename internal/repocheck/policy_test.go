package repocheck

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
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
	for _, want := range []string{
		"pull_request:",
		"workflow_dispatch:",
		"branches:",
		"- main",
		`startsWith(github.ref, 'refs/tags/v')`,
		"go-version: stable",
		"fetch-depth: 0",
		"--notes-from-tag",
		"icloud-linux-amd64",
		"icloud-linux-arm64",
		"icloud-darwin-arm64",
		"gofmt -l",
		"sha256sum -c",
		"mapfile -t assets",
		"gh workflow run bump-icloud.yml",
		`refs/tags/${GITHUB_REF_NAME}^{commit}`,
		`tr -d '[:space:]'`,
		"HOMEBREW_TAP_TOKEN is required to dispatch the Homebrew formula bump",
		"exit 1",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("build workflow missing %q", want)
		}
	}
	for _, banned := range []string{`sha256sum "dist/`, "exit 0", "dispatches", "go-version-file", "github.ref_name", "download-artifact"} {
		if strings.Contains(text, banned) {
			t.Fatalf("build workflow still contains %q", banned)
		}
	}
	assertPinnedActions(t, text)

	retry, err := os.ReadFile(filepath.Join(root, ".github/workflows/retry-homebrew-dispatch.yml"))
	if err != nil {
		t.Fatal(err)
	}
	retryText := string(retry)
	for _, want := range []string{`^v[0-9]+\.[0-9]+\.[0-9]+([-.][0-9A-Za-z.]+)?$`, `refs/tags/${TAG}^{commit}`, "gh workflow run bump-icloud.yml", `tr -d '[:space:]'`, "exit 1"} {
		if !strings.Contains(retryText, want) {
			t.Fatalf("retry workflow missing %q", want)
		}
	}
	if strings.Contains(retryText, "dispatches") {
		t.Fatal("retry workflow dispatches a repository event instead of bump-icloud.yml")
	}
	assertPinnedActions(t, retryText)
}

func assertPinnedActions(t *testing.T, workflow string) {
	t.Helper()
	for _, line := range strings.Split(workflow, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "uses:") && !strings.HasPrefix(trimmed, "- uses:") {
			continue
		}
		_, ref, ok := strings.Cut(trimmed, "@")
		ref, _, _ = strings.Cut(ref, " ")
		if !ok || len(ref) != 40 || strings.Trim(ref, "0123456789abcdef") != "" {
			t.Fatalf("action is not pinned to a commit SHA: %s", trimmed)
		}
	}
}

func TestPinnedActionCommentsAreIgnored(t *testing.T) {
	workflow := "# uses: actions/checkout@v7\n" +
		"        uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1\n"
	assertPinnedActions(t, workflow)
}

func TestMarkdownHasNoMachineLocalPaths(t *testing.T) {
	root := moduleRoot(t)
	cmd := exec.Command("git", "ls-files", "*.md")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if name == "" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "/Users/") || strings.Contains(string(b), "/private/tmp/") {
			t.Errorf("%s contains a machine-local path", name)
		}
	}
}

func TestNoBareExitErrorAssert(t *testing.T) {
	fset := token.NewFileSet()
	fixture := `package p
func f(err error) {
	if _, ok := err.(*output.ExitError); ok {}
	switch err.(type) {
	case *output.ExitError:
	case *ExitError:
	}
}
`
	parsed, err := parser.ParseFile(fset, "fixture.go", fixture, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(exitErrorAsserts(parsed)); got != 3 {
		t.Fatalf("fixture hits = %d", got)
	}
	root := moduleRoot(t)
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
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
		if hits := exitErrorAsserts(f); len(hits) > 0 {
			t.Errorf("%s uses a bare *ExitError type assert", fset.Position(hits[0]))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func exitErrorAsserts(f *ast.File) []token.Pos {
	var hits []token.Pos
	ast.Inspect(f, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.TypeAssertExpr:
			if isExitErrorType(node.Type) {
				hits = append(hits, node.Pos())
			}
		case *ast.TypeSwitchStmt:
			for _, stmt := range node.Body.List {
				clause, ok := stmt.(*ast.CaseClause)
				if !ok {
					continue
				}
				for _, expr := range clause.List {
					if isExitErrorType(expr) {
						hits = append(hits, expr.Pos())
					}
				}
			}
		}
		return true
	})
	return hits
}

func isExitErrorType(expr ast.Expr) bool {
	star, ok := expr.(*ast.StarExpr)
	if !ok {
		return false
	}
	switch named := star.X.(type) {
	case *ast.SelectorExpr:
		return named.Sel.Name == "ExitError"
	case *ast.Ident:
		return named.Name == "ExitError"
	default:
		return false
	}
}
