package archtest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Static rules that come from defects or from decisions that are easy to break by accident. Each rule
// looks at production code only (no _test.go files) and names the few places allowed to break it.

// goroutineOwners lists every file that may start a goroutine, with who stops it. A new entry is a
// decision: the request path starts none (D-43).
var goroutineOwners = map[string]string{
	"internal/server/server.go":        "listeners, stopped by Shutdown",
	"internal/telemetry/requestlog.go": "log writer and compression, stopped by Close",
	"internal/journal/journal.go":      "journal writer, stopped by Close",
}

// removeOwners lists every file that may delete files, with how it knows a name is its own. Deleting by a
// loose name pattern removed or overwrote the wrong files (BUG-91, BUG-95); a new entry is a decision.
var removeOwners = map[string]string{
	"internal/telemetry/requestlog.go": "request log days: dayOf checks the whole date; part and claim files it made",
	"internal/journal/journal.go":      "journal segments: the hour suffix is parsed as a time before removal",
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

// providerNameAllowed lists files outside internal/provider that may spell a provider's name, with why.
var providerNameAllowed = map[string]string{
	"internal/dispatch/dispatch.go": "X-Opencode-Session is the OpenCode client's conversation header, read from clients",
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
	moneyIdents := moneyConstNames(f)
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
			case "os.Remove", "os.RemoveAll":
				if internal && removeOwners[rel] == "" {
					add(v, name+" outside a registered owner: deletion belongs to the package that made the file and parses its name (BUG-91, BUG-95)")
				}
			case "json.NewDecoder":
				if rel != "internal/jsonscan/strict.go" {
					add(v, "json.NewDecoder outside jsonscan: use jsonscan.DecodeStrict, which refuses unknown fields and trailing data (BUG-80, BUG-89)")
				}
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
			// The key format has one owner (auth.Generate, auth.Who): a second copy drifts (BUG-38, R12).
			if s, ok := unquote(v); ok && !strings.HasPrefix(rel, "internal/auth/") &&
				(strings.HasPrefix(s, "sk-") || strings.Contains(s, `"sk-`) || strings.Contains(s, "`sk-")) {
				add(v, "the key format outside internal/auth")
			}
			if s, ok := unquote(v); ok && !strings.HasPrefix(rel, "internal/provider/") && providerNameAllowed[rel] == "" {
				if name := providerIn(s); name != "" {
					add(v, "provider name "+strconv.Quote(name)+" in Go: put the difference in internal/provider/profiles/"+name+".json")
				}
			}
		case *ast.FuncDecl:
			// A statement that changes money or leases must run inside the closure passed to s.locked or
			// s.audited: two statements locking in different orders deadlock (BUG-38, R12).
			if strings.HasPrefix(rel, "internal/store/") && v.Body != nil && hasUnlockedMoneySQL(v.Body, moneyIdents) {
				add(v, "a money statement outside s.locked or s.audited")
			}
		case *ast.AssignStmt:
			// Upstream error text reaches the client only through sanitize (BUG-14: three paths had skipped it).
			if strings.HasPrefix(rel, "internal/proxy/") {
				for i, l := range v.Lhs {
					if sel, ok := l.(*ast.SelectorExpr); ok && sel.Sel.Name == "Message" && i < len(v.Rhs) {
						if c, ok := v.Rhs[i].(*ast.CallExpr); !ok || !isIdent(c.Fun, "sanitize") {
							add(v, "an error message set without sanitize in internal/proxy (BUG-14)")
						}
					}
				}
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

// profileStems are the provider names taken from the profile files (the part before the first "-").
// A provider difference written as a Go branch on such a name escapes the profile's tests and the
// owner's config (skill rule: provider differences are profile JSON).
var profileStems = func() map[string]string {
	out := map[string]string{}
	files, _ := filepath.Glob("../provider/profiles/*.json")
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".json")
		stem, _, _ := strings.Cut(name, "-")
		out[stem] = name
	}
	return out
}()

func providerIn(s string) string {
	low := strings.NewReplacer(" ", "", "-", "", "_", "").Replace(strings.ToLower(s))
	for stem, name := range profileStems {
		if strings.Contains(low, stem) {
			return name
		}
	}
	return ""
}

func unquote(v *ast.BasicLit) (string, bool) {
	if v.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(v.Value)
	return s, err == nil
}

// isMoneySQL reports whether a string literal holds SQL that writes accounts or leases (whitespace normalised, R12).
func isMoneySQL(s string) bool {
	q := strings.Join(strings.Fields(strings.ToUpper(s)), " ")
	if !strings.Contains(q, "UPDATE") && !strings.Contains(q, "INSERT") && !strings.Contains(q, "DELETE") {
		return false
	}
	for _, w := range []string{"UPDATE ACCOUNTS", "UPDATE LEASES", "INTO LEASES", "FROM LEASES WHERE", "DELETE FROM LEASES"} {
		if strings.Contains(q, w) {
			return true
		}
	}
	return false
}

// moneyConstNames collects const/var identifiers in f initialised to a money-writing SQL literal (R12).
func moneyConstNames(f *ast.File) map[string]bool {
	out := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range vs.Names {
			if i >= len(vs.Values) {
				break
			}
			if b, ok := vs.Values[i].(*ast.BasicLit); ok {
				if s, ok := unquote(b); ok && isMoneySQL(s) {
					out[name.Name] = true
				}
			}
		}
		return true
	})
	return out
}

