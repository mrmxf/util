//  Copyright ©2017-2025  Mr MXF   info@mrmxf.com
//  BSD-3-Clause License           https://opensource.org/license/bsd-3-clause/

package bc

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestScanUnresolvedRefs(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want []string // "line label shortcode pagedef"
	}{
		{
			name: "definition only at the foot of the page",
			src:  "intro [ok][a]\n{{< hw >}}\nsee [guide][a] here\n{{< /hw >}}\n\n[a]: /x/\n",
			want: []string{"3 a hw true"},
		},
		{
			name: "definition inside the shortcode",
			src:  "{{< hw >}}\nsee [guide][a]\n\n[a]: /x/\n{{< /hw >}}\n",
		},
		{
			name: "label case and spaces fold",
			src:  "{{<hw t=\"x\">}}\n[g][My  Label]\n\n[my label]: /x/\n{{</hw>}}\n",
		},
		{
			name: "not defined anywhere",
			src:  "{{< hw >}}\n[g][nope]\n{{< /hw >}}\n",
			want: []string{"2 nope hw false"},
		},
		{
			name: "collapsed reference uses the text as label",
			src:  "{{< hw >}}\n[Guide][]\n{{< /hw >}}\n[guide]: /x/\n",
			want: []string{"2  hw true"},
		},
		{
			name: "percent shortcode renders with the page",
			src:  "{{% note %}}\n[g][a]\n{{% /note %}}\n[a]: /x/\n",
		},
		{
			name: "outside any shortcode",
			src:  "[g][a]\n{{< figure src=\"x.png\" >}}\n[a]: /x/\n",
		},
		{
			name: "standalone and self-closing tags have no inner",
			src:  "{{< figure src=\"x\" >}}\n[g][a]\n{{< br />}}\n[a]: /x/\n",
		},
		{
			name: "commented shortcode is documentation",
			src:  "{{</* hw */>}}\n[g][a]\n{{</* /hw */>}}\n[a]: /x/\n",
		},
		{
			name: "fenced and inline code are ignored",
			src:  "{{< hw >}}\n```\nx := m[i][j]\n```\n~~~\n[g][b]\n~~~\nuse `a[0][1]` here\n{{< /hw >}}\n",
		},
		{
			name: "escaped bracket is not a link",
			src:  "{{< hw >}}\n\\[g][a]\n{{< /hw >}}\n",
		},
		{
			name: "innermost shortcode must hold the definition",
			src:  "{{< outer >}}\n[a]: /x/\n{{< inner >}}\n[g][a]\n{{< /inner >}}\n{{< /outer >}}\n",
			want: []string{"4 a inner true"},
		},
		{
			name: "two blocks, each judged on its own",
			src:  "{{< hw >}}\n[g][a]\n\n[a]: /x/\n{{< /hw >}}\n{{< hw >}}\n[g][a]\n{{< /hw >}}\n",
			want: []string{"7 a hw true"},
		},
		{
			name: "image reference",
			src:  "{{< hw >}}\n![alt][img]\n{{< /hw >}}\n[img]: /i.png\n",
			want: []string{"2 img hw true"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, f := range ScanUnresolvedRefs("x.md", tt.src) {
				got = append(got, strings.Join([]string{
					strconv.Itoa(f.Line), f.Label, f.Shortcode, strconv.FormatBool(f.PageDef)}, " "))
			}
			if strings.Join(got, "|") != strings.Join(tt.want, "|") {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestUnresolvedRefsCommand(t *testing.T) {
	dir := t.TempDir()
	post := filepath.Join(dir, "blog", "p")
	if err := os.MkdirAll(post, 0o755); err != nil {
		t.Fatal(err)
	}
	src := "{{< hw >}}\nthe [personal guide][personal].\n{{< /hw >}}\n\n[personal]: /blog/x/\n"
	if err := os.WriteFile(filepath.Join(post, "index.md"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "clean.md"), []byte("[a][b]\n[b]: /\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	Command.SetOut(&out)
	Command.SetArgs([]string{"hugo", "list", "unresolved-refs", dir})
	t.Cleanup(func() { Command.SetArgs(nil); Command.SetOut(nil) })
	if err := Command.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	want := filepath.Join(post, "index.md") +
		":2: [personal guide][personal] in {{< hw >}} (defined outside it)\n"
	if out.String() != want {
		t.Errorf("output\n got %q\nwant %q", out.String(), want)
	}

	if _, err := UnresolvedRefs(filepath.Join(dir, "missing")); err == nil {
		t.Error("missing dir: want an error")
	}
}
