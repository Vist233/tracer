package archtest

import (
	"bufio"
	"bytes"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"testing"
)

const module = "github.com/Vist233/tracer"

// allowed lists, for every internal package, the internal packages it may import.
// cmd/* may import anything internal. Packages missing from this table fail the test.
var allowed = map[string][]string{
	// leaves
	"clock":     nil,
	"jsonscan":  nil,
	"config":    {"jsonscan"},
	"protocol":  {"jsonscan"},
	"provider":  {"protocol", "jsonscan"},
	"capacity":  nil,
	"route":     nil,
	"telemetry": nil,
	"archtest":  nil,
	// the shared record wraps protocol's parsed request
	"reqctx":   {"protocol", "jsonscan"},
	"pipeline": {"reqctx", "protocol", "telemetry", "clock"},
	"server":   {"reqctx", "protocol", "telemetry", "clock", "config"},
	// request-path stages: never each other
	"auth":   stageDeps,
	"budget": {"reqctx", "protocol", "telemetry", "clock"},
	"parse":  stageDeps,
	"proxy":  stageDeps,
	// the one place that joins placement: what can take it, how it is spelled, how it is sent
	"dispatch": {"reqctx", "protocol", "telemetry", "clock", "provider", "capacity", "route", "proxy"},
	// background and side modules (D-58: store implements budget's port; admin writes through store)
	"observe": {"reqctx", "protocol", "telemetry", "clock"},
	"journal": {"telemetry"},
	"store":   {"budget"},
	"admin":   {"store", "auth", "reqctx", "jsonscan"},
}

var stageDeps = []string{"reqctx", "protocol", "telemetry", "clock"}

// thirdParty is the complete list of allowed non-standard-library module prefixes (D-32).
var thirdParty = []string{"github.com/jackc/pgx/", "github.com/jackc/puddle/", "github.com/redis/go-redis/"}

// violations checks an import graph (package → its direct imports, full import paths).
func violations(graph map[string][]string) []string {
	var out []string
	for pkg, imports := range graph {
		rel, internal := strings.CutPrefix(pkg, module+"/internal/")
		isCmd := strings.HasPrefix(pkg, module+"/cmd/")
		var ok map[string]bool
		if internal {
			name := strings.SplitN(rel, "/", 2)[0]
			deps, known := allowed[name]
			if !known {
				out = append(out, fmt.Sprintf("%s: package not in the archtest rule table", pkg))
				continue
			}
			ok = map[string]bool{name: true}
			for _, d := range deps {
				ok[d] = true
			}
		}
		for _, imp := range imports {
			if dep, isInternal := strings.CutPrefix(imp, module+"/internal/"); isInternal {
				dep = strings.SplitN(dep, "/", 2)[0]
				if internal && !ok[dep] {
					out = append(out, fmt.Sprintf("%s imports internal/%s: forbidden edge", pkg, dep))
				}
				continue
			}
			if strings.HasPrefix(imp, module+"/") {
				if !isCmd {
					out = append(out, fmt.Sprintf("%s imports %s: only cmd/* may import outside internal/", pkg, imp))
				}
				continue
			}
			if !isStdlib(imp) && !hasAllowedPrefix(imp) {
				out = append(out, fmt.Sprintf("%s imports %s: third-party module not allowed (D-32)", pkg, imp))
			}
		}
	}
	sort.Strings(out)
	return out
}

func isStdlib(path string) bool {
	first := strings.SplitN(path, "/", 2)[0]
	return !strings.Contains(first, ".")
}

func hasAllowedPrefix(path string) bool {
	for _, p := range thirdParty {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

// TestImportRules runs the rules on the real module, test imports included.
func TestImportRules(t *testing.T) {
	cmd := exec.Command("go", "list", "-f",
		`{{.ImportPath}} {{join .Imports " "}} {{join .TestImports " "}} {{join .XTestImports " "}}`,
		module+"/...")
	cmd.Dir = "../.."
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, stderr.String())
	}
	graph := map[string][]string{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) > 0 {
			graph[f[0]] = f[1:]
		}
	}
	if len(graph) == 0 {
		t.Fatal("go list returned no packages")
	}
	for _, v := range violations(graph) {
		t.Error(v)
	}
}

// TestRulesCatchViolations proves the checker itself rejects each kind of bad edge.
func TestRulesCatchViolations(t *testing.T) {
	m := module + "/internal/"
	graph := map[string][]string{
		m + "proxy":         {m + "parse"},                       // stage imports stage
		m + "clock":         {m + "config"},                      // leaf imports internal
		m + "mystery":       nil,                                 // unknown package
		m + "server":        {"github.com/gin-gonic/gin"},        // banned third party
		m + "store":         {"github.com/jackc/pgx/v5/pgxpool"}, // allowed
		m + "pipeline":      {m + "reqctx", "net/http"},          // allowed
		module + "/cmd/x":   {m + "proxy", m + "parse"},          // cmd may import anything
		m + "auth/internal": {m + "reqctx"},                      // subpackage uses parent's rules
	}
	got := violations(graph)
	want := []string{
		m + "clock imports internal/config: forbidden edge",
		m + "mystery: package not in the archtest rule table",
		m + "proxy imports internal/parse: forbidden edge",
		m + "server imports github.com/gin-gonic/gin: third-party module not allowed (D-32)",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestMakefileParses guards BUG-6: an edit once broke the Makefile and the failure was hidden.
// A dry run of every target must succeed.
func TestMakefileParses(t *testing.T) {
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("make not installed")
	}
	cmd := exec.Command("make", "-n", "quick", "check", "release", "test", "race", "linux", "bench", "corpus", "fuzz", "full", "it", "e2e", "stress", "stress-money", "docker-test", "docker-stress", "deploy-test", "live", "live-load", "load")
	cmd.Dir = "../.."
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("make -n failed: %v\n%s", err, out)
	}
}

// The journal is a side branch: no internal package may import it (observe sees it through its own Journal
// interface; only cmd/* wires it in), so it can never sit on the request path.
func TestJournalIsASideBranch(t *testing.T) {
	for pkg, deps := range allowed {
		for _, d := range deps {
			if d == "journal" {
				t.Errorf("internal/%s may import internal/journal: only cmd/* may", pkg)
			}
		}
	}
}
