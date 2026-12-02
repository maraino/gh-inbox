package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// runRules runs "gh inbox rules" with the rules file at path.
func runRules(t *testing.T, path string, change func(*env), args ...string) result {
	t.Helper()
	return runEnv(t, newFakeInbox(), t.TempDir(), change, append([]string{"rules", "--rules-file", path}, args...)...)
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

const commentedRules = `# My rules.
settings:
  links: true # keep this

rules:
  # Finished work.
  - name: merged
    filters:
      state: [merged, closed]

  # Bots.
  - name: bots
    action: read
    filters:
      author: dependabot
      older-than: 7d
`

func TestRulesPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rules.yml")
	got := runRules(t, path, func(*env) {}, "path")
	if got.err != nil || got.stdout != path+"\n" {
		t.Errorf("path = %q, %v", got.stdout, got.err)
	}
	if !strings.Contains(got.stderr, "doesn't exist yet") {
		t.Errorf("stderr doesn't say it doesn't exist: %q", got.stderr)
	}
	// The default file.
	got = runEnv(t, newFakeInbox(), t.TempDir(), func(e *env) {
		e.rulesPath = func() (string, error) { return "/config/rules.yml", nil }
	}, "rules", "path")
	if got.stdout != "/config/rules.yml\n" {
		t.Errorf("default path = %q", got.stdout)
	}
}

func TestRulesList(t *testing.T) {
	got := runRules(t, writeRules(t, commentedRules), func(*env) {}, "list")
	if got.err != nil {
		t.Fatal(got.err)
	}
	want := "NAME    ACTION  FILTERS\n" +
		"merged  done    --state merged,closed\n" +
		"bots    read    --author dependabot --older-than 7d\n"
	if got.stdout != want {
		t.Errorf("stdout =\n%s\nwant\n%s", got.stdout, want)
	}

	for name, content := range map[string]string{
		"no rules":  "settings:\n  links: true\n",
		"empty":     "",
		"null list": "rules:\n",
	} {
		got := runRules(t, writeRules(t, content), func(*env) {}, "list")
		if got.err != nil || got.stdout != "" || !strings.Contains(got.stderr, "No rules") {
			t.Errorf("%s: stdout = %q, stderr = %q, err = %v", name, got.stdout, got.stderr, got.err)
		}
	}

	missing := filepath.Join(t.TempDir(), "rules.yml")
	if got := runRules(t, missing, func(*env) {}, "list"); got.err == nil || !strings.Contains(got.err.Error(), "no rules file") {
		t.Errorf("missing file: error = %v", got.err)
	}
	broken := writeRules(t, "rules:\n  - name: x\n    filters:\n      color: red\n")
	if got := runRules(t, broken, func(*env) {}, "list"); got.err == nil || !strings.Contains(got.err.Error(), "rules edit") {
		t.Errorf("broken file: error = %v, want it to point to rules edit", got.err)
	}
}

// botsRule is the last rule of commentedRules, without its comment.
const botsRule = `  - name: bots
    action: read
    filters:
      author: dependabot
      older-than: 7d
`

// withBots returns commentedRules with its bots rule replaced by rule.
func withBots(rule string) string {
	return strings.Replace(commentedRules, botsRule, rule, 1)
}

