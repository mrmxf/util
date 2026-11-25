//  Copyright ©2017-2025  Mr MXF   info@mrmxf.com
//  BSD-3-Clause License           https://opensource.org/license/bsd-3-clause/
// This file is part of clog.

package bc

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/spf13/cobra"
)

// hugoCmd - `clog BC hugo <verb>`: questions about a Hugo site's source.
var hugoCmd = &cobra.Command{
	Use:           "hugo",
	Short:         "questions about a Hugo site's content",
	SilenceErrors: true,
	SilenceUsage:  true,
	Run:           helpRun,
	Args:          cobra.NoArgs,
}

// hugoListCmd - `clog BC hugo list <unresolved-refs>`
var hugoListCmd = &cobra.Command{
	Use:           "list",
	Short:         "print zero or more findings, one per line",
	SilenceErrors: true,
	SilenceUsage:  true,
	Run:           helpRun,
	Args:          cobra.NoArgs,
}

// unresolvedRefsCmd lists reference links that a shortcode cannot resolve.
var unresolvedRefsCmd = &cobra.Command{
	Use:           "unresolved-refs [dir...]",
	Short:         "reference links inside a {{< >}} shortcode whose definition is outside it",
	SilenceErrors: true,
	SilenceUsage:  true,
	Long: `List [text][label] links inside a paired {{< name >}}...{{< /name >}}
shortcode whose [label]: definition is not inside that same shortcode.

Hugo renders a {{< >}} shortcode's inner markdown on its own, so it cannot see
a definition at the foot of the page: the link is published as the literal
text "[text][label]" and nothing warns. {{% %}} shortcodes are not reported -
their inner markdown is rendered with the page.

Each finding prints as  file:line: [text][label] in {{< name >}} (defined
outside it | not defined).  Exit 0 whether or not anything is found; a
non-zero exit means the scan itself failed. dir defaults to content.

Fix: copy the definition inside the shortcode, before its closing tag.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 {
			args = []string{"content"}
		}
		for _, dir := range args {
			found, err := UnresolvedRefs(dir)
			if err != nil {
				return err
			}
			for _, f := range found {
				fmt.Fprintln(cmd.OutOrStdout(), f)
			}
		}
		return nil
	},
}

func init() {
	Command.AddCommand(hugoCmd)
	hugoCmd.AddCommand(hugoListCmd)
	hugoListCmd.AddCommand(unresolvedRefsCmd)
}

// RefFinding is one reference link a shortcode cannot resolve.
type RefFinding struct {
	File      string // path as walked, e.g. content/blog/x/index.md
	Line      int    // 1-based line of the link
	Text      string // the link text, e.g. "personal guide"
	Label     string // the label as written; empty for a collapsed [text][]
	Shortcode string // innermost enclosing {{< >}} shortcode
	PageDef   bool   // the label is defined elsewhere on the page
}

// String formats a finding as file:line: message.
func (f RefFinding) String() string {
	where := "not defined"
	if f.PageDef {
		where = "defined outside it"
	}
	return fmt.Sprintf("%s:%d: [%s][%s] in {{< %s >}} (%s)",
		f.File, f.Line, f.Text, f.Label, f.Shortcode, where)
}

// UnresolvedRefs walks dir for .md files and returns every finding, sorted
// by file and line. A missing dir is an error.
func UnresolvedRefs(dir string) ([]RefFinding, error) {
	var out []RefFinding
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.EqualFold(filepath.Ext(p), ".md") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return fmt.Errorf("read %s: %w", p, err)
		}
		out = append(out, ScanUnresolvedRefs(p, string(b))...)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("unresolved-refs %s: %w", dir, err)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		return out[i].Line < out[j].Line
	})
	return out, nil
}

var (
	// fenced code blocks, ``` and ~~~, each to its closing fence
	reFenceTick  = regexp.MustCompile("(?ms)^[ \t]*```.*?^[ \t]*```[ \t]*$")
	reFenceTilde = regexp.MustCompile("(?ms)^[ \t]*~~~.*?^[ \t]*~~~[ \t]*$")
	// an inline code span
	reCode = regexp.MustCompile("`+[^`\n]*`+")
	// a link reference definition: [label]: dest
	reDef = regexp.MustCompile(`(?m)^[ \t]*\[([^\]]+)\]:[ \t]*\S`)
	// [text][label] or [text][]; text may hold one level of brackets
	reRef = regexp.MustCompile(`\[((?:[^\[\]\\\n]|\\.|\[[^\]\n]*\])*)\]\[([^\]\n]*)\]`)
)

