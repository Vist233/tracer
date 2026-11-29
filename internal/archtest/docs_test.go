package archtest

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// docRefRe matches markdown file paths/names mentioned in comments, scripts, or SQL.
var docRefRe = regexp.MustCompile(`[A-Za-z0-9_./-]+\.md\b`)

// mdLinkRe matches markdown links [label](target).
var mdLinkRe = regexp.MustCompile(`\[[^\]]+\]\(([^)]+)\)`)

// removedDocStems are design-doc stems that live outside the repository and must not be named in code comments.
var removedDocStems = []string{
	"execution-plan",
	"step-3.1 brief",
	"step-4-accounts",
	"first-principles",
	"walkthroughs/",
	"master-plan",
	"module-design",
	"wire-contract",
}

// allowedGeneratedMD lists markdown filenames created at runtime by tools rather than tracked in the repository.
var allowedGeneratedMD = map[string]bool{
	"table.md": true,
}

func checkDeadDocRefs(root, rel, content string) []string {
	var out []string
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		for _, m := range docRefRe.FindAllString(line, -1) {
			if allowedGeneratedMD[m] {
				continue
			}
			// Check relative to repo root and relative to the file's directory.
			if fileExists(filepath.Join(root, m)) || fileExists(filepath.Join(root, filepath.Dir(rel), m)) {
				continue
			}
			out = append(out, rel+":"+itoa(i+1)+": dead doc reference "+m)
		}
		for _, stem := range removedDocStems {
			if strings.Contains(line, stem) {
				out = append(out, rel+":"+itoa(i+1)+": reference to removed design doc "+stem)
			}
		}
	}
	return out
}

func checkMarkdownLinks(root, rel, content string) []string {
	var out []string
	baseDir := filepath.Dir(filepath.Join(root, rel))
	for i, line := range strings.Split(content, "\n") {
		for _, sub := range mdLinkRe.FindAllStringSubmatch(line, -1) {
			target := strings.TrimSpace(sub[1])
			if target == "" || strings.HasPrefix(target, "#") ||
				strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") ||
				strings.HasPrefix(target, "mailto:") {
				continue
			}
			pathPart, _, _ := strings.Cut(target, "#")
			if pathPart == "" {
				continue
			}
			full := filepath.Join(baseDir, pathPart)
			if !fileExists(full) {
				out = append(out, rel+":"+itoa(i+1)+": broken link "+target)
			}
		}
	}
	return out
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// TestNoDeadDocReferences ensures tracked code, scripts and SQL never reference design documents that are not
// in the repository.
func TestNoDeadDocReferences(t *testing.T) {
	root := "../.."
	checked := 0
	for _, dir := range []string{"cmd", "internal", "scripts", "tools", ".github"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			ext := filepath.Ext(path)
			switch ext {
			case ".go", ".sql", ".sh", ".yml", ".yaml":
			default:
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			if rel == "internal/archtest/docs_test.go" {
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			checked++
			for _, v := range checkDeadDocRefs(root, rel, string(b)) {
				t.Error(v)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if b, err := os.ReadFile(filepath.Join(root, "Makefile")); err == nil {
		checked++
		for _, v := range checkDeadDocRefs(root, "Makefile", string(b)) {
			t.Error(v)
		}
	}
	if checked < 50 {
		t.Fatalf("only %d files checked", checked)
	}
}

// TestMarkdownLinksExist ensures every relative link in shipped Markdown files resolves to an existing file.
func TestMarkdownLinksExist(t *testing.T) {
	root := "../.."
	docs := []string{"README.md", "README.zh-CN.md", "DEPLOY.md", "docs/API.md", "tools/mockllm/README.md"}
	for _, rel := range docs {
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		for _, v := range checkMarkdownLinks(root, rel, string(b)) {
			t.Error(v)
		}
	}
}

// TestDocReferenceCheckersCatchViolations proves both checkers catch real broken references.
func TestDocReferenceCheckersCatchViolations(t *testing.T) {
	root := "../.."
	if got := checkDeadDocRefs(root, "internal/x/x.go", "// see design.md and execution-plan 1.3\n"); len(got) != 2 {
		t.Fatalf("want 2 dead doc findings, got %v", got)
	}
	if got := checkDeadDocRefs(root, "tools/loadgen/x.go", `os.ReadFile("table.md")`+"\n// see README.md\n"); len(got) != 0 {
		t.Fatalf("unexpected findings on valid refs: %v", got)
	}
	if got := checkMarkdownLinks(root, "README.md", "[bad](does-not-exist.md) [ok](DEPLOY.md) [ext](https://example.com) [anc](#top)"); len(got) != 1 {
		t.Fatalf("want 1 broken link finding, got %v", got)
	}
}