func TestRulesCreate(t *testing.T) {
	path := writeRules(t, commentedRules)
	got := runRules(t, path, func(*env) {}, "create", "reviews",
		"--type", "pr", "--reason", "review_requested", "--review-requested", "@me,acme/backend",
		"--unread", "--older-than", "36h", "--newer-than", "2w")
	if got.err != nil {
		t.Fatal(got.err)
	}
	if want := "Created the rule \"reviews\": done --type pr --reason review_requested --unread --older-than 36h --newer-than 2w --review-requested @me,acme/backend\n"; got.stdout != want {
		t.Errorf("stdout = %q, want %q", got.stdout, want)
	}
	// The rest of the file is as it was, and the new rule is separated as
	// the others are; the ages are saved as they were typed.
	want := commentedRules + `
  - name: reviews
    filters:
      type: pr
      reason: review_requested
      unread: true
      older-than: 36h
      newer-than: 2w
      review-requested: ['@me', acme/backend]
`
	if got := readFile(t, path); got != want {
		t.Errorf("file =\n%s\nwant\n%s", got, want)
	}

	// The add alias works, and makes the file.
	fresh := filepath.Join(t.TempDir(), "dir", "rules.yml")
	if got := runRules(t, fresh, func(*env) {}, "add", "ci", "--type", "ci", "--action", "read"); got.err != nil {
		t.Fatal(got.err)
	}
	if want := "rules:\n  - name: ci\n    action: read\n    filters:\n      type: ci\n"; readFile(t, fresh) != want {
		t.Errorf("new file =\n%s\nwant\n%s", readFile(t, fresh), want)
	}

	// Files without rules get their first one under "rules:", after its
	// comments, or under a new "rules:".
	for _, tt := range []struct{ content, want string }{
		{rulesTemplate, rulesTemplate + "  - name: ci\n    filters:\n      type: ci\n"},
		{"rules: []\n", "rules:\n  - name: ci\n    filters:\n      type: ci\n"},
		{"settings:\n  links: true", "settings:\n  links: true\n\nrules:\n  - name: ci\n    filters:\n      type: ci\n"},
	} {
		path := writeRules(t, tt.content)
		if got := runRules(t, path, func(*env) {}, "create", "ci", "--type", "ci"); got.err != nil {
			t.Fatal(got.err)
		}
		if got := readFile(t, path); got != tt.want {
			t.Errorf("file =\n%s\nwant\n%s", got, tt.want)
		}
	}

	// A file without blank lines between its rules gets none.
	path = writeRules(t, "rules:\n  - name: a\n    filters:\n      type: ci\n  - name: b\n    filters:\n      type: pr\n")
	if got := runRules(t, path, func(*env) {}, "create", "c", "--type", "release"); got.err != nil {
		t.Fatal(got.err)
	}
	if got, want := readFile(t, path), "rules:\n  - name: a\n    filters:\n      type: ci\n  - name: b\n    filters:\n      type: pr\n  - name: c\n    filters:\n      type: release\n"; got != want {
		t.Errorf("file =\n%s\nwant\n%s", got, want)
	}
}

func TestRulesEdit(t *testing.T) {
	tests := []struct {
		name     string
		content  string
		args     []string
		want     string
		wantFile string
	}{
		{
			name: "a filter replaces the rule's, and others are added",
			args: []string{"bots", "--author", "renovate", "--type", "pr"},
			want: `"bots": read --author renovate --older-than 7d --type pr`,
			wantFile: withBots(`  - name: bots
    action: read
    filters:
      author: renovate
      older-than: 7d
      type: pr
`),
		},
		{
			name:    "one of a pair replaces the other",
			content: withBots("  - name: bots\n    filters:\n      unread: true\n      draft: true\n"),
			args:    []string{"bots", "--read", "--not-draft"},
			want:    `"bots": done --read --not-draft`,
			wantFile: withBots(`  - name: bots
    filters:
      read: true
      not-draft: true
`),
		},
		{
			name: "unset, action and rename",
			args: []string{"bots", "--unset", "older-than", "--action", "unsubscribe", "--name", "dependabot"},
			want: `"dependabot": unsubscribe --author dependabot`,
			wantFile: withBots(`  - name: dependabot
    action: unsubscribe
    filters:
      author: dependabot
`),
		},
		{
			name:     "a new action goes under the name",
			args:     []string{"merged", "--action", "read"},
			want:     `"merged": read --state merged,closed`,
			wantFile: strings.Replace(commentedRules, "  - name: merged\n", "  - name: merged\n    action: read\n", 1),
		},
		{
			name:     "a boolean filter turned off",
			content:  withBots("  - name: bots\n    filters:\n      author: x\n      unread: true\n"),
			args:     []string{"bots", "--unread=false"},
			want:     `"bots": done --author x`,
			wantFile: withBots("  - name: bots\n    filters:\n      author: x\n"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := tt.content
			if content == "" {
				content = commentedRules
			}
			path := writeRules(t, content)
			got := runRules(t, path, func(*env) {}, append([]string{"edit"}, tt.args...)...)
			if got.err != nil {
				t.Fatal(got.err)
			}
			if want := "Changed the rule " + tt.want + "\n"; got.stdout != want {
				t.Errorf("stdout = %q, want %q", got.stdout, want)
			}
			if got := readFile(t, path); got != tt.wantFile {
				t.Errorf("file =\n%s\nwant\n%s", got, tt.wantFile)
			}
		})
	}
}

