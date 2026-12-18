package forge

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const forbiddenProviderImportPrefix = "github.com/hanzhad/self-hosted-ci-runners/internal/forge/"

var corePackages = []string{
	"internal/auth",
	"internal/cache",
	"internal/config",
	"internal/control",
	"internal/daemon",
	"internal/forge",
	"internal/gitmirror",
	"internal/mcp",
	"internal/network",
	"internal/podinit",
	"internal/registry",
	"internal/scheduler",
	"internal/setup",
	"internal/vm",
}

var forbiddenProviderLiterals = []string{
	"api.github.com",
	"github.com",
	"githubusercontent.com",
	"blob.core.windows.net",
	"ghp_",
	"github_pat_",
}

func checkPureCoreSource(fset *token.FileSet, filename string, src any) ([]string, error) {
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil, err
	}

	var violations []string
	for _, imp := range file.Imports {
		importPath, unqErr := strconv.Unquote(imp.Path.Value)
		if unqErr != nil {
			continue
		}
		if strings.HasPrefix(importPath, forbiddenProviderImportPrefix) {
			pos := fset.Position(imp.Pos())
			violations = append(violations, pos.String()+": forbidden forge provider import "+importPath)
		}
	}

	ast.Inspect(file, func(n ast.Node) bool {
		if _, isImport := n.(*ast.ImportSpec); isImport {
			return false
		}
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		val, unqErr := strconv.Unquote(lit.Value)
		if unqErr != nil {
			return true
		}
		lower := strings.ToLower(val)
		for _, forbidden := range forbiddenProviderLiterals {
			if strings.Contains(lower, forbidden) {
				pos := fset.Position(lit.Pos())
				violations = append(violations, pos.String()+": forbidden provider literal "+strconv.Quote(forbidden)+" in "+lit.Value)
			}
		}
		return true
	})

	return violations, nil
}

func TestPureCoreASTGuard(t *testing.T) {
	repoRoot := filepath.Join("..", "..")
	fset := token.NewFileSet()

	var allViolations []string
	scannedFiles := 0

	for _, pkgDir := range corePackages {
		absDir := filepath.Join(repoRoot, pkgDir)
		entries, err := os.ReadDir(absDir)
		if err != nil {
			t.Fatalf("read core package %s: %v", pkgDir, err)
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			fullPath := filepath.Join(absDir, name)
			info, statErr := entry.Info()
			if statErr != nil || !info.Mode().IsRegular() {
				continue
			}
			relPath := filepath.ToSlash(filepath.Join(pkgDir, name))
			src, readErr := os.ReadFile(fullPath)
			if readErr != nil && !os.IsNotExist(readErr) && readErr != fs.ErrNotExist {
				t.Fatalf("read %s: %v", relPath, readErr)
			}
			violations, parseErr := checkPureCoreSource(fset, relPath, src)
			if parseErr != nil {
				t.Fatalf("parse %s: %v", relPath, parseErr)
			}
			scannedFiles++
			allViolations = append(allViolations, violations...)
		}
	}

	if scannedFiles == 0 {
		t.Fatal("AST guard scanned 0 core Go files")
	}
	if len(allViolations) > 0 {
		t.Fatalf("Pure Core AST guard found %d violation(s):\n%s", len(allViolations), strings.Join(allViolations, "\n"))
	}
}

func TestPureCoreASTGuardDetectsViolations(t *testing.T) {
	t.Run("catches forbidden provider import", func(t *testing.T) {
		src := `package sample

import (
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge/github"
)

var _ = github.NewProvider
`
		violations, err := checkPureCoreSource(token.NewFileSet(), "synthetic_import.go", src)
		if err != nil {
			t.Fatalf("parse synthetic source: %v", err)
		}
		if len(violations) != 1 || !strings.Contains(violations[0], "forbidden forge provider import") {
			t.Fatalf("expected 1 forbidden import violation, got %v", violations)
		}
	})

	t.Run("catches forbidden provider string literals", func(t *testing.T) {
		for _, literal := range forbiddenProviderLiterals {
			src := "package sample\nconst x = \"https://" + literal + "/path\"\n"
			violations, err := checkPureCoreSource(token.NewFileSet(), "synthetic_lit.go", src)
			if err != nil {
				t.Fatalf("parse synthetic source for %q: %v", literal, err)
			}
			if len(violations) == 0 {
				t.Fatalf("expected violation for forbidden literal %q, got none", literal)
			}
		}
	})

	t.Run("allows clean core imports and strings", func(t *testing.T) {
		src := `package sample

import (
	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
)

const msg = "provider-agnostic core message"
var _ = config.Load
var _ = forge.NewRegistry
`
		violations, err := checkPureCoreSource(token.NewFileSet(), "synthetic_clean.go", src)
		if err != nil {
			t.Fatalf("parse clean synthetic source: %v", err)
		}
		if len(violations) != 0 {
			t.Fatalf("expected 0 violations for clean core source, got %v", violations)
		}
	})
}
