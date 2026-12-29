package main

import (
	"go/build"
	"strings"
	"testing"
)

// TestClientPureGoBoundary enforces that cmd/aota remains pure Go and never pulls in
// embedded web assets, server handlers, or SQLite/CGO packages.
func TestClientPureGoBoundary(t *testing.T) {
	forbidden := []string{
		"github.com/Ahua9527/AOTA/internal/web",
		"github.com/Ahua9527/AOTA/internal/server",
		"github.com/Ahua9527/AOTA/internal/store",
		"gorm.io/gorm",
		"gorm.io/driver/sqlite",
		"gorm.io/driver/postgres",
		"github.com/jackc/pgx/v5",
		"github.com/mattn/go-sqlite3",
	}

	ctx := build.Default
	ctx.CgoEnabled = false

	visited := map[string]bool{}
	var walk func(importPath string)
	walk = func(importPath string) {
		if visited[importPath] {
			return
		}
		visited[importPath] = true
		for _, bad := range forbidden {
			if importPath == bad || strings.HasPrefix(importPath, bad+"/") {
				t.Errorf("cmd/aota transitively imports forbidden server/CGO package %q", importPath)
			}
		}
		// Only recurse into module packages to keep the check fast and self-contained.
		if !strings.HasPrefix(importPath, "github.com/Ahua9527/AOTA") {
			return
		}
		pkg, err := ctx.Import(importPath, ".", 0)
		if err != nil {
			t.Fatalf("import %q with CGO_ENABLED=0: %v", importPath, err)
		}
		for _, imp := range pkg.Imports {
			walk(imp)
		}
	}

	walk("github.com/Ahua9527/AOTA/cmd/aota")
}