func TestRulesDelete(t *testing.T) {
	for _, tt := range []struct {
		name, rule, content, want string
	}{
		{
			name: "the first rule, with its comment",
			rule: "merged", content: commentedRules,
			want: strings.Replace(commentedRules, "  # Finished work.\n  - name: merged\n    filters:\n      state: [merged, closed]\n\n", "", 1),
		},
		{
			name: "the last rule, with the blank line before it",
			rule: "bots", content: commentedRules,
			want: strings.Replace(commentedRules, "\n  # Bots.\n"+botsRule, "", 1),
		},
		{
			name:    "a rule of a file without blank lines",
			rule:    "a",
			content: "rules:\n  - name: a\n    filters:\n      type: ci\n  - name: b\n    filters:\n      type: pr\n",
			want:    "rules:\n  - name: b\n    filters:\n      type: pr\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := writeRules(t, tt.content)
			if got := runRules(t, path, func(*env) {}, "delete", tt.rule); got.err != nil {
				t.Fatal(got.err)
			}
			if got := readFile(t, path); got != tt.want {
				t.Errorf("file =\n%s\nwant\n%s", got, tt.want)
			}
		})
	}

	got := runRules(t, writeRules(t, commentedRules), func(*env) {}, "delete", "merged")
	if want := "Deleted the rule \"merged\": done --state merged,closed\n"; got.stdout != want {
		t.Errorf("stdout = %q, want %q", got.stdout, want)
	}
}

