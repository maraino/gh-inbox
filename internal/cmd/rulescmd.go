package cmd

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/cli/go-gh/v2/pkg/config"
	"github.com/cli/go-gh/v2/pkg/term"
	"github.com/google/shlex"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.yaml.in/yaml/v3"

	"github.com/maraino/gh-inbox/internal/action"
	"github.com/maraino/gh-inbox/internal/cache"
	"github.com/maraino/gh-inbox/internal/filter"
)

// rulesTemplate is what "rules edit" starts from when there's no rules file.
const rulesTemplate = `# Rules for "gh inbox". See "gh inbox clean --help" for the format.

# Settings apply to every run, with or without rules.
settings:
  # Add a clickable >> before the titles in tables, as --links does.
  links: false

# Each rule has a name, an action (done, read or unsubscribe; done if left
# out) and filters with the same names and values as the flags of
# "gh inbox list". Rules apply in order, and a notification only goes to the
# first rule that matches it.
rules:
  # - name: merged
  #   filters:
  #     state: [merged, closed]
`

func newRulesCmd(e *env) *cobra.Command {
	var file string
	cmd := &cobra.Command{
		Use:   "rules",
		Short: "Show and change the rules file",
		Long: `Show and change the rules file, which "gh inbox list", "clean" and "triage"
read with --rule and --rules. See "gh inbox clean --help" for its format.

Every change is checked before it's saved, so the file can't be left with a
mistake that would stop every command.`,
		Args: cobra.NoArgs,
	}
	cmd.PersistentFlags().StringVar(&file, rulesFileFlag, "",
		"Use `file` as the rules file (default: ~/.config/gh-inbox/rules.yml)")
	path := func() (string, error) { return e.rulesFilePath(file) }
	cmd.AddCommand(
		newRulesPathCmd(e, path),
		newRulesListCmd(e, path),
		newRulesCreateCmd(e, path),
		newRulesEditCmd(e, path),
		newRulesDeleteCmd(e, path),
	)
	return cmd
}

func newRulesPathCmd(e *env, path func() (string, error)) *cobra.Command {
	return &cobra.Command{
		Use:   "path",
		Short: "Print where the rules file is",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			p, err := path()
			if err != nil {
				return err
			}
			fmt.Fprintln(e.out, p)
			if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
				fmt.Fprintln(e.errOut, `It doesn't exist yet: "gh inbox rules edit" or "gh inbox rules create" makes it.`)
			}
			return nil
		},
	}
}

func newRulesListCmd(e *env, path func() (string, error)) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the rules, in the order they apply",
		Long: `List the rules in the order they apply, with their action and their filters
written as flags, which "gh inbox list" also takes.`,
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			p, err := path()
			if err != nil {
				return err
			}
			doc, err := readRulesDoc(p, false)
			if err != nil {
				return err
			}
			seq := doc.rules()
			if seq == nil || len(seq.Content) == 0 {
				fmt.Fprintf(e.errOut, "No rules in %s.\n", p)
				return nil
			}
			tw := tabwriter.NewWriter(e.out, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "NAME\tACTION\tFILTERS")
			for _, r := range seq.Content {
				name, actionName, filters := describeRule(r)
				fmt.Fprintf(tw, "%s\t%s\t%s\n", name, actionName, filters)
			}
			return tw.Flush()
		},
	}
}

func newRulesCreateCmd(e *env, path func() (string, error)) *cobra.Command {
	var changes ruleChanges
	cmd := &cobra.Command{
		Use:     "create <name> [--action action] [filters]",
		Aliases: []string{"add"},
		Short:   "Add a rule at the end of the rules file",
		Long: `Add a rule at the end of the rules file, with the filters given. They're the
same as the filters of "gh inbox list", so a rule can be tried out with it
first. The rules file is created if there's none.`,
		Example: `  # Try it out, then save it
  gh inbox list --type pr --author dependabot --state merged,closed
  gh inbox rules create dependabot-done --type pr --author dependabot --state merged,closed`,
		Args: cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			p, err := path()
			if err != nil {
				return err
			}
			doc, err := readRulesDoc(p, true)
			if err != nil {
				return err
			}
			name := args[0]
			if r, _ := doc.findRule(name); r != nil {
				return fmt.Errorf("there's already a rule named %q: change it with \"gh inbox rules edit %s\"", name, name)
			}
			r := mappingNode()
			setKey(r, "name", stringNode(name))
			if err := changes.apply(r); err != nil {
				return err
			}
			if err := doc.appendRule(r); err != nil {
				return err
			}
			if err := doc.save(p); err != nil {
				return err
			}
			fmt.Fprintf(e.out, "Created the rule %s\n", ruleSummary(r))
			return nil
		},
	}
	cmd.Flags().StringVar(&changes.action, "action", "", "The `action` of the rule: done, read or unsubscribe (default: done)")
	changes.addFilterFlags(cmd.Flags())
	return cmd
}

