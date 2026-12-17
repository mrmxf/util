//  Copyright ©2017-2025  Mr MXF   info@mrmxf.com
//  BSD-3-Clause License           https://opensource.org/license/bsd-3-clause/

package ci

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Cloudflare Workers target: ONE composable site = an ordered list of Workers -
// typically a web Worker plus the Workers it depends on (an admin, an API, a
// mailer), each its own wrangler project in its own directory.
//
//	site:
//	  kind: cloudflare-workers
//	  require: [CLOUDFLARE_API_TOKEN, CLOUDFLARE_ACCOUNT_ID]
//	  dev:
//	    workers:
//	      - dir: site-www                       # a wrangler project (wrangler.jsonc/.json/.toml)
//	        name: site-staging                  # optional: overrides the config's name
//	        routes: ["staging.example.org/*"]   # optional: --route each (replaces the config's)
//	        vars: ["CANONICAL_HOST=staging.example.org", "SITE_VERSION={tag}"]
//	        live: [{url: "https://staging.example.org/", header: "x-site-worker: site-staging"}]
//	  prod:
//	    workers:                                # IN ORDER: dependencies first
//	      - dir: admin
//	        before: ./check-admin-secrets.sh    # optional: a repo's own preflight
//	        secrets: [ADMIN_USERS, NTFY_TOKEN?] # from the environment (wrangler secret bulk); NAME? = only if set
//	        migrate: [ADMIN_DB]                 # wrangler d1 migrations apply <binding> --remote
//	        live: [{url: "https://example.org/admin/health", json: ["adminDb=true", "dryRun=false"]}]
//	      - dir: site-www
//	        name: site
//	        routes: ["example.org/*", "www.example.org/*"]
//	        vars: ["CANONICAL_HOST=example.org", "SENDER=${MAIL_SENDER:-no-reply@example.org}"]
//	        migrate: [USERS_DB]
//	        seed: ./load-texts.sh https://example.org   # optional: data the new code reads
//	        live: [{url: "https://example.org/", status: 200}]
//
// Strings take {tag} {version} {sha} {mode} like all target data, and ${NAME}
// / ${NAME:-default} from the environment (the secret store's values, under
// `clog CI run`). A ${NAME} with no value and no default is an error.
//
// A new version can take a minute or more to reach every edge, and the old one keeps
// answering until then: a live check that only names the Worker passes on the
// OLD code. Check something the new version alone answers with, e.g. a var
// echoed as a header: vars: ["VERSION={tag}"], live: [{header: "x-version: {tag}"}].
//
// vars, live.json and live.header are "KEY=value" / "Name: value" STRINGS, not
// maps: the config loader lowercases map keys, and these keys are case-sensitive.
//
// ORDER OF WORK, so a failure leaves as little changed as possible:
//
//  1. Preflight, every Worker, before anything changes: its directory and
//     config, the `before` hook, and for each route in `routes`:
//     - a Worker CUSTOM DOMAIN on the host refuses (it beats every route);
//     - a host with no proxied A/AAAA/CNAME record refuses (a route only sees
//     proxied traffic). The deployer never writes DNS;
//     - the same pattern held by ANOTHER Worker refuses, unless
//     CLOG_TAKEOVER=1, which deletes those routes just before that Worker's
//     upload. A takeover is never a side effect of a plain deploy.
//  2. Each Worker in order: secrets, migrations, `seed`, takeover, `wrangler
//     deploy`, live checks. `seed` is a repo command (bash -c, from the repo
//     root) that loads data the new code reads: after the migrations that make
//     its tables, before the code that reads them. Not run by --dry-run. A Worker that does not exist yet is deployed first and
//     given its secrets right after (a secret needs a Worker to belong to).
//  3. Two-way service bindings: a binding to a Worker that does not exist yet
//     (the site binds the admin, the admin binds the site) cannot be uploaded.
//     That Worker is deployed from a copy of its config WITHOUT the binding,
//     and deployed again with it once every Worker in the list exists.
//
// CLOG_WORKERS="admin" (dirs or names, space- or comma-separated) deploys only
// those entries of the list, in list order: an admin-only change (a new admin
// on its allowlist secret) need not redeploy the site. Each named entry must
// exist in the mode's list.
//
// Live checks retry (Cloudflare takes a moment to route a new version) and fail
// the deploy: something in front of the Worker - a redirect rule, a custom
// domain, a cache rule - is exactly what they are there to catch.
func deployCloudflareWorkers(d Deployment) error {
	specs, err := workerSpecs(d)
	if err != nil {
		return err
	}
	if specs, err = onlyWorkers(specs, d.Env.Getenv("CLOG_WORKERS")); err != nil {
		return fmt.Errorf("CLOG_WORKERS: %w", err)
	}
	token, account := d.Env.Getenv("CLOUDFLARE_API_TOKEN"), d.Env.Getenv("CLOUDFLARE_ACCOUNT_ID")
	for k, v := range map[string]string{"CLOUDFLARE_API_TOKEN": token, "CLOUDFLARE_ACCOUNT_ID": account} {
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("$%s is not set: run this under `clog CI run` so the secret store supplies it", k)
		}
	}
	cf := cfWorkers{token: token, account: account, zones: map[string]string{}}
	takeover := d.Env.Getenv("CLOG_TAKEOVER") == "1"

	// ── 1. preflight: nothing below changes anything ──────────────────────────
	plans := make([]*workerPlan, 0, len(specs))
	for i, s := range specs {
		p, err := preflightWorker(d, cf, s, takeover)
		if err != nil {
			return fmt.Errorf("workers[%d] %s: %w", i, s.Dir, err)
		}
		plans = append(plans, p)
	}
	names := make([]string, len(plans))
	for i, p := range plans {
		names[i] = p.name
	}
	slog.Info("cloudflare-workers", "mode", d.Mode, "workers", strings.Join(names, " -> "), "version", ReleaseVersion())

	if d.DryRun {
		for _, p := range plans {
			fmt.Fprintf(d.Out, "dry-run: would deploy %s from %s/%s\n", p.name, p.spec.Dir, describePlan(p))
		}
		return nil
	}

	// ── 2. deploy in order ────────────────────────────────────────────────────
	var redo []*workerPlan
	for _, p := range plans {
		exists, err := cf.scriptExists(p.name)
		if err != nil {
			return err
		}
		missing, err := missingServices(cf, p)
		if err != nil {
			return err
		}
		if exists {
			if err := uploadSecrets(d, p); err != nil {
				return err
			}
		}
		if err := applyMigrations(p); err != nil {
			return err
		}
		if err := runSeed(d, p); err != nil {
			return err
		}
		if err := cf.deleteRoutes(p.takeover); err != nil {
			return err
		}
		if err := wranglerDeploy(d, p, missing); err != nil {
			return err
		}
		if !exists {
			if err := uploadSecrets(d, p); err != nil {
				return err
			}
		}
		if len(missing) > 0 {
			fmt.Fprintf(d.Out, "%s: deployed WITHOUT its binding(s) to %s (not deployed yet) - again at the end\n",
				p.name, strings.Join(missing, ", "))
			redo = append(redo, p)
		}
		if err := liveChecks(d, p); err != nil {
			return err
		}
		fmt.Fprintf(d.Out, "deployed %s (%s)\n", p.name, ReleaseVersion())
	}

	// ── 3. the bindings that could not exist on the first pass ────────────────
	for _, p := range redo {
		missing, err := missingServices(cf, p)
		if err != nil {
			return err
		}
		if len(missing) > 0 {
			return fmt.Errorf("%s binds %s, which does not exist even after this deploy: add it to ci.targets.%s.%s.workers, or deploy it first",
				p.name, strings.Join(missing, ", "), d.Target, d.Mode)
		}
		if err := wranglerDeploy(d, p, nil); err != nil {
			return err
		}
		if err := liveChecks(d, p); err != nil {
			return err
		}
		fmt.Fprintf(d.Out, "redeployed %s with all its bindings\n", p.name)
	}
	return nil
}

