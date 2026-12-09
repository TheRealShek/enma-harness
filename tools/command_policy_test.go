package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAnalyzeCommand(t *testing.T) {
	root := t.TempDir()
	if err := os.Symlink(root, filepath.Join(root, "back")); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		command  string
		decision Decision
		remember bool
	}{
		{"pwd", Allow, false},
		{"! pwd", Ask, false},
		{"! go test ./...", Ask, false},
		{"cat 'note.txt'", Allow, false},
		{"ls -la", Allow, false},
		{"ls -R", Allow, false},
		{"ls --recursive", Allow, false},
		{"rg --files -g '*_test.go'", Allow, false},
		{"rg --files --glob '*.go'", Allow, false},
		{"rg --files --glob='*.go'", Allow, false},
		{"rg --files -g'*.go'", Allow, false},
		{"rg -- -pattern", Allow, false},
		{"rg --files -g", Ask, false},
		{"rg --files -g --pre", Ask, false},
		{"rg --files -g-foo", Ask, false},
		{"rg --files --glob=", Ask, false},
		{"rg --files --glob=-foo", Ask, false},
		{"printf '%s' text", Allow, false},
		{"printf '%s\\n' text", Allow, false},
		{"printf -v 'x[$(printf POLICY_BYPASS >&2)]' hi", Ask, false},
		{"printf '%n' 'x[$(touch marker)]'", Ask, false},
		{"printf -- -v harmless", Ask, false},
		{"git status --short", Ask, true},
		{"go test -race ./...", Ask, true},
		{"go test -exec=evil ./...", Ask, false},
		{"go test ./... -args -custom", Ask, false},
		{"git -c alias.x='!rm -rf .' x", Ask, false},
		{"rm note.txt", Ask, false},
		{"rm -rf build", Ask, false},
		{"rm -rf .", Deny, false},
		{"rm -r -- /workspace", Deny, false},
		{"rm -rf back", Deny, false},
		{"rm -rf /", Deny, false},
		{"X=1 rm -rf /workspace", Deny, false},
		{"X=1 rm -rf .", Deny, false},
		{"X=1 sudo true", Deny, false},
		{"X=1 go test ./...", Ask, false},
		{"git reset --hard", Ask, false},
		{"echo $(rm -rf .)", Deny, false},
		{"echo hi && sudo true", Deny, false},
		{"go test ./... && rm file", Ask, false},
		{"go test ./... > result.txt", Ask, false},
		{"env go test ./...", Ask, false},
		{"go test \"$PACKAGE\"", Ask, false},
		{"cat .env", Deny, false},
		{"cat -- .env.local", Deny, false},
		{"printf hi > .env.new", Deny, false},
		{"rg --pre evil hi", Ask, false},
		{"sort -o result.txt source.txt", Ask, false},
		{"uniq -c source.txt", Allow, false},
		{"uniq -", Allow, false},
		{"uniq -- -source.txt", Allow, false},
		{"uniq source.txt result.txt", Ask, false},
		{"uniq - result.txt", Ask, false},
		{"uniq -- -source.txt -result.txt", Ask, false},
		{"uniq source.txt -c result.txt", Ask, false},
		{"uniq -f 1 source.txt", Ask, false},
		{"./ls", Ask, false},
		{"for f in *; do echo $f; done", Ask, false},
		{"echo $(pwd)", Ask, false},
		{"echo hi &", Ask, false},
		{"echo '", Deny, false},
		{"# only a comment", Deny, false},
	}

	for _, tc := range cases {
		t.Run(tc.command, func(t *testing.T) {
			req := analyzeCommand(tc.command, root, root, false)
			if req.Decision != tc.decision || (req.grantKey != "") != tc.remember {
				t.Fatalf("decision=%s remember=%v reason=%s", req.Decision, req.grantKey != "", req.Reason)
			}
		})
	}

	if req := analyzeCommand("pwd", root, root, true); req.Decision != Ask || req.grantKey != "" {
		t.Fatalf("tainted request should require fresh approval: %+v", req)
	}
}

func TestParseSimpleCommandDiagnostics(t *testing.T) {
	for command, hint := range map[string]string{
		"go test ./... 2>&1":             `remove redirect "2>&1"`,
		"cd /workspace && go test ./...": `"cd ... &&" prefix`,
		"go test ./... | head":           `operator "|"`,
		"go test $PACKAGE":               "without shell expansions",
		"GOFLAGS=-v go test ./...":       "remove shell assignments",
		"! pwd":                          `shell negation "!"`,
	} {
		t.Run(command, func(t *testing.T) {
			if args, err := ParseSimpleCommand(command); args != nil || err == nil || !strings.Contains(err.Error(), hint) {
				t.Fatalf("got (%v, %v), want a diagnostic containing %q", args, err, hint)
			}
		})
	}
}

func TestCommandDirectoryRejectsEscape(t *testing.T) {
	root := t.TempDir()

	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}

	for _, dir := range []string{"..", outside, "escape"} {
		if _, _, err := commandDirectory(root, dir); err == nil {
			t.Fatalf("directory escape accepted: %s", dir)
		}
	}
}