func newRulesEditCmd(e *env, path func() (string, error)) *cobra.Command {
	var changes ruleChanges
	var newName string
	cmd := &cobra.Command{
		Use:   "edit [<name> [flags]]",
		Short: "Change a rule, or the whole rules file in an editor",
		Long: `Without a name, open the rules file in an editor. When the editor exits, the
file is checked, and only saved if it has no mistakes; if it has some, it
can be opened again to fix them. Without a rules file, it starts from an
example. The editor is the one gh uses: $GH_EDITOR, gh's "editor" setting,
$VISUAL or $EDITOR.

With a name, change that rule. A filter given replaces the rule's, and any
other filter is added to it, as with "gh inbox list --rule"; --unset removes
filters. Use the editor to change the order of the rules.`,
		Example: `  # Open the rules file in an editor
  gh inbox rules edit

  # Only the review requests from dependabot, and mark them as read
  gh inbox rules edit team-reviews --author dependabot --action read

  # Drop a filter, and rename the rule
  gh inbox rules edit team-reviews --unset author --name bot-reviews`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := path()
			if err != nil {
				return err
			}
			if len(args) == 0 {
				changed := false
				cmd.LocalFlags().VisitAll(func(f *pflag.Flag) { changed = changed || f.Changed })
				if changed {
					return errors.New("flags change a rule: name it, as in \"gh inbox rules edit <name> --action read\"")
				}
				return editRulesFile(e, p)
			}

			doc, err := readRulesDoc(p, false)
			if err != nil {
				return err
			}
			name := args[0]
			r, i := doc.findRule(name)
			if r == nil {
				return fmt.Errorf("no rule named %q", name)
			}
			if changes.empty() && newName == "" {
				return errors.New("nothing to change: give filters, --unset, --action or --name")
			}
			if err := changes.apply(r); err != nil {
				return fmt.Errorf("rule %q: %w", name, err)
			}
			if newName != "" && newName != name {
				if other, _ := doc.findRule(newName); other != nil {
					return fmt.Errorf("there's already a rule named %q", newName)
				}
				setKey(r, "name", stringNode(newName))
			}
			if err := doc.replaceRule(i, r); err != nil {
				return err
			}
			if err := doc.save(p); err != nil {
				return err
			}
			fmt.Fprintf(e.out, "Changed the rule %s\n", ruleSummary(r))
			return nil
		},
	}
	cmd.Flags().StringVar(&changes.action, "action", "", "Change the `action` of the rule: done, read or unsubscribe")
	cmd.Flags().StringVar(&newName, "name", "", "Rename the rule to `name`")
	cmd.Flags().StringSliceVar(&changes.unset, "unset", nil, "Remove the `filter` from the rule, such as author or older-than")
	changes.addFilterFlags(cmd.Flags())
	return cmd
}

func newRulesDeleteCmd(e *env, path func() (string, error)) *cobra.Command {
	return &cobra.Command{
		Use:   "delete <name>",
		Short: "Remove a rule from the rules file",
		Long: `Remove a rule from the rules file. The rule is printed, so that it can be
created again with "gh inbox rules create".`,
		Args: cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			p, err := path()
			if err != nil {
				return err
			}
			doc, err := readRulesDoc(p, false)
			if err != nil {
				return err
			}
			r, i := doc.findRule(args[0])
			if r == nil {
				return fmt.Errorf("no rule named %q", args[0])
			}
			doc.deleteRule(i)
			if err := doc.save(p); err != nil {
				return err
			}
			fmt.Fprintf(e.out, "Deleted the rule %s\n", ruleSummary(r))
			return nil
		},
	}
}

// ruleChanges are the changes to a rule that "rules create" and "rules edit"
// take as flags.
type ruleChanges struct {
	action string
	unset  []string
	// options are the filters given, and filters their flags, which record
	// the values as they were typed, to save them the same way.
	options filter.Options
	filters *pflag.FlagSet
}