func TestRulesErrors(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"create: name taken", []string{"create", "merged", "--type", "pr"}, "already a rule named"},
		{"create: no filters", []string{"create", "all"}, "no filters"},
		{"create: invalid value", []string{"create", "x", "--state", "bogus"}, "not saved"},
		{"create: invalid action", []string{"create", "x", "--type", "pr", "--action", "delete"}, "not saved"},
		{"create: invalid age", []string{"create", "x", "--older-than", "soon"}, "invalid argument"},
		{"create: no name", []string{"create"}, "accepts 1 arg"},
		{"edit: unknown rule", []string{"edit", "nope", "--type", "pr"}, `no rule named "nope"`},
		{"edit: nothing to change", []string{"edit", "bots"}, "nothing to change"},
		{"edit: flags without a name", []string{"edit", "--type", "pr"}, "name it"},
		{"edit: name taken", []string{"edit", "bots", "--name", "merged"}, "already a rule named"},
		{"edit: unset unknown filter", []string{"edit", "bots", "--unset", "color"}, "unknown filter"},
		{"edit: unset missing filter", []string{"edit", "bots", "--unset", "label"}, "no filter label"},
		{"edit: unset every filter", []string{"edit", "merged", "--unset", "state"}, "no filters"},
		{"edit: invalid value", []string{"edit", "bots", "--state", "bogus"}, "not saved"},
		{"delete: unknown rule", []string{"delete", "nope"}, `no rule named "nope"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := writeRules(t, commentedRules)
			got := runRules(t, path, func(*env) {}, tt.args...)
			if got.err == nil || !strings.Contains(got.err.Error(), tt.want) {
				t.Errorf("error = %v, want it to contain %q", got.err, tt.want)
			}
			if readFile(t, path) != commentedRules {
				t.Errorf("the file changed:\n%s", readFile(t, path))
			}
		})
	}

	// A broken file isn't changed, only pointed to the editor.
	broken := writeRules(t, "settings: [")
	for _, args := range [][]string{{"delete", "x"}, {"create", "x", "--type", "pr"}, {"edit", "x", "--type", "pr"}} {
		got := runRules(t, broken, func(*env) {}, args...)
		if got.err == nil || !strings.Contains(got.err.Error(), "rules edit") || readFile(t, broken) != "settings: [" {
			t.Errorf("%v: error = %v, content = %q", args, got.err, readFile(t, broken))
		}
	}
}

// editor returns a change to the environment whose editor writes each of
// contents in turn, and that answers again to whether to edit again.
func editor(edits *int, again bool, contents ...string) func(*env) {
	return func(e *env) {
		e.editFile = func(path string) error {
			if *edits >= len(contents) {
				return errors.New("the editor was opened too many times")
			}
			c := contents[*edits]
			*edits++
			if c == "" {
				return nil // Saved without changes.
			}
			return os.WriteFile(path, []byte(c), 0o600)
		}
		e.editAgain = func() bool { return again }
	}
}

func TestRulesEditor(t *testing.T) {
	const valid = "rules:\n  - name: ci\n    filters:\n      type: ci\n"
	const broken = "rules:\n  - name: ci\n    filters:\n      color: red\n"

	t.Run("saves a valid file", func(t *testing.T) {
		path := writeRules(t, commentedRules)
		var edits int
		got := runRules(t, path, editor(&edits, false, valid), "edit")
		if got.err != nil || readFile(t, path) != valid || !strings.Contains(got.stderr, "Saved") {
			t.Errorf("err = %v, stderr = %q, file =\n%s", got.err, got.stderr, readFile(t, path))
		}
	})

	t.Run("no changes", func(t *testing.T) {
		path := writeRules(t, commentedRules)
		var edits int
		got := runRules(t, path, editor(&edits, false, ""), "edit")
		if got.err != nil || !strings.Contains(got.stderr, "No changes") || readFile(t, path) != commentedRules {
			t.Errorf("err = %v, stderr = %q", got.err, got.stderr)
		}
	})

	t.Run("edits again after a mistake", func(t *testing.T) {
		path := writeRules(t, commentedRules)
		var edits int
		got := runRules(t, path, editor(&edits, true, broken, valid), "edit")
		if got.err != nil || edits != 2 || readFile(t, path) != valid {
			t.Errorf("err = %v, edits = %d, file =\n%s", got.err, edits, readFile(t, path))
		}
		if !strings.Contains(got.stderr, `unknown filter "color"`) {
			t.Errorf("stderr doesn't show the mistake: %q", got.stderr)
		}
	})

	t.Run("keeps the file after a mistake", func(t *testing.T) {
		path := writeRules(t, commentedRules)
		var edits int
		got := runRules(t, path, editor(&edits, false, broken), "edit")
		if got.err == nil || !strings.Contains(got.err.Error(), "wasn't changed") || readFile(t, path) != commentedRules {
			t.Fatalf("err = %v, file =\n%s", got.err, readFile(t, path))
		}
		// The edits aren't lost.
		saved := strings.TrimSpace(got.err.Error()[strings.LastIndex(got.err.Error(), " ")+1:])
		t.Cleanup(func() { os.Remove(saved) })
		if readFile(t, saved) != broken {
			t.Errorf("the edits at %s are %q", saved, readFile(t, saved))
		}
	})

	t.Run("starts from an example", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "rules.yml")
		var edits int
		if got := runRules(t, path, editor(&edits, false, ""), "edit"); got.err != nil {
			t.Fatal(got.err)
		}
		if _, err := os.Stat(path); err == nil {
			t.Error("an unchanged example made a file")
		}
		edits = 0
		got := runRules(t, path, editor(&edits, false, rulesTemplate+"  - name: ci\n    filters:\n      type: ci\n"), "edit")
		if got.err != nil || !strings.Contains(got.stderr, "Created") {
			t.Fatalf("err = %v, stderr = %q", got.err, got.stderr)
		}
		if _, _, err := parseRulesFile([]byte(rulesTemplate)); err != nil {
			t.Errorf("the example doesn't parse: %v", err)
		}
	})

	t.Run("the editor fails", func(t *testing.T) {
		path := writeRules(t, commentedRules)
		got := runRules(t, path, func(e *env) {
			e.editFile = func(string) error { return errors.New("boom") }
		}, "edit")
		if got.err == nil || !strings.Contains(got.err.Error(), "boom") || readFile(t, path) != commentedRules {
			t.Errorf("err = %v", got.err)
		}
		saved := got.err.Error()[strings.LastIndex(got.err.Error(), " ")+1:]
		os.Remove(saved)
	})
}

func TestAskEditAgain(t *testing.T) {
	for in, want := range map[string]bool{"\n": true, "y\n": true, "YES\n": true, "n\n": false, "no\n": false, "": false} {
		var out strings.Builder
		if got := askEditAgain(strings.NewReader(in), &out, true); got != want {
			t.Errorf("askEditAgain(%q) = %v, want %v", in, got, want)
		}
	}
	if askEditAgain(strings.NewReader("y\n"), &strings.Builder{}, false) {
		t.Error("askEditAgain() without a terminal = true")
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"dependabot":    "dependabot",
		"@me,acme/team": "@me,acme/team",
		"acme/*":        "'acme/*'",
		"two words":     "'two words'",
		"it's":          `'it'\''s'`,
		"":              "''",
	} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRulesFileShapes(t *testing.T) {
	tests := []struct {
		name    string
		content string
		args    []string
		want    string
	}{
		{
			// A comment less indented than the rule is still inside it.
			name:    "edit around a commented-out filter",
			content: "rules:\n  - name: a\n    filters:\n      repo: a/b\n#     older-than: 7d\n      type: pr\n  - name: b\n    filters:\n      type: ci\n",
			args:    []string{"edit", "a", "--unset", "type"},
			want:    "rules:\n  - name: a\n    filters:\n      repo: a/b\n  - name: b\n    filters:\n      type: ci\n",
		},
		{
			name:    "delete around a commented-out filter",
			content: "rules:\n  - name: a\n    filters:\n      repo: a/b\n#     older-than: 7d\n      type: pr\n  - name: b\n    filters:\n      type: ci\n",
			args:    []string{"delete", "a"},
			want:    "rules:\n  - name: b\n    filters:\n      type: ci\n",
		},
		{
			name:    "a dash on a line of its own",
			content: "rules:\n  -\n    name: a\n    filters:\n      type: ci\n",
			args:    []string{"edit", "a", "--repo", "z/z"},
			want:    "rules:\n  - name: a\n    filters:\n      type: ci\n      repo: z/z\n",
		},
		{
			// The comment above settings stays above it.
			name:    "the first rule before the next key's comment",
			content: "rules:\n# Settings.\nsettings:\n  links: true\n",
			args:    []string{"create", "a", "--type", "ci"},
			want:    "rules:\n  - name: a\n    filters:\n      type: ci\n# Settings.\nsettings:\n  links: true\n",
		},
		{
			name:    "CRLF line endings",
			content: "rules:\r\n  - name: a\r\n    filters:\r\n      type: ci\r\n",
			args:    []string{"create", "b", "--type", "pr"},
			want:    "rules:\r\n  - name: a\r\n    filters:\r\n      type: ci\r\n  - name: b\r\n    filters:\r\n      type: pr\r\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeRules(t, tt.content)
			if got := runRules(t, path, func(*env) {}, tt.args...); got.err != nil {
				t.Fatal(got.err)
			}
			if got := readFile(t, path); got != tt.want {
				t.Errorf("file =\n%q\nwant\n%q", got, tt.want)
			}
		})
	}
}