// ── the spec ──────────────────────────────────────────────────────────────────

// workerSpec is one entry of ci.targets.<name>.<mode>.workers.
type workerSpec struct {
	Dir     string      `json:"dir"`
	Name    string      `json:"name"`
	Routes  []string    `json:"routes"`
	Vars    []string    `json:"vars"`
	Secrets []string    `json:"secrets"`
	Migrate []string    `json:"migrate"`
	Before  string      `json:"before"`
	Seed    string      `json:"seed"`
	Live    []liveCheck `json:"live"`
}

// liveCheck is one GET that must answer as expected after a deploy.
type liveCheck struct {
	URL    string   `json:"url"`
	Status int      `json:"status"` // default 200
	Header string   `json:"header"` // "Name: value", exact value
	JSON   []string `json:"json"`   // "key=value": top-level JSON fields, compared as text
}

// workerSpecs reads and expands the mode's workers list.
func workerSpecs(d Deployment) ([]workerSpec, error) {
	t := d.Cfg.Targets[d.Target]
	row := t.data(d.Mode)
	if row == nil {
		return nil, fmt.Errorf("no %s: block, so it cannot deploy in %s mode", d.Mode, d.Mode)
	}
	raw, ok := row["workers"]
	if !ok || isEmptyValue(raw) {
		return nil, fmt.Errorf("ci.targets.%s.%s.workers is not set (a list of {dir, ...})", d.Target, d.Mode)
	}
	// The config arrives as map[string]any / []any: a JSON round trip gives the
	// typed struct with one set of rules. A single live check may be a map.
	b, err := json.Marshal(normaliseLive(raw))
	if err != nil {
		return nil, err
	}
	var specs []workerSpec
	if err := json.Unmarshal(b, &specs); err != nil {
		return nil, fmt.Errorf("ci.targets.%s.%s.workers: %w", d.Target, d.Mode, err)
	}
	if len(specs) == 0 {
		return nil, fmt.Errorf("ci.targets.%s.%s.workers is empty", d.Target, d.Mode)
	}
	seen := map[string]bool{}
	for i := range specs {
		s := &specs[i]
		if strings.TrimSpace(s.Dir) == "" {
			return nil, fmt.Errorf("ci.targets.%s.%s.workers[%d].dir is not set", d.Target, d.Mode, i)
		}
		x := func(v string) (string, error) { return expandValue(v, d) }
		var err error
		if s.Name, err = x(s.Name); err != nil {
			return nil, err
		}
		// before: and seed: are shell commands, run as written: the shell
		// expands their ${...}, not clog.
		for _, list := range [][]string{s.Routes, s.Vars} {
			for j := range list {
				if list[j], err = x(list[j]); err != nil {
					return nil, fmt.Errorf("workers[%d] %s: %w", i, s.Dir, err)
				}
			}
		}
		for j := range s.Vars {
			if !strings.Contains(s.Vars[j], "=") {
				return nil, fmt.Errorf("workers[%d] %s: var %q is not KEY=value", i, s.Dir, s.Vars[j])
			}
		}
		for j := range s.Live {
			c := &s.Live[j]
			if c.URL, err = x(c.URL); err != nil {
				return nil, err
			}
			if c.Header, err = x(c.Header); err != nil {
				return nil, err
			}
			if c.Header != "" && !strings.Contains(c.Header, ":") {
				return nil, fmt.Errorf("workers[%d] %s: live header %q is not \"Name: value\"", i, s.Dir, c.Header)
			}
			for _, kv := range c.JSON {
				if !strings.Contains(kv, "=") {
					return nil, fmt.Errorf("workers[%d] %s: live json %q is not key=value", i, s.Dir, kv)
				}
			}
			if c.Status == 0 {
				c.Status = http.StatusOK
			}
		}
		key := s.Dir + "|" + s.Name
		if seen[key] {
			return nil, fmt.Errorf("workers[%d]: %s is listed twice", i, s.Dir)
		}
		seen[key] = true
	}
	return specs, nil
}