// hasUnlockedMoneySQL reports whether body contains a money-writing SQL literal (or reference to a money SQL
// const/var) outside the closure passed to s.locked or s.audited (R12).
func hasUnlockedMoneySQL(body *ast.BlockStmt, moneyIdents map[string]bool) bool {
	found := false
	var walk func(n ast.Node)
	walk = func(n ast.Node) {
		if n == nil || found {
			return
		}
		ast.Inspect(n, func(x ast.Node) bool {
			if found {
				return false
			}
			switch v := x.(type) {
			case *ast.ValueSpec:
				// Declarations are checked at their use site via moneyIdents.
				return false
			case *ast.CallExpr:
				if sel, ok := v.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "locked" || sel.Sel.Name == "audited") {
					// Check non-closure arguments; the closure runs under the lock.
					for _, arg := range v.Args {
						if _, isFunc := arg.(*ast.FuncLit); !isFunc {
							walk(arg)
						}
					}
					return false
				}
			case *ast.BasicLit:
				if s, ok := unquote(v); ok && isMoneySQL(s) {
					found = true
					return false
				}
			case *ast.Ident:
				if moneyIdents[v.Name] {
					found = true
					return false
				}
			}
			return true
		})
	}
	walk(body)
	return found
}

func isIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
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
	if p.Name == "Command Code" {}
	_ = json.NewDecoder(r)
	os.Remove("x")
	chunk.Err.Message = up.Body
	chunk.Err.Message = sanitize(up.Body, u)
}`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "x.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := check(fset, "internal/proxy/x.go", f); len(got) != 13 {
		t.Fatalf("%d of 13 violations found: %v", len(got), got)
	}
	store := `package store
import "github.com/jackc/pgx/v5"
func (s *Store) bad() { s.pool.Exec(ctx, "UPDATE accounts SET held = 0") }
func (s *Store) good() { s.locked(ctx, nil, func(tx pgx.Tx) error { _, err := tx.Exec(ctx, "UPDATE accounts SET held = 0"); return err }) }`
	f, _ = parser.ParseFile(fset, "y.go", store, 0)
	if got := check(fset, "internal/store/y.go", f); len(got) != 1 || !strings.Contains(got[0].rule, "money statement") {
		t.Fatalf("store rules: %v", got)
	}
	if len(profileStems) < 3 {
		t.Fatalf("profile names not found: %v", profileStems)
	}
	f, _ = parser.ParseFile(fset, "p.go", "package provider\nvar _ = \"opencode\"\n", 0)
	if got := check(fset, "internal/provider/p.go", f); len(got) != 0 {
		t.Fatalf("the provider package may name providers: %v", got)
	}
	f, _ = parser.ParseFile(fset, "z.go", `package admin
import "github.com/jackc/pgx/v5/pgconn"`, 0)
	if got := check(fset, "internal/admin/z.go", f); len(got) != 1 || !strings.Contains(got[0].rule, "driver") {
		t.Fatalf("import rule: %v", got)
	}
}

// R12: static rules slipped past raw strings with sk-, odd whitespace in SQL, SQL in package consts, and an
// empty locked call before unlocked SQL. Each evasion must be caught.
func TestR12StaticRulesCatchEvasions(t *testing.T) {
	fset := token.NewFileSet()

	// 1. Raw string literal with sk-
	raw := "package p\nfunc f() { _ = `sk-raw` }\n"
	f, err := parser.ParseFile(fset, "raw.go", raw, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := check(fset, "internal/proxy/raw.go", f); len(got) != 1 || !strings.Contains(got[0].rule, "key format") {
		t.Fatalf("raw sk- string: %v", got)
	}

	// 2. Odd whitespace, 3. package const, 4. empty locked call before SQL; plus a valid const used inside locked.
	storeSrc := `package store
import "github.com/jackc/pgx/v5"
const qMoney = "UPDATE\n\taccounts SET held = 0"
const qOK = "UPDATE   accounts SET held = 0"
func (s *Store) badSpace() { s.pool.Exec(ctx, "UPDATE\n  accounts SET held = 0") }
func (s *Store) badConst() { s.pool.Exec(ctx, qMoney) }
func (s *Store) badAfterEmptyLock() {
	_ = s.locked(ctx, nil, func(tx pgx.Tx) error { return nil })
	s.pool.Exec(ctx, "UPDATE accounts SET held = 0")
}
func (s *Store) goodConstInsideLock() {
	_ = s.locked(ctx, nil, func(tx pgx.Tx) error { _, err := tx.Exec(ctx, qOK); return err })
}
`
	f, err = parser.ParseFile(fset, "s.go", storeSrc, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := check(fset, "internal/store/s.go", f)
	if len(got) != 3 {
		t.Fatalf("want 3 money-statement violations, got %d: %v", len(got), got)
	}
}