func TestRulesFileSymlinkAndMode(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "dotfiles", "rules.yml")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(commentedRules), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "rules.yml")
	if err := os.Symlink(target, link); err != nil {
		t.Skip("symlinks aren't available:", err)
	}
	if got := runRules(t, link, func(*env) {}, "create", "ci", "--type", "ci"); got.err != nil {
		t.Fatal(got.err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link was replaced: %v, %v", fi, err)
	}
	if !strings.Contains(readFile(t, target), "- name: ci") {
		t.Errorf("the target wasn't changed:\n%s", readFile(t, target))
	}
	if fi, err := os.Stat(target); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, %v, want 0644", fi.Mode().Perm(), err)
	}
}

func TestRulesListBooleans(t *testing.T) {
	path := writeRules(t, "rules:\n  - name: a\n    filters:\n      unread: True\n      draft: \"true\"\n      type: pr\n  - name: b\n    filters:\n      read: false\n      type: ci\n")
	got := runRules(t, path, func(*env) {}, "list")
	if got.err != nil {
		t.Fatal(got.err)
	}
	for _, want := range []string{"--unread --draft --type pr", "--read=false --type ci"} {
		if !strings.Contains(got.stdout, want) {
			t.Errorf("stdout doesn't contain %q:\n%s", want, got.stdout)
		}
	}
}