// addFilterFlags adds the filter flags to fs.
func (c *ruleChanges) addFilterFlags(fs *pflag.FlagSet) {
	c.filters = pflag.NewFlagSet("filters", pflag.ContinueOnError)
	addFilterFlags(c.filters, &c.options)
	c.filters.VisitAll(func(f *pflag.Flag) { f.Value = &typedValue{Value: f.Value} })
	fs.AddFlagSet(c.filters)
}

// empty reports whether no change was given.
func (c *ruleChanges) empty() bool {
	return c.action == "" && len(c.unset) == 0 && len(c.given()) == 0
}

// given returns the filter flags given. They're parsed with the command's
// flags, which share them, so only their Changed tells.
func (c *ruleChanges) given() []*pflag.Flag {
	var given []*pflag.Flag
	c.filters.VisitAll(func(f *pflag.Flag) {
		if f.Changed {
			given = append(given, f)
		}
	})
	return given
}

// apply changes the rule r, a mapping. A filter given replaces the rule's,
// and any other filter is added to it, as filter.Options.Override does.
func (c *ruleChanges) apply(r *yaml.Node) error {
	filters := keyValue(r, "filters")
	if filters == nil || filters.Kind != yaml.MappingNode {
		filters = mappingNode()
		setKey(r, "filters", filters)
	}
	for _, name := range c.unset {
		if c.filters.Lookup(name) == nil {
			return fmt.Errorf("--unset: unknown filter %q", name)
		}
		if !deleteKey(filters, name) {
			return fmt.Errorf("--unset: no filter %s", name)
		}
	}

	// Override decides which of the rule's filters the ones given replace,
	// such as --unread for --read: they're the ones it leaves empty.
	var nodes map[string]yaml.Node
	if err := filters.Decode(&nodes); err != nil {
		return err
	}
	old, err := parseFilters(nodes)
	if err != nil {
		return err
	}
	merged := old.Override(&c.options)
	isSet := filterFlagValues(old)
	stillSet := filterFlagValues(*merged)
	for name := range isSet {
		if stillSet[name] == "" {
			deleteKey(filters, name)
		}
	}

	for _, f := range c.given() {
		if v := f.Value.(*typedValue).node(); v != nil {
			setKey(filters, f.Name, v)
		} else {
			deleteKey(filters, f.Name) // As --unread=false asks.
		}
	}
	if c.action != "" {
		setKeyAfter(r, "action", stringNode(c.action), "name")
	}
	return nil
}

// filterFlagValues returns the filters set in o, by flag name.
func filterFlagValues(o filter.Options) map[string]string {
	var bound filter.Options
	fs := pflag.NewFlagSet("filters", pflag.ContinueOnError)
	addFilterFlags(fs, &bound)
	// Adding the flags sets their defaults, so the values come after.
	bound = o
	set := make(map[string]string)
	fs.VisitAll(func(f *pflag.Flag) {
		if v := f.Value.String(); v != "" && v != "false" && v != "[]" {
			set[f.Name] = v
		}
	})
	return set
}

// typedValue is a flag value that also keeps what was typed, so that a rule
// saves a filter as it was given, such as "2w" rather than 336 hours.
type typedValue struct {
	pflag.Value
	typed string
}

func (v *typedValue) Set(s string) error {
	v.typed = s
	return v.Value.Set(s)
}

// node returns the filter's value in the rules file, or nil when it's a
// boolean filter turned off.
func (v *typedValue) node() *yaml.Node {
	if list, ok := v.Value.(pflag.SliceValue); ok {
		values := list.GetSlice()
		if len(values) == 1 {
			return stringNode(values[0])
		}
		n := &yaml.Node{Kind: yaml.SequenceNode, Style: yaml.FlowStyle}
		for _, s := range values {
			n.Content = append(n.Content, stringNode(s))
		}
		return n
	}
	if v.Type() == "bool" {
		if v.String() != "true" {
			return nil
		}
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "true"}
	}
	return stringNode(v.typed)
}

// ruleSummary writes a rule in a sentence, as "name": action filters.
func ruleSummary(r *yaml.Node) string {
	name, actionName, filters := describeRule(r)
	return fmt.Sprintf("%q: %s %s", name, actionName, filters)
}

