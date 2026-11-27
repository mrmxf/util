//  Copyright ©2017-2025  Mr MXF   info@mrmxf.com
//  BSD-3-Clause License           https://opensource.org/license/bsd-3-clause/

package install

// After an apt or dnf install, say when the distro's package is behind the
// project's own latest release.
//
// apt answers "podman is already the newest version (4.3.1…)", meaning only the
// newest that this distro release offers. On Debian 12 that is 4.3.1 while
// containers/podman is at 6.x, and the user is left thinking 4.3.1 is current.
// A recipe that names its upstream repo gets one line saying what apt meant.

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"
)

// noteUpstream logs a warning when the package that inst just installed is
// older than upstream's latest GitHub release. It never fails the install: a
// lookup that cannot complete is logged at debug level and dropped.
func noteUpstream(toolName, upstream string, inst *InstallSpec) {
	if upstream == "" || inst == nil || inst.Package == "" {
		return
	}
	pm, installed, err := installedPackageVersion(inst.Strategy, inst.Package)
	if err != nil {
		slog.Debug("upstream check: installed version unknown", "tool", toolName, "err", err)
		return
	}
	latest, err := latestUpstreamTag(upstream)
	if err != nil {
		slog.Debug("upstream check: latest release unknown", "tool", toolName, "repo", upstream, "err", err)
		return
	}
	if msg := upstreamNote(toolName, pm, installed, upstream, latest, distroName()); msg != "" {
		slog.Warn(msg)
	}
}

// upstreamNote is noteUpstream's decision, separated so it can be tested
// without a package manager or the network. It returns "" when the installed
// version is not behind, or when either version cannot be parsed.
func upstreamNote(toolName, pm, installed, repo, latestTag, distro string) string {
	have, ok1 := parseVersionTag(installed)
	want, ok2 := parseVersionTag(latestTag)
	if !ok1 || !ok2 || !want.newer(have) {
		return ""
	}
	on := ""
	if distro != "" {
		on = " on " + distro
	}
	return fmt.Sprintf("%s %s is the newest %s offers%s; upstream %s is at %s. "+
		"%s tracks the distro release, not upstream - see %s for newer builds",
		toolName, have.String(), pm, on, repo, want.String(), pm, "https://github.com/"+repo)
}

// String formats a versionTag as major.minor.patch.
func (t versionTag) String() string {
	return fmt.Sprintf("%d.%d.%d", t.major, t.minor, t.patch)
}

// installedPackageVersion asks the package manager behind strategy which
// version of pkg is installed.
func installedPackageVersion(strategy, pkg string) (pm, version string, err error) {
	var cmd *exec.Cmd
	switch strategy {
	case "apt-install":
		pm, cmd = "apt", exec.Command("dpkg-query", "-W", "-f=${Version}", pkg)
	case "dnf-install":
		pm, cmd = "dnf", exec.Command("rpm", "-q", "--qf", "%{VERSION}", pkg)
	default:
		return "", "", fmt.Errorf("no upstream check for strategy %q", strategy)
	}
	out, err := cmd.Output()
	if err != nil {
		return pm, "", fmt.Errorf("%s: %w", strings.Join(cmd.Args, " "), err)
	}
	return pm, strings.TrimSpace(string(out)), nil
}

// latestUpstreamTag returns the tag of repo's latest GitHub release. It does
// not go through ResolveVersion, whose "version match" log line would read as
// though this version had been chosen for install.
func latestUpstreamTag(repo string) (string, error) {
	resp, err := githubGet(fmt.Sprintf("%s/repos/%s/releases/latest", githubAPI, repo))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("releases/latest returned HTTP %d", resp.StatusCode)
	}
	var release struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		return "", err
	}
	return release.TagName, nil
}

// distroName is PRETTY_NAME from /etc/os-release, e.g. "Debian GNU/Linux 12
// (bookworm)", or "" when it cannot be read.
func distroName() string {
	data, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, "PRETTY_NAME="); ok {
			return strings.Trim(v, `"'`)
		}
	}
	return ""
}
