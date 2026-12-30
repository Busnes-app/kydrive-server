package drive_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Whatever rests on the administrator role and changes something asks for a confirmation on a
// multi-tenant drive (confirmed), or doesn't exist there (singleTenant). A new use of the role that
// does neither fails here, whatever route it gets, unless it only reads and is listed.
func TestAdministratorChangesAskForConfirmation(t *testing.T) {
	t.Parallel()
	reads := map[string]bool{"Workspaces": true, "Grants": true, "Events": true, "DeletedWorkspaces": true, "StaffPublicLinks": true, "StaffPublicLink": true, "Strikes": true,
		"StaffVaultReleases": true, "VaultReleaseSubject": true}
	role := map[string]bool{"admin": true, "adminIn": true, "staffTarget": true, "staffOrg": true} // the others call the first
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	guarded := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || role[fn.Name.Name] {
				continue
			}
			asks, guards := false, false
			ast.Inspect(fn, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.Ident:
					asks = asks || role[n.Name]
				case *ast.SelectorExpr:
					guards = guards || n.Sel.Name == "confirmed" || n.Sel.Name == "singleTenant"
				}
				return true
			})
			switch {
			case asks && guards:
				guarded++
			case asks && !reads[fn.Name.Name]:
				t.Errorf("%s: %s rests on the administrator role without confirmed or singleTenant", name, fn.Name.Name)
			}
			if !asks {
				continue
			}
			delete(reads, fn.Name.Name)
		}
	}
	if len(reads) != 0 || guarded < 10 {
		t.Errorf("%d guarded; no longer resting on the role: %v", guarded, reads)
	}
}