// describeRule returns what "rules list" shows of a rule: its name, its
// action, and its filters as flags.
func describeRule(r *yaml.Node) (name, actionName, filters string) {
	actionName = string(action.Done)
	if v := keyValue(r, "name"); v != nil {
		name = v.Value
	}
	if v := keyValue(r, "action"); v != nil && v.Value != "" {
		actionName = v.Value
	}
	// A boolean filter is read as its flag reads it, so "True" and "yes"
	// read the same as there.
	var bound filter.Options
	fs := pflag.NewFlagSet("filters", pflag.ContinueOnError)
	addFilterFlags(fs, &bound)
	isBool := func(name string) bool { f := fs.Lookup(name); return f != nil && f.Value.Type() == "bool" }
	var flags []string
	if m := keyValue(r, "filters"); m != nil && m.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(m.Content); i += 2 {
			k, v := m.Content[i].Value, m.Content[i+1]
			switch on, err := strconv.ParseBool(v.Value); {
			case isBool(k) && v.Kind == yaml.ScalarNode && err == nil && on:
				flags = append(flags, "--"+k)
			case isBool(k) && v.Kind == yaml.ScalarNode && err == nil:
				flags = append(flags, "--"+k+"=false")
			default:
				// The file was checked, so the values can be read.
				values, _ := filterValues(v)
				flags = append(flags, "--"+k+" "+shellQuote(strings.Join(values, ",")))
			}
		}
	}
	return name, actionName, strings.Join(flags, " ")
}

// shellQuote quotes s for a shell when it needs it.
func shellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789@%+=:,./_-") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// rulesDoc is the rules file, as lines to change and as a YAML tree to read
// them. A change only rewrites the lines of the rule it changes, so the rest
// of the file stays as it was, comments and blank lines included.
type rulesDoc struct {
	lines []string // with their line ends
	root  *yaml.Node
	crlf  bool // whether the lines end in \r\n
}

// readRulesDoc reads the rules file at path. When there's none, missingOK
// gives an empty one, which saving creates.
func readRulesDoc(path string, missingOK bool) (*rulesDoc, error) {
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist) && missingOK:
		data = nil
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("no rules file at %s: \"gh inbox rules create\" or \"gh inbox rules edit\" makes one", path)
	case err != nil:
		return nil, err
	}
	// Changing a file that's already wrong could only make it worse.
	if _, _, err := parseRulesFile(data); err != nil {
		return nil, fmt.Errorf("%s: %w: fix it with \"gh inbox rules edit\"", path, err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if doc.Kind == 0 {
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{mappingNode()}}
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s: want a mapping with settings and rules", path)
	}
	text := string(data)
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return &rulesDoc{
		lines: strings.SplitAfter(text, "\n")[:strings.Count(text, "\n")],
		root:  &doc,
		crlf:  strings.Contains(text, "\r\n"),
	}, nil
}

// rules returns the list of rules, or nil when there's none.
func (d *rulesDoc) rules() *yaml.Node {
	if v := keyValue(d.root.Content[0], "rules"); v != nil && v.Kind == yaml.SequenceNode {
		return v
	}
	return nil
}

// findRule returns the rule with the given name and its index, or nil and -1.
func (d *rulesDoc) findRule(name string) (*yaml.Node, int) {
	if seq := d.rules(); seq != nil {
		for i, r := range seq.Content {
			if v := keyValue(r, "name"); v != nil && v.Value == name {
				return r, i
			}
		}
	}
	return nil, -1
}

// ruleLines returns where the rule at index i is: the first of the comments
// right above it, its first line, the line after its last one, and the indent
// of its "- ".
func (d *rulesDoc) ruleLines(i int) (start, first, end int, indent string) {
	first = d.rules().Content[i].Line - 1
	// The line of a rule is the one of its first key, which can be under a
	// "-" of its own.
	if first > 0 {
		if prev := strings.TrimSpace(d.lines[first-1]); prev == "-" || strings.HasPrefix(prev, "- #") {
			first--
		}
	}
	indent = d.lines[first][:len(d.lines[first])-len(strings.TrimLeft(d.lines[first], " "))]
	start = first
	for start > 0 && strings.HasPrefix(d.lines[start-1], indent+"#") {
		start--
	}
	end = first + 1
	for j := first + 1; j < len(d.lines); j++ {
		switch line := d.lines[j]; {
		case strings.TrimSpace(line) == "", strings.HasPrefix(strings.TrimSpace(line), "#"):
			// Blank lines and comments, at any indent, are only part of
			// the rule when more of it follows them.
		case strings.HasPrefix(line, indent+" "):
			end = j + 1
		default:
			return start, first, end, indent
		}
	}
	return start, first, end, indent
}

