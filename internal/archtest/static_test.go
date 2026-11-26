package archtest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// Static rules that come from defects or from decisions that are easy to break by accident. Each rule
// looks at production code only (no _test.go files) and names the few places allowed to break it.

// goroutineOwners lists every file that may start a goroutine, with who stops it. A new entry is a
// decision: the request path starts none (D-43, walkthroughs/concurrency.md).
var goroutineOwners = map[string]string{
	"internal/server/server.go":        "listeners, stopped by Shutdown",
	"internal/telemetry/requestlog.go": "log writer and compression, stopped by Close",
}

// timeNowAllowed lists files that may call time.Now directly: real socket deadlines must use real
// time, and the composition root creates the real clock.
var timeNowAllowed = map[string]string{
	"internal/clock/clock.go":       "the real clock",
	"internal/server/middleware.go": "body read deadline on the socket",
	"internal/server/body.go":       "body read deadline on the socket",
	"internal/proxy/relay.go":       "write deadline on the socket",
	"internal/proxy/nonstream.go":   "write deadline on the socket",
}

type finding struct {
	pos  string
	rule string
}

// check applies the rules to one parsed file.
func check(fset *token.FileSet, rel string, f *ast.File) []finding {
	var out []finding
	add := func(n ast.Node, rule string) { out = append(out, finding{fset.Position(n.Pos()).String(), rule}) }
	internal := strings.HasPrefix(rel, "internal/")
	ast.Inspect(f, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.GoStmt:
			if internal && goroutineOwners[rel] == "" {
				add(v, "goroutine without a registered owner")
			}
		case *ast.CallExpr:
			name := callName(v)
			switch name {
			case "time.Now", "time.Since":
				if internal && timeNowAllowed[rel] == "" {
					add(v, name+" outside the allowed files: use the injected clock")
				}
			case "time.After", "time.Tick":
				add(v, name+" in production code leaks its timer until it fires")
			case "http.Get", "http.Post", "http.Head":
				add(v, name+" uses the default client: no timeouts, environment proxy")
			case "fmt.Println", "fmt.Printf", "fmt.Print":
				if internal {
					add(v, name+" in a library package")
				}
			}
			if isLogging(name) {
				for _, a := range v.Args {
					ast.Inspect(a, func(x ast.Node) bool {
						if s, ok := x.(*ast.SelectorExpr); ok && s.Sel.Name == "APIKey" {
							add(x, "an API key in a formatting or logging call")
						}
						return true
					})
				}
			}
		case *ast.BasicLit:
			// The key format has one owner (auth.Generate, auth.Who): a second copy drifts (BUG-38).
			if v.Kind == token.STRING && strings.Contains(v.Value, `"sk-`) && !strings.HasPrefix(rel, "internal/auth/") {
				add(v, "the key format outside internal/auth")
			}
		case *ast.FuncDecl:
			// A statement that changes money or leases must run under the account lock (s.locked) or in an audited
			// transaction: two statements locking in different orders deadlock (BUG-38).
			if strings.HasPrefix(rel, "internal/store/") && v.Body != nil && changesMoney(v.Body) && !callsAny(v.Body, "locked", "audited") {
				add(v, "a money statement outside s.locked or s.audited")
			}
		case *ast.ImportSpec:
			// The database drivers are the store's business (D-58: information hiding).
			if p := strings.Trim(v.Path.Value, `"`); (strings.HasPrefix(p, "github.com/jackc/") || strings.HasPrefix(p, "github.com/redis/")) && !strings.HasPrefix(rel, "internal/store/") {
				add(v, "a database driver imported outside internal/store")
			}
		case *ast.SelectorExpr:
			switch {
			case exprName(v) == "http.DefaultClient" || exprName(v) == "http.DefaultTransport":
				add(v, exprName(v)+": no timeouts, environment proxy")
			case v.Sel.Name == "CodeClientTimeout" && strings.HasPrefix(rel, "internal/proxy/") &&
				rel != "internal/proxy/errors.go" && rel != "internal/proxy/relay.go":
				add(v, "client_timeout decided outside clientWriteError (BUG-16)")
			}
		}
		return true
	})
	return out
}

// changesMoney reports whether a function body holds SQL that writes accounts or leases.
func changesMoney(body *ast.BlockStmt) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if b, ok := n.(*ast.BasicLit); ok && b.Kind == token.STRING {
			q := strings.ToUpper(b.Value)
			for _, w := range []string{"UPDATE ACCOUNTS", "UPDATE LEASES", "INTO LEASES", "FROM LEASES WHERE", "DELETE FROM LEASES"} {
				if strings.Contains(q, w) && (strings.Contains(q, "UPDATE") || strings.Contains(q, "INSERT") || strings.Contains(q, "DELETE")) {
					found = true
				}
			}
		}
		return !found
	})
	return found
}

// callsAny reports whether a body calls a method with one of the names.
func callsAny(body *ast.BlockStmt, names ...string) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			if s, ok := c.Fun.(*ast.SelectorExpr); ok {
				for _, name := range names {
					if s.Sel.Name == name {
						found = true
					}
				}
			}
		}
		return !found
	})
	return found
}

func callName(c *ast.CallExpr) string {
	if s, ok := c.Fun.(*ast.SelectorExpr); ok {
		return exprName(s)
	}
	return ""
}

func exprName(s *ast.SelectorExpr) string {
	if x, ok := s.X.(*ast.Ident); ok {
		return x.Name + "." + s.Sel.Name
	}
	return ""
}

func isLogging(name string) bool {
	pkg, fn, _ := strings.Cut(name, ".")
	switch strings.ToLower(pkg) {
	case "slog", "log", "logger", "fmt":
		return true
	}
	return fn == "Errorf"
}

func TestStaticRules(t *testing.T) {
	root := "../.."
	files := 0
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			files++
			for _, x := range check(fset, filepath.ToSlash(rel), f) {
				t.Errorf("%s: %s", x.pos, x.rule)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if files < 20 {
		t.Fatalf("only %d files checked: the rules are not looking at the code", files)
	}
}

// The checker itself must see violations, or the test above proves nothing.
func TestStaticRulesFindViolations(t *testing.T) {
	src := `package p
func f() {
	go g()
	_ = time.Now()
	<-time.After(1)
	http.Get("x")
	_ = http.DefaultClient
	fmt.Println("x")
	slog.Info("x", "key", up.APIKey)
	_ = protocol.CodeClientTimeout
	_ = "sk-abc"
}`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "x.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := check(fset, "internal/proxy/x.go", f); len(got) != 9 {
		t.Fatalf("%d of 9 violations found: %v", len(got), got)
	}
	store := `package store
import "github.com/jackc/pgx/v5"
func (s *Store) bad() { s.pool.Exec(ctx, "UPDATE accounts SET held = 0") }
func (s *Store) good() { s.locked(ctx, nil, func(tx pgx.Tx) error { _, err := tx.Exec(ctx, "UPDATE accounts SET held = 0"); return err }) }`
	f, _ = parser.ParseFile(fset, "y.go", store, 0)
	if got := check(fset, "internal/store/y.go", f); len(got) != 1 || !strings.Contains(got[0].rule, "money statement") {
		t.Fatalf("store rules: %v", got)
	}
	f, _ = parser.ParseFile(fset, "z.go", `package admin
import "github.com/jackc/pgx/v5/pgconn"`, 0)
	if got := check(fset, "internal/admin/z.go", f); len(got) != 1 || !strings.Contains(got[0].rule, "driver") {
		t.Fatalf("import rule: %v", got)
	}
}