// span is the inner text of one paired {{< >}} shortcode.
type span struct {
	name       string
	start, end int // byte offsets of the inner content
}

// ScanUnresolvedRefs returns the findings for one markdown document. file is
// used only to label them.
func ScanUnresolvedRefs(file, src string) []RefFinding {
	body := blank(src, reFenceTick)
	body = blank(body, reFenceTilde)
	body = blank(body, reCode)
	spans := pairedShortcodes(body)
	if len(spans) == 0 {
		return nil
	}
	pageDefs := defs(body)
	var out []RefFinding
	for _, m := range reRef.FindAllStringSubmatchIndex(body, -1) {
		if m[0] > 0 && body[m[0]-1] == '\\' {
			continue // \[ is an escaped bracket, not a link
		}
		if m[1] < len(body) && body[m[1]] == ':' {
			continue // a definition whose label happens to follow [x]
		}
		in := innermost(spans, m[0])
		if in == nil {
			continue
		}
		text, label := body[m[2]:m[3]], body[m[4]:m[5]]
		key := label
		if strings.TrimSpace(key) == "" {
			key = text
		}
		key = normLabel(key)
		if defs(body[in.start:in.end])[key] {
			continue
		}
		out = append(out, RefFinding{
			File:      file,
			Line:      strings.Count(body[:m[0]], "\n") + 1,
			Text:      text,
			Label:     label,
			Shortcode: in.name,
			PageDef:   pageDefs[key],
		})
	}
	return out
}

// blank replaces every match of re with spaces, keeping newlines, so offsets
// and line numbers are unchanged.
func blank(s string, re *regexp.Regexp) string {
	return re.ReplaceAllStringFunc(s, func(m string) string {
		return strings.Map(func(r rune) rune {
			if r == '\n' {
				return r
			}
			return ' '
		}, m)
	})
}

// defs returns the normalised labels defined in s.
func defs(s string) map[string]bool {
	d := map[string]bool{}
	for _, m := range reDef.FindAllStringSubmatch(s, -1) {
		d[normLabel(m[1])] = true
	}
	return d
}

// normLabel matches labels the way CommonMark does: case-insensitive, with
// runs of whitespace collapsed.
func normLabel(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// innermost returns the smallest span containing offset, or nil.
func innermost(spans []span, offset int) *span {
	var best *span
	for i := range spans {
		s := &spans[i]
		if offset >= s.start && offset < s.end && (best == nil || s.end-s.start < best.end-best.start) {
			best = s
		}
	}
	return best
}

// pairedShortcodes finds every {{< name >}}...{{< /name >}} pair. An opening
// tag with no closing tag is a standalone shortcode and has no inner text;
// self-closing {{< name />}} and commented {{</* name */>}} tags are skipped.
func pairedShortcodes(s string) []span {
	type open struct {
		name string
		end  int
	}
	var stack []open
	var out []span
	for i := 0; ; {
		a := strings.Index(s[i:], "{{<")
		if a < 0 {
			break
		}
		a += i
		b := strings.Index(s[a+3:], ">}}")
		if b < 0 {
			break
		}
		b += a + 3
		inner := strings.TrimSpace(s[a+3 : b])
		i = b + 3
		if strings.HasPrefix(inner, "/*") || strings.HasSuffix(inner, "/") {
			continue
		}
		if strings.HasPrefix(inner, "/") {
			name := firstField(strings.TrimSpace(inner[1:]))
			for k := len(stack) - 1; k >= 0; k-- {
				if stack[k].name == name {
					out = append(out, span{name: name, start: stack[k].end, end: a})
					stack = stack[:k]
					break
				}
			}
			continue
		}
		if name := firstField(inner); name != "" {
			stack = append(stack, open{name: name, end: i})
		}
	}
	return out
}

// firstField is the shortcode name: the text up to the first space.
func firstField(s string) string {
	if f := strings.Fields(s); len(f) > 0 {
		return f[0]
	}
	return ""
}