// onlyWorkers keeps the entries named by dir (or its last path element) or by
// name. An empty selector keeps all.
func onlyWorkers(specs []workerSpec, sel string) ([]workerSpec, error) {
	words := strings.FieldsFunc(sel, func(r rune) bool { return r == ',' || r == ' ' })
	if len(words) == 0 {
		return specs, nil
	}
	var keep []workerSpec
	for _, w := range words {
		found := false
		for _, s := range specs {
			if w == s.Dir || w == filepath.Base(s.Dir) || (s.Name != "" && w == s.Name) {
				found = true
			}
		}
		if !found {
			var have []string
			for _, s := range specs {
				have = append(have, s.Dir)
			}
			return nil, fmt.Errorf("%q is not in this mode's workers (have: %s)", w, strings.Join(have, ", "))
		}
	}
	for _, s := range specs {
		for _, w := range words {
			if w == s.Dir || w == filepath.Base(s.Dir) || (s.Name != "" && w == s.Name) {
				keep = append(keep, s)
				break
			}
		}
	}
	return keep, nil
}

// normaliseLive turns `live: {url: ...}` into `live: [{url: ...}]`.
func normaliseLive(raw any) any {
	list, ok := raw.([]any)
	if !ok {
		return raw
	}
	for _, item := range list {
		if m, ok := item.(map[string]any); ok {
			if one, ok := m["live"].(map[string]any); ok {
				m["live"] = []any{one}
			}
		}
	}
	return list
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:-([^}]*))?\}`)

// expandValue applies {tag}-style tokens, then ${NAME} / ${NAME:-default}.
func expandValue(v string, d Deployment) (string, error) {
	v = expandTokens(v, d.Env, d.Mode)
	var missing []string
	out := envRef.ReplaceAllStringFunc(v, func(m string) string {
		g := envRef.FindStringSubmatch(m)
		if val := d.Env.Getenv(g[1]); val != "" {
			return val
		}
		if g[2] != "" {
			return g[3]
		}
		missing = append(missing, g[1])
		return m
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("$%s is not set (and has no ${NAME:-default})", strings.Join(missing, ", $"))
	}
	return out, nil
}

// ── preflight ─────────────────────────────────────────────────────────────────

// workerPlan is a preflighted Worker: what will be deployed and how.
type workerPlan struct {
	spec     workerSpec
	dir      string         // absolute
	config   string         // the wrangler config file name, in dir
	name     string         // the Worker name: spec.Name, else the config's
	services []string       // Workers its service bindings name (JSON configs only)
	raw      map[string]any // the parsed config (JSON configs only), for the bootstrap copy
	takeover []cfRoute      // other Workers' routes to delete before the upload
}

func describePlan(p *workerPlan) string {
	var parts []string
	parts = append(parts, p.config)
	if len(p.spec.Routes) > 0 {
		parts = append(parts, "routes "+strings.Join(p.spec.Routes, " "))
	}
	if len(p.spec.Secrets) > 0 {
		parts = append(parts, "secrets "+strings.Join(p.spec.Secrets, " "))
	}
	if len(p.spec.Migrate) > 0 {
		parts = append(parts, "migrate "+strings.Join(p.spec.Migrate, " "))
	}
	if p.spec.Seed != "" {
		parts = append(parts, "seed "+p.spec.Seed)
	}
	if len(p.takeover) > 0 {
		parts = append(parts, fmt.Sprintf("TAKEOVER of %d route(s)", len(p.takeover)))
	}
	return strings.Join(parts, ", ")
}

var wranglerConfigs = []string{"wrangler.jsonc", "wrangler.json", "wrangler.toml"}

func preflightWorker(d Deployment, cf cfWorkers, s workerSpec, takeover bool) (*workerPlan, error) {
	abs, err := filepath.Abs(s.Dir)
	if err != nil {
		return nil, err
	}
	p := &workerPlan{spec: s, dir: abs, name: s.Name}
	for _, c := range wranglerConfigs {
		if _, err := os.Stat(filepath.Join(abs, c)); err == nil {
			p.config = c
			break
		}
	}
	if p.config == "" {
		return nil, fmt.Errorf("no %s in %s", strings.Join(wranglerConfigs, " / "), s.Dir)
	}
	if strings.HasSuffix(p.config, ".toml") {
		if p.name == "" {
			return nil, fmt.Errorf("%s is TOML, which this deployer does not read: set name: in the target", p.config)
		}
	} else {
		b, err := os.ReadFile(filepath.Join(abs, p.config))
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(stripJSONC(b), &p.raw); err != nil {
			return nil, fmt.Errorf("%s/%s: %w", s.Dir, p.config, err)
		}
		if p.name == "" {
			p.name, _ = p.raw["name"].(string)
		}
		p.services = serviceNames(p.raw)
	}
	if p.name == "" {
		return nil, fmt.Errorf("no Worker name: set name: in the target or in %s", p.config)
	}
	for _, k := range s.Secrets {
		name, optional := secretName(k)
		if name == "" {
			return nil, fmt.Errorf("secrets: an empty name")
		}
		if !optional && d.Env.Getenv(name) == "" {
			return nil, fmt.Errorf("secret %s is not in the environment (secrets: lists names the secret store must supply; %s? if it may be absent)", name, name)
		}
	}

	if s.Before != "" {
		out, err := execCommand(".", "bash", "-c", s.Before)
		if out != "" {
			fmt.Fprintln(d.Out, out)
		}
		if err != nil {
			return nil, fmt.Errorf("before: %s: %w", s.Before, err)
		}
	}

	for _, pattern := range s.Routes {
		taken, err := cf.checkRoute(pattern, p.name)
		if err != nil {
			return nil, err
		}
		if len(taken) > 0 && !takeover {
			var who []string
			for _, r := range taken {
				who = append(who, fmt.Sprintf("%s -> %s", r.Pattern, r.Script))
			}
			return nil, fmt.Errorf("route %s belongs to another Worker (%s): nothing was changed. To move it to %s, run again with CLOG_TAKEOVER=1",
				pattern, strings.Join(who, ", "), p.name)
		}
		p.takeover = append(p.takeover, taken...)
	}
	return p, nil
}

// serviceNames lists the Workers a config's service bindings point at.
func serviceNames(cfg map[string]any) []string {
	var out []string
	list, _ := cfg["services"].([]any)
	for _, s := range list {
		if m, ok := s.(map[string]any); ok {
			if name, ok := m["service"].(string); ok && name != "" {
				out = append(out, name)
			}
		}
	}
	return out
}

// stripJSONC removes // and /* */ comments and trailing commas outside strings,
// so wrangler.jsonc parses as JSON.
func stripJSONC(in []byte) []byte {
	var out []byte
	inStr, esc := false, false
	for i := 0; i < len(in); i++ {
		c := in[i]
		if inStr {
			out = append(out, c)
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			continue
		}
		switch {
		case c == '"':
			inStr = true
			out = append(out, c)
		case c == '/' && i+1 < len(in) && in[i+1] == '/':
			for i < len(in) && in[i] != '\n' {
				i++
			}
			out = append(out, '\n')
		case c == '/' && i+1 < len(in) && in[i+1] == '*':
			i += 2
			for i+1 < len(in) && !(in[i] == '*' && in[i+1] == '/') {
				i++
			}
			i++
		default:
			out = append(out, c)
		}
	}
	return trailingComma.ReplaceAll(out, []byte("$1"))
}

var trailingComma = regexp.MustCompile(`,(\s*[}\]])`)

// ── each Worker ───────────────────────────────────────────────────────────────

// missingServices lists the Workers p binds to that do not exist yet.
func missingServices(cf cfWorkers, p *workerPlan) ([]string, error) {
	var missing []string
	for _, svc := range p.services {
		if svc == p.name {
			continue
		}
		ok, err := cf.scriptExists(svc)
		if err != nil {
			return nil, err
		}
		if !ok {
			missing = append(missing, svc)
		}
	}
	return missing, nil
}

// secretName splits a secrets: entry: "NAME?" is optional, uploaded only when set.
func secretName(entry string) (string, bool) {
	entry = strings.TrimSpace(entry)
	if strings.HasSuffix(entry, "?") {
		return strings.TrimSuffix(entry, "?"), true
	}
	return entry, false
}

func uploadSecrets(d Deployment, p *workerPlan) error {
	if len(p.spec.Secrets) == 0 {
		return nil
	}
	vals := map[string]string{}
	var keys []string
	for _, k := range p.spec.Secrets {
		name, _ := secretName(k)
		if v := d.Env.Getenv(name); v != "" {
			vals[name] = v
			keys = append(keys, name)
		}
	}
	if len(vals) == 0 {
		return nil
	}
	b, err := json.Marshal(vals)
	if err != nil {
		return err
	}
	args := []string{"wrangler", "secret", "bulk", "--config", p.config}
	if p.spec.Name != "" {
		args = append(args, "--name", p.name)
	}
	if out, err := execInput(p.dir, b, "npx", args...); err != nil {
		return fmt.Errorf("%s: wrangler secret bulk: %w%s", p.name, err, indentOutput(out))
	}
	sort.Strings(keys)
	fmt.Fprintf(d.Out, "%s: secrets set: %s\n", p.name, strings.Join(keys, " "))
	return nil
}

// runSeed runs the Worker's `seed` command, if any, and shows its output.
func runSeed(d Deployment, p *workerPlan) error {
	if p.spec.Seed == "" {
		return nil
	}
	out, err := execCommand(".", "bash", "-c", p.spec.Seed)
	if out != "" {
		fmt.Fprintln(d.Out, strings.TrimRight(out, "\n"))
	}
	if err != nil {
		return fmt.Errorf("%s: seed: %s: %w", p.name, p.spec.Seed, err)
	}
	return nil
}

func applyMigrations(p *workerPlan) error {
	for _, binding := range p.spec.Migrate {
		out, err := execCommand(p.dir, "npx", "wrangler", "d1", "migrations", "apply", binding, "--remote", "--config", p.config)
		if err != nil {
			return fmt.Errorf("%s: d1 migrations apply %s: %w%s", p.name, binding, err, indentOutput(out))
		}
		slog.Info("d1 migrations applied", "worker", p.name, "binding", binding)
	}
	return nil
}

// bootstrapConfig is the name of the copy written WITHOUT some service
// bindings. It sits beside the real config so its relative paths still hold,
// and is removed after the upload.
const bootstrapConfig = ".clog-bootstrap.wrangler.json"

func wranglerDeploy(d Deployment, p *workerPlan, without []string) error {
	config := p.config
	if len(without) > 0 {
		copyCfg := map[string]any{}
		for k, v := range p.raw {
			copyCfg[k] = v
		}
		var keep []any
		list, _ := p.raw["services"].([]any)
		for _, s := range list {
			m, _ := s.(map[string]any)
			if name, _ := m["service"].(string); !contains(without, name) {
				keep = append(keep, s)
			}
		}
		if len(keep) == 0 {
			delete(copyCfg, "services")
		} else {
			copyCfg["services"] = keep
		}
		b, err := json.MarshalIndent(copyCfg, "", "  ")
		if err != nil {
			return err
		}
		path := filepath.Join(p.dir, bootstrapConfig)
		if err := os.WriteFile(path, b, 0o644); err != nil {
			return err
		}
		defer os.Remove(path) //nolint:errcheck // best effort
		config = bootstrapConfig
	}

	branch := gitBranch(d.Env)
	args := []string{"wrangler", "deploy", "--config", config,
		"--message", fmt.Sprintf("%s (%s from %s)", ReleaseVersion(), d.Mode, branch)}
	if p.spec.Name != "" {
		args = append(args, "--name", p.name)
	}
	for _, r := range p.spec.Routes {
		args = append(args, "--route", r)
	}
	for _, v := range p.spec.Vars {
		k, val, _ := strings.Cut(v, "=")
		args = append(args, "--var", k+":"+val)
	}
	out, err := execCommand(p.dir, "npx", args...)
	if err != nil {
		return fmt.Errorf("%s: wrangler deploy: %w%s", p.name, err, indentOutput(out))
	}
	return nil
}

// ── live checks ───────────────────────────────────────────────────────────────

// liveGet fetches a URL without following redirects - a redirect where a page
// should be is one of the things a live check exists to see.
var liveGet = func(u string) (int, http.Header, string, error) {
	c := &http.Client{
		Timeout:       15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := c.Get(u) //nolint:gosec // the url comes from validated config
	if err != nil {
		return 0, nil, "", err
	}
	defer resp.Body.Close() //nolint:errcheck // read-only
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, resp.Header, string(b), nil
}

var (
	liveAttempts = 30 // ~2.5 min: a new version reached every edge in 30-60 s in practice
	liveWait     = 5 * time.Second
	sleep        = time.Sleep
)

func liveChecks(d Deployment, p *workerPlan) error {
	for _, c := range p.spec.Live {
		var why string
		for attempt := 1; attempt <= liveAttempts; attempt++ {
			why = checkOnce(c)
			if why == "" {
				break
			}
			if attempt < liveAttempts {
				sleep(liveWait)
			}
		}
		if why != "" {
			return fmt.Errorf("%s is deployed but %s does not answer as it should: %s", p.name, c.URL, why)
		}
		fmt.Fprintf(d.Out, "%s: live ok %s\n", p.name, c.URL)
	}
	return nil
}

// checkOnce returns "" when the check passes, else what was wrong.
func checkOnce(c liveCheck) string {
	status, header, body, err := liveGet(c.URL)
	if err != nil {
		return err.Error()
	}
	if status != c.Status {
		if loc := header.Get("Location"); loc != "" {
			return fmt.Sprintf("HTTP %d -> %s, want %d", status, loc, c.Status)
		}
		return fmt.Sprintf("HTTP %d, want %d", status, c.Status)
	}
	if c.Header != "" {
		name, want, _ := strings.Cut(c.Header, ":")
		if got := header.Get(strings.TrimSpace(name)); got != strings.TrimSpace(want) {
			return fmt.Sprintf("header %s is %q, want %q", strings.TrimSpace(name), got, strings.TrimSpace(want))
		}
	}
	if len(c.JSON) > 0 {
		return jsonMismatch(body, c.JSON)
	}
	return ""
}

// jsonMismatch compares top-level fields of a JSON object, as text.
func jsonMismatch(body string, want []string) string {
	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		return "not a JSON object"
	}
	var bad []string
	for _, kv := range want {
		k, v, _ := strings.Cut(kv, "=")
		val, ok := got[k]
		if !ok || jsonText(val) != v {
			bad = append(bad, fmt.Sprintf("%s=%s (want %s)", k, jsonText(val), v))
		}
	}
	if len(bad) > 0 {
		return strings.Join(bad, ", ")
	}
	return ""
}

func jsonText(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}

// ── the Cloudflare API, for Workers ───────────────────────────────────────────

type cfWorkers struct {
	token, account string
	zones          map[string]string // host -> zone id, cached per run
}

type cfRoute struct {
	ID      string `json:"id"`
	Pattern string `json:"pattern"`
	Script  string `json:"script"`
	zone    string
}

// scriptExists asks whether a Worker of this name exists in the account.
func (c cfWorkers) scriptExists(name string) (bool, error) {
	status, r, err := cfCall(c.token, http.MethodGet,
		"/accounts/"+url.PathEscape(c.account)+"/workers/scripts/"+url.PathEscape(name)+"/settings", nil)
	if err != nil {
		return false, err
	}
	switch {
	case status == http.StatusOK && r.Success:
		return true, nil
	case status == http.StatusNotFound:
		return false, nil
	}
	return false, fmt.Errorf("cannot tell whether Worker %s exists (HTTP %d: %s) - the token needs Account > Workers Scripts > Edit",
		name, status, r.cfErrors())
}

// routeHost is a route pattern's host: "*.example.org/*" -> "example.org" (for
// the zone), with wildcard reporting whether it had a leading "*.".
func routeHost(pattern string) (host string, wildcard bool) {
	host, _, _ = strings.Cut(pattern, "/")
	if strings.HasPrefix(host, "*.") {
		return strings.TrimPrefix(host, "*."), true
	}
	return strings.TrimPrefix(host, "*"), false
}

// zoneFor finds the zone that owns a host: the longest suffix that is a zone.
func (c cfWorkers) zoneFor(host string) (string, error) {
	if id, ok := c.zones[host]; ok {
		return id, nil
	}
	labels := strings.Split(host, ".")
	for i := 0; i < len(labels)-1; i++ {
		name := strings.Join(labels[i:], ".")
		status, r, err := cfCall(c.token, http.MethodGet, "/zones?name="+url.QueryEscape(name), nil)
		if err != nil {
			return "", err
		}
		if status != http.StatusOK || !r.Success {
			return "", fmt.Errorf("cannot list zones (HTTP %d: %s) - the token needs Zone > Zone > Read", status, r.cfErrors())
		}
		var zones []struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(r.Result, &zones)
		if len(zones) > 0 {
			c.zones[host] = zones[0].ID
			return zones[0].ID, nil
		}
	}
	return "", fmt.Errorf("no Cloudflare zone in this account holds %s", host)
}

// checkRoute preflights one route pattern for the Worker `mine`: it returns
// the routes on that exact pattern that belong to another Worker, and refuses
// outright when the host cannot reach a route at all.
func (c cfWorkers) checkRoute(pattern, mine string) ([]cfRoute, error) {
	host, wildcard := routeHost(pattern)
	zone, err := c.zoneFor(host)
	if err != nil {
		return nil, err
	}

	if !wildcard {
		// A Worker custom domain on the host beats every route.
		status, r, err := cfCall(c.token, http.MethodGet,
			"/accounts/"+url.PathEscape(c.account)+"/workers/domains?hostname="+url.QueryEscape(host), nil)
		if err != nil {
			return nil, err
		}
		if status == http.StatusOK && r.Success {
			var doms []struct {
				Hostname string `json:"hostname"`
				Service  string `json:"service"`
			}
			_ = json.Unmarshal(r.Result, &doms)
			for _, dm := range doms {
				if dm.Hostname == host && dm.Service != mine {
					return nil, fmt.Errorf("%s is a custom domain of Worker %s, which beats any route: remove it there first (dashboard: Workers > %s > Domains & Routes)",
						host, dm.Service, dm.Service)
				}
			}
		}

		// A route only sees traffic for a proxied record.
		status, r, err = cfCall(c.token, http.MethodGet,
			"/zones/"+url.PathEscape(zone)+"/dns_records?name="+url.QueryEscape(host), nil)
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK || !r.Success {
			return nil, fmt.Errorf("cannot read DNS for %s (HTTP %d: %s) - the token needs Zone > DNS > Read", host, status, r.cfErrors())
		}
		var recs []struct {
			Type    string `json:"type"`
			Proxied bool   `json:"proxied"`
		}
		_ = json.Unmarshal(r.Result, &recs)
		var proxied, other bool
		for _, rec := range recs {
			switch rec.Type {
			case "A", "AAAA", "CNAME":
				if rec.Proxied {
					proxied = true
				} else {
					other = true
				}
			}
		}
		switch {
		case !proxied && other:
			return nil, fmt.Errorf("%s has a DNS record that is not proxied, so the route would never see its traffic: turn the proxy on (orange cloud)", host)
		case !proxied:
			return nil, fmt.Errorf("%s has no DNS record, so the route would never see traffic: add a proxied one (AAAA 100:: is the usual placeholder for a Worker-only host). clog never writes DNS", host)
		}
	}

	status, r, err := cfCall(c.token, http.MethodGet, "/zones/"+url.PathEscape(zone)+"/workers/routes", nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK || !r.Success {
		return nil, fmt.Errorf("cannot list Worker routes on %s (HTTP %d: %s) - the token needs Zone > Workers Routes > Edit", host, status, r.cfErrors())
	}
	var routes []cfRoute
	_ = json.Unmarshal(r.Result, &routes)
	var taken []cfRoute
	for _, rt := range routes {
		if rt.Pattern == pattern && rt.Script != mine {
			rt.zone = zone
			taken = append(taken, rt)
		}
	}
	return taken, nil
}

// deleteRoutes removes other Workers' routes: a takeover, CLOG_TAKEOVER=1 only.
func (c cfWorkers) deleteRoutes(routes []cfRoute) error {
	for _, rt := range routes {
		status, r, err := cfCall(c.token, http.MethodDelete,
			"/zones/"+url.PathEscape(rt.zone)+"/workers/routes/"+url.PathEscape(rt.ID), nil)
		if err != nil {
			return err
		}
		if !r.Success {
			return fmt.Errorf("cannot remove route %s from %s (HTTP %d: %s)", rt.Pattern, rt.Script, status, r.cfErrors())
		}
		slog.Warn("takeover: route removed", "pattern", rt.Pattern, "from", rt.Script)
	}
	return nil
}

// ── probe ─────────────────────────────────────────────────────────────────────

// probeWorkers asks each Worker's live checks once, then the usual "nothing
// private is public" paths on each distinct origin they name.
func probeWorkers(d Deployment) []ProbeFinding {
	specs, err := workerSpecs(d)
	if err != nil {
		return []ProbeFinding{warn(d, "workers known", err.Error())}
	}
	var out []ProbeFinding
	origins := map[string]bool{}
	var order []string
	for _, s := range specs {
		if len(s.Live) == 0 {
			out = append(out, warn(d, "live check", s.Dir+" has no live: check, so nothing is asked of it"))
		}
		for _, c := range s.Live {
			if why := checkOnce(c); why != "" {
				out = append(out, fail(d, "answers as configured", c.URL+": "+why))
			} else {
				out = append(out, pass(d, "answers as configured", c.URL))
			}
			if u, err := url.Parse(c.URL); err == nil && u.Host != "" {
				o := u.Scheme + "://" + u.Host
				if !origins[o] {
					origins[o] = true
					order = append(order, o)
				}
			}
		}
	}
	for _, o := range order {
		for _, p := range exposedPaths {
			status, _, err := httpGet(o + p)
			switch {
			case err != nil:
				out = append(out, warn(d, "not serving "+p, fmt.Sprintf("GET %s%s: %v", o, p, err)))
			case status == http.StatusOK:
				out = append(out, fail(d, "not serving "+p, fmt.Sprintf("GET %s%s returned 200 - this path is public", o, p)))
			default:
				out = append(out, pass(d, "not serving "+p, fmt.Sprintf("%s returns %d", o, status)))
			}
		}
	}
	return out
}