// replaceRule writes the rule r, changed, over the lines of the rule at index
// i, keeping the comments above it.
func (d *rulesDoc) replaceRule(i int, r *yaml.Node) error {
	_, first, end, indent := d.ruleLines(i)
	lines, err := encodeRule(r, indent)
	if err != nil {
		return err
	}
	d.lines = slices.Concat(d.lines[:first], lines, d.lines[end:])
	return nil
}

// deleteRule removes the lines of the rule at index i, with the comments
// above it, and the blank lines that separated it from the others.
func (d *rulesDoc) deleteRule(i int) {
	start, _, end, _ := d.ruleLines(i)
	isBlank := func(j int) bool { return strings.TrimSpace(d.lines[j]) == "" }
	for end < len(d.lines) && isBlank(end) {
		end++
	}
	if i == len(d.rules().Content)-1 {
		for start > 0 && isBlank(start-1) {
			start--
		}
	}
	d.lines = slices.Delete(d.lines, start, end)
}

// appendRule adds the rule r after the last one, separated from it as the
// last one is from the one before.
func (d *rulesDoc) appendRule(r *yaml.Node) error {
	seq := d.rules()
	if seq == nil || len(seq.Content) == 0 {
		return d.appendFirstRule(r)
	}
	n := len(seq.Content)
	start, _, end, indent := d.ruleLines(n - 1)
	lines, err := encodeRule(r, indent)
	if err != nil {
		return err
	}
	if n > 1 && strings.TrimSpace(d.lines[start-1]) == "" {
		lines = append([]string{"\n"}, lines...)
	}
	d.lines = slices.Insert(d.lines, end, lines...)
	return nil
}

// appendFirstRule adds the rule r to a file without rules: after the
// comments under "rules:", or at the end, under a new "rules:".
func (d *rulesDoc) appendFirstRule(r *yaml.Node) error {
	lines, err := encodeRule(r, "  ")
	if err != nil {
		return err
	}
	root := d.root.Content[0]
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value != "rules" {
			continue
		}
		key := root.Content[i].Line - 1
		// An empty list such as "rules: []" becomes a list of rules.
		d.lines[key] = "rules:\n"
		end := key + 1
		for j := key + 1; j < len(d.lines); j++ {
			line := d.lines[j]
			if strings.TrimSpace(line) != "" && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "#") {
				break
			}
			// The comments of the list are indented; one at the start of
			// a line is about the key that follows it.
			if strings.HasPrefix(line, " ") && strings.TrimSpace(line) != "" {
				end = j + 1
			}
		}
		d.lines = slices.Insert(d.lines, end, lines...)
		return nil
	}
	if len(d.lines) > 0 && strings.TrimSpace(d.lines[len(d.lines)-1]) != "" {
		d.lines = append(d.lines, "\n")
	}
	d.lines = append(d.lines, "rules:\n")
	d.lines = append(d.lines, lines...)
	return nil
}

// encodeRule writes the rule r as the lines of a list item, under indent,
// without the comments above it, which stay where they are.
func encodeRule(r *yaml.Node, indent string) ([]string, error) {
	item := *r
	item.HeadComment = ""
	if len(item.Content) > 0 {
		key := *item.Content[0]
		key.HeadComment = ""
		item.Content = append([]*yaml.Node{&key}, item.Content[1:]...)
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&yaml.Node{Kind: yaml.SequenceNode, Content: []*yaml.Node{&item}}); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	lines := strings.SplitAfter(buf.String(), "\n")
	lines = lines[:len(lines)-1]
	for i, line := range lines {
		lines[i] = indent + line
	}
	return lines, nil
}

// save checks the changed file as a whole, and only then replaces the file.
func (d *rulesDoc) save(path string) error {
	text := strings.Join(d.lines, "")
	if d.crlf {
		// The lines written for a change end in \n alone.
		text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\n", "\r\n")
	}
	data := []byte(text)
	if _, _, err := parseRulesFile(data); err != nil {
		return fmt.Errorf("not saved: %w", err)
	}
	return writeRulesFile(path, data)
}

