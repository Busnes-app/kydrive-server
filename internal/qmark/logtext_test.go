package qmark

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestLogText(t *testing.T) {
	pg := &pgconn.PgError{Severity: "ERROR", Code: "22P02", Message: `invalid input syntax for type uuid: "a.person@example.test"`}
	const code = "PostgreSQL error (SQLSTATE 22P02)"
	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"PostgreSQL": {pg, code},
		"wrapped":    {fmt.Errorf("drive: %w", pg), code},
		"flattened":  {fmt.Errorf("drive: %v", pg), code},
		"joined":     {errors.Join(errors.New("first"), pg), code},
		"other":      {fmt.Errorf("open x: %w", os.ErrNotExist), "open x: file does not exist"},
		"none":       {nil, "<nil>"},
	} {
		if got := LogText(c.err); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// errName is an error by this module's naming: err, rerr, orgErr.
var errName = regexp.MustCompile(`^[a-z]*(err|Err)$`)

// audits reports a call that writes an audit row or its text.
func audits(fun ast.Expr) bool {
	name := ""
	switch f := fun.(type) {
	case *ast.Ident:
		name = f.Name
	case *ast.SelectorExpr:
		name = f.Sel.Name
	}
	return name == "LogAudit" || name == "auditBackup" || name == "AuditDetails"
}

// rawErrors finds the errors a log.Print, Printf or Println call in src prints, or an audit row
// keeps (audits, a value put into details), other than through LogText: a variable named as
// an error, or a call of an Error method.
func rawErrors(t *testing.T, name string, src any) (found []string) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, 0)
	if err != nil {
		t.Fatal(err)
	}
	selected := func(e ast.Expr, pkg, prefix string) bool {
		s, ok := e.(*ast.SelectorExpr)
		if !ok || !strings.HasPrefix(s.Sel.Name, prefix) {
			return false
		}
		id, ok := s.X.(*ast.Ident)
		return pkg == "" || ok && id.Name == pkg
	}
	printed := func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.BinaryExpr: // err == nil says only whether there is one
			return n.Op != token.EQL && n.Op != token.NEQ
		case *ast.CallExpr:
			if selected(n.Fun, "qmark", "LogText") {
				return false
			}
			if selected(n.Fun, "", "Error") && len(n.Args) == 0 {
				found = append(found, fset.Position(n.Pos()).String())
				return false
			}
		case *ast.Ident:
			if errName.MatchString(n.Name) {
				found = append(found, fset.Position(n.Pos()).String())
			}
		}
		return true
	}
	ast.Inspect(f, func(n ast.Node) bool {
		var kept []ast.Expr
		switch n := n.(type) {
		case *ast.CallExpr:
			if selected(n.Fun, "log", "Print") || audits(n.Fun) {
				kept = n.Args
			}
		case *ast.AssignStmt:
			if slices.ContainsFunc(n.Lhs, func(e ast.Expr) bool {
				i, ok := e.(*ast.IndexExpr)
				if !ok {
					return false
				}
				id, ok := i.X.(*ast.Ident)
				return ok && id.Name == "details"
			}) {
				kept = n.Rhs
			}
		}
		for _, a := range kept {
			ast.Inspect(a, printed)
		}
		return true
	})
	return found
}

// Every log line and audit row of the running server names its errors with LogText, so none can quote a value
// from the database. LogText leaves other errors as they are, so the rule needs no exceptions.
// An error under another name, or first put into a string, is not found. log.Fatal is a start or
// an operator's command that failed, and is left alone.
func TestLogLinesNameErrors(t *testing.T) {
	for _, src := range []string{`log.Printf("x: %v", err)`, `log.Print(orgErr)`, `log.Printf("x: %s", safe(err.Error()))`, `log.Println("x", res.Err.Error())`,
		`s.auditBackup(ctx, "x", "error="+err.Error())`, `st.Audit().LogAudit(ctx, &store.AuditRecord{Details: err.Error()})`, `AuditDetails(map[string]any{"error": err})`, `details["outcome"], details["error"] = "failure", err.Error()`} {
		if len(rawErrors(t, "x.go", "package x\nfunc f() { "+src+" }")) != 1 {
			t.Errorf("not found: %s", src)
		}
	}
	for _, src := range []string{`log.Printf("x: %s", qmark.LogText(err))`, `log.Printf("x: %s", safe(qmark.LogText(err)))`, `log.Printf("ok=%t", err == nil)`, `log.Fatal(err)`, `log.Print(res.Error)`, `out["error"] = err.Error()`,
		`s.auditBackup(ctx, "x", "error="+qmark.LogText(err))`, `details["error"] = qmark.LogText(err)`} {
		if got := rawErrors(t, "x.go", "package x\nfunc f() { "+src+" }"); got != nil {
			t.Errorf("found: %s", src)
		}
	}
	files := 0
	for _, root := range []string{"..", "../../cmd/server"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			files++
			for _, at := range rawErrors(t, path, nil) {
				t.Errorf("%s: a log line or audit row has an error itself; use qmark.LogText", at)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if files < 100 {
		t.Fatalf("read only %d files", files)
	}
}
