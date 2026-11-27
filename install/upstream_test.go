//  Copyright ©2017-2025  Mr MXF   info@mrmxf.com
//  BSD-3-Clause License           https://opensource.org/license/bsd-3-clause/

package install

import (
	"strings"
	"testing"
)

// apt's "already the newest version" means newest for this distro release.
// The note must say so when upstream is ahead, and stay silent otherwise.
func TestUpstreamNote(t *testing.T) {
	const bookworm = "Debian GNU/Linux 12 (bookworm)"
	for _, c := range []struct {
		installed, latest string
		want              string // substring; "" = no note
	}{
		{"4.3.1+ds1-8+deb12u1+b3", "v6.2.1", "podman 4.3.1 is the newest apt offers on " + bookworm + "; upstream containers/podman is at 6.2.1"},
		{"4.3.1+ds1-8+deb12u1+b3", "v4.3.1", ""}, // current
		{"6.3.0", "v6.2.1", ""},                  // distro ahead (backport, rc)
		{"unknown", "v6.2.1", ""},                // cannot parse: say nothing
	} {
		got := upstreamNote("podman", "apt", c.installed, "containers/podman", c.latest, bookworm)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("installed %s, latest %s: %q, want %q", c.installed, c.latest, got, c.want)
		}
	}
	if got := upstreamNote("jq", "dnf", "1.6", "jqlang/jq", "jq-1.8.1", ""); !strings.HasPrefix(got, "jq 1.6.0 is the newest dnf offers; upstream jqlang/jq is at 1.8.1") {
		t.Errorf("no distro name: %q", got)
	}
}