// writeRulesFile replaces the rules file at path with data. A symbolic link,
// such as one into a dotfiles repository, is followed, so that the file it
// points to changes rather than the link, and the file keeps its permissions.
func writeRulesFile(path string, data []byte) error {
	if target, err := filepath.EvalSymlinks(path); err == nil {
		path = target
	}
	info, statErr := os.Stat(path)
	if err := cache.WriteFileAtomic(path, data); err != nil {
		return err
	}
	if statErr == nil {
		return os.Chmod(path, info.Mode().Perm())
	}
	return nil
}

func mappingNode() *yaml.Node { return &yaml.Node{Kind: yaml.MappingNode} }

func stringNode(s string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s}
}

// keyValue returns the value of key in the mapping m, or nil.
func keyValue(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// setKey sets key in the mapping m, keeping its place and comments if it's
// already there.
func setKey(m *yaml.Node, key string, value *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			value.LineComment = m.Content[i+1].LineComment
			m.Content[i+1] = value
			return
		}
	}
	m.Content = append(m.Content, stringNode(key), value)
}

// setKeyAfter is setKey, but a new key goes right after the key after, if
// it's there.
func setKeyAfter(m *yaml.Node, key string, value *yaml.Node, after string) {
	if keyValue(m, key) == nil {
		for i := 0; i+1 < len(m.Content); i += 2 {
			if m.Content[i].Value == after {
				m.Content = slices.Insert(m.Content, i+2, stringNode(key), value)
				return
			}
		}
	}
	setKey(m, key, value)
}

// deleteKey removes key from the mapping m, and reports whether it was there.
func deleteKey(m *yaml.Node, key string) bool {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			return true
		}
	}
	return false
}

// editRulesFile opens the rules file at path in an editor, on a copy that only
// replaces the file when it has no mistakes.
func editRulesFile(e *env, path string) error {
	original, err := os.ReadFile(path)
	exists := err == nil
	switch {
	case errors.Is(err, fs.ErrNotExist):
		original = []byte(rulesTemplate)
	case err != nil:
		return err
	}

	tmp, err := os.CreateTemp("", "gh-inbox-rules-*.yml")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(original); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	for {
		if err := e.editFile(tmpPath); err != nil {
			keep = true
			return fmt.Errorf("running the editor: %w; the rules file wasn't changed, and your edits are in %s", err, tmpPath)
		}
		edited, err := os.ReadFile(tmpPath)
		if err != nil {
			return err
		}
		if bytes.Equal(edited, original) {
			fmt.Fprintln(e.errOut, "No changes.")
			return nil
		}
		_, _, err = parseRulesFile(edited)
		if err == nil {
			if err := writeRulesFile(path, edited); err != nil {
				return err
			}
			if exists {
				fmt.Fprintf(e.errOut, "Saved %s.\n", path)
			} else {
				fmt.Fprintf(e.errOut, "Created %s.\n", path)
			}
			return nil
		}
		fmt.Fprintf(e.errOut, "The rules file has a mistake: %v\n", err)
		if !e.editAgain() {
			keep = true
			return fmt.Errorf("the rules file wasn't changed; your edits are in %s", tmpPath)
		}
	}
}

// runEditor opens path in the editor gh uses, and waits for it to exit.
func runEditor(path string) error {
	editor := os.Getenv("GH_EDITOR")
	if editor == "" {
		if cfg, err := config.Read(nil); err == nil {
			editor, _ = cfg.Get([]string{"editor"})
		}
	}
	for _, name := range []string{"VISUAL", "EDITOR"} {
		if editor == "" {
			editor = os.Getenv(name)
		}
	}
	if editor == "" {
		editor = "vi"
		if runtime.GOOS == "windows" {
			editor = "notepad"
		}
	}
	args, err := shlex.Split(editor)
	if err != nil || len(args) == 0 {
		return fmt.Errorf("invalid editor %q", editor)
	}
	cmd := exec.Command(args[0], append(args[1:], filepath.Clean(path))...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// askEditAgain asks whether to open the editor again after a mistake. Without
// a terminal to ask on, it doesn't.
func askEditAgain(in io.Reader, out io.Writer, isTerminal bool) bool {
	if !isTerminal {
		return false
	}
	fmt.Fprint(out, "Edit it again? [Y/n] ")
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && line == "" {
		return false
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "" || answer == "y" || answer == "yes"
}

// defaultEditAgain asks on the process's terminal.
func defaultEditAgain() bool {
	return askEditAgain(os.Stdin, os.Stderr, term.IsTerminal(os.Stdin) && term.IsTerminal(os.Stderr))
}
