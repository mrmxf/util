//  Copyright ©2017-2025  Mr MXF   info@mrmxf.com
//  BSD-3-Clause License           https://opensource.org/license/bsd-3-clause/

package ci

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeWorkersAPI is the slice of the Cloudflare API the Workers deployer reads:
// scripts, zones, custom domains, DNS records and Worker routes.
type fakeWorkersAPI struct {
	mu      sync.Mutex
	scripts map[string]bool
	zones   map[string]string              // zone name -> id
	dns     map[string][]map[string]any    // host -> records
	domains map[string]string              // host -> Worker
	routes  map[string][]map[string]string // zone id -> routes
	calls   []string
}

func (f *fakeWorkersAPI) serve(t *testing.T) {
	t.Helper()
	ok := func(w http.ResponseWriter, v any) {
		b, _ := json.Marshal(map[string]any{"success": true, "result": v})
		_, _ = w.Write(b)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/settings") && strings.Contains(p, "/workers/scripts/"):
			name := strings.TrimSuffix(strings.TrimPrefix(p, "/accounts/acct/workers/scripts/"), "/settings")
			if f.scripts[name] {
				ok(w, map[string]any{})
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":10007,"message":"not found"}]}`))
		case p == "/zones":
			name := r.URL.Query().Get("name")
			if id, found := f.zones[name]; found {
				ok(w, []map[string]string{{"id": id}})
			} else {
				ok(w, []any{})
			}
		case p == "/accounts/acct/workers/domains":
			h := r.URL.Query().Get("hostname")
			if svc, found := f.domains[h]; found {
				ok(w, []map[string]string{{"hostname": h, "service": svc}})
			} else {
				ok(w, []any{})
			}
		case strings.HasSuffix(p, "/dns_records"):
			ok(w, f.dns[r.URL.Query().Get("name")])
		case strings.HasSuffix(p, "/workers/routes") && r.Method == http.MethodGet:
			zone := strings.Split(p, "/")[2]
			ok(w, f.routes[zone])
		case strings.Contains(p, "/workers/routes/") && r.Method == http.MethodDelete:
			ok(w, map[string]any{})
		default:
			t.Errorf("unexpected Cloudflare call %s %s", r.Method, p)
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	prev := cfAPIBase
	cfAPIBase = srv.URL
	t.Cleanup(func() { cfAPIBase = prev; srv.Close() })
}

func proxied() []map[string]any { return []map[string]any{{"type": "AAAA", "proxied": true}} }

// workerDir writes a wrangler.jsonc (with comments, a URL and a trailing
// comma, as real ones have) and returns its directory.
func workerDir(t *testing.T, name string, services ...string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var svc []string
	for _, s := range services {
		svc = append(svc, fmt.Sprintf(`{ "binding": "B", "service": %q }, // to %s`, s, s))
	}
	body := fmt.Sprintf(`{
  // %s - the worker
  "$schema": "https://example.org/schema.json", /* a URL with // in a string */
  "name": %q,
  "main": "src/index.js",
  "services": [ %s
  ],
}`, name, name, strings.Join(svc, "\n"))
	if err := os.WriteFile(filepath.Join(dir, "wrangler.jsonc"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// fakeWrangler records every command; a `wrangler deploy` makes its Worker
// exist in the fake API, as the real one does.
type fakeWrangler struct {
	api     *fakeWorkersAPI
	calls   []string
	stdin   []string
	configs []string // the config each deploy used, read at deploy time
	failOn  string
}

func (fw *fakeWrangler) install(t *testing.T) {
	t.Helper()
	prevC, prevI := execCommand, execInput
	execCommand = func(dir, name string, args ...string) (string, error) {
		if name == "git" {
			return "main", nil // gitBranch, for the deploy message
		}
		line := filepath.Base(dir) + ": " + name + " " + strings.Join(args, " ")
		fw.calls = append(fw.calls, line)
		if fw.failOn != "" && strings.Contains(line, fw.failOn) {
			return "boom", errors.New("exit 1")
		}
		if len(args) > 1 && args[1] == "deploy" {
			worker := filepath.Base(dir)
			for i, a := range args {
				if a == "--name" {
					worker = args[i+1]
				}
				if a == "--config" {
					b, _ := os.ReadFile(filepath.Join(dir, args[i+1]))
					fw.configs = append(fw.configs, filepath.Base(dir)+" "+args[i+1]+" "+string(b))
				}
			}
			fw.api.mu.Lock()
			fw.api.scripts[worker] = true
			fw.api.mu.Unlock()
		}
		return "", nil
	}
	execInput = func(dir string, input []byte, name string, args ...string) (string, error) {
		fw.calls = append(fw.calls, filepath.Base(dir)+": "+name+" "+strings.Join(args, " "))
		fw.stdin = append(fw.stdin, string(input))
		return "", nil
	}
	t.Cleanup(func() { execCommand, execInput = prevC, prevI })
}

// liveAnswers swaps the live GET for canned answers by URL.
func liveAnswers(t *testing.T, answers map[string]func() (int, http.Header, string)) *int {
	t.Helper()
	asked := 0
	prevG, prevS := liveGet, sleep
	liveGet = func(u string) (int, http.Header, string, error) {
		asked++
		if a, ok := answers[u]; ok {
			s, h, b := a()
			return s, h, b, nil
		}
		return 0, nil, "", errors.New("no answer for " + u)
	}
	sleep = func(time.Duration) {}
	t.Cleanup(func() { liveGet, sleep = prevG, prevS })
	return &asked
}

func siteAPI() *fakeWorkersAPI {
	return &fakeWorkersAPI{
		scripts: map[string]bool{"admin": true, "site": true},
		zones:   map[string]string{"example.org": "z1"},
		dns:     map[string][]map[string]any{"example.org": proxied(), "www.example.org": proxied()},
		domains: map[string]string{},
		routes:  map[string][]map[string]string{},
	}
}

// siteTarget: an admin (secrets, migrations, a JSON health check) then the web
// Worker (routes, vars, a header check), both in prod.
func siteTarget(t *testing.T, adminDir, siteDir string, env map[string]string) (Config, Env) {
	t.Helper()
	prod := map[string]any{"workers": []any{
		map[string]any{
			"dir": adminDir, "secrets": []any{"ADMIN_USERS"}, "migrate": []any{"ADMIN_DB"},
			"live": map[string]any{"url": "https://example.org/admin/health", "json": []any{"adminDb=true", "dryRun=false"}},
		},
		map[string]any{
			"dir": siteDir, "name": "site", "routes": []any{"example.org/*", "www.example.org/*"},
			"vars":    []any{"CANONICAL_HOST=example.org", "SENDER=${SENDER:-no-reply@example.org}", "VERSION={mode}"},
			"migrate": []any{"USERS_DB"},
			"live":    []any{map[string]any{"url": "https://example.org/", "header": "x-site-worker: site"}},
		},
	}}
	cfg := Config{Targets: map[string]Target{"site": {Kind: KindCloudflareWork, Prod: prod}}}
	vars := map[string]string{"CLOUDFLARE_API_TOKEN": "tok", "CLOUDFLARE_ACCOUNT_ID": "acct", "ADMIN_USERS": `[{"email":"a@b.c"}]`}
	for k, v := range env {
		vars[k] = v
	}
	return cfg, laptop(vars, fakeGit{})
}

func healthy() map[string]func() (int, http.Header, string) {
	return map[string]func() (int, http.Header, string){
		"https://example.org/admin/health": func() (int, http.Header, string) {
			return 200, http.Header{}, `{"adminDb":true,"dryRun":false,"other":1}`
		},
		"https://example.org/": func() (int, http.Header, string) {
			return 200, http.Header{"X-Site-Worker": []string{"site"}}, "<html>"
		},
	}
}

func TestWorkersDeployInOrderWithSecretsMigrationsVarsAndLiveChecks(t *testing.T) {
	api := siteAPI()
	api.serve(t)
	fw := &fakeWrangler{api: api}
	fw.install(t)
	liveAnswers(t, healthy())
	cfg, env := siteTarget(t, workerDir(t, "admin"), workerDir(t, "site-www"), nil)

	var out bytes.Buffer
	if err := Deploy(env, cfg, ModeProd, "", false, &out); err != nil {
		t.Fatalf("deploy: %v\n%s", err, out.String())
	}
	want := []string{
		"admin: npx wrangler secret bulk --config wrangler.jsonc",
		"admin: npx wrangler d1 migrations apply ADMIN_DB --remote --config wrangler.jsonc",
		"admin: npx wrangler deploy --config wrangler.jsonc --message",
		"site-www: npx wrangler d1 migrations apply USERS_DB --remote --config wrangler.jsonc",
		"site-www: npx wrangler deploy --config wrangler.jsonc --message",
	}
	if len(fw.calls) != len(want) {
		t.Fatalf("calls:\n%s", strings.Join(fw.calls, "\n"))
	}
	for i, w := range want {
		if !strings.HasPrefix(fw.calls[i], w) {
			t.Errorf("call %d = %q, want prefix %q", i, fw.calls[i], w)
		}
	}
	site := fw.calls[4]
	for _, part := range []string{"--name site", "--route example.org/*", "--route www.example.org/*",
		"--var CANONICAL_HOST:example.org", "--var SENDER:no-reply@example.org", "--var VERSION:prod"} {
		if !strings.Contains(site, part) {
			t.Errorf("site deploy lacks %q: %s", part, site)
		}
	}
	if fw.stdin[0] != `{"ADMIN_USERS":"[{\"email\":\"a@b.c\"}]"}` {
		t.Errorf("secrets went in as %q", fw.stdin[0])
	}
	if strings.Contains(strings.Join(fw.calls, " "), "a@b.c") {
		t.Error("a secret value reached argv")
	}
}

func TestWorkersRouteOfAnotherWorkerRefusesUnlessTakeover(t *testing.T) {
	api := siteAPI()
	api.routes["z1"] = []map[string]string{{"id": "r1", "pattern": "example.org/*", "script": "old-site"}}
	api.serve(t)
	fw := &fakeWrangler{api: api}
	fw.install(t)
	liveAnswers(t, healthy())

	cfg, env := siteTarget(t, workerDir(t, "admin"), workerDir(t, "site-www"), nil)
	err := Deploy(env, cfg, ModeProd, "", false, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "old-site") || !strings.Contains(err.Error(), "CLOG_TAKEOVER=1") {
		t.Fatalf("want a refusal naming old-site, got %v", err)
	}
	if len(fw.calls) != 0 {
		t.Fatalf("preflight must change nothing, ran: %v", fw.calls)
	}

	cfg, env = siteTarget(t, workerDir(t, "admin"), workerDir(t, "site-www"), map[string]string{"CLOG_TAKEOVER": "1"})
	if err := Deploy(env, cfg, ModeProd, "", false, &bytes.Buffer{}); err != nil {
		t.Fatalf("takeover: %v", err)
	}
	var del, deploy int
	for i, c := range api.calls {
		if c == "DELETE /zones/z1/workers/routes/r1" {
			del = i
		}
	}
	for i, c := range fw.calls {
		if strings.HasPrefix(c, "site-www: npx wrangler deploy") {
			deploy = i
		}
	}
	if del == 0 || deploy == 0 {
		t.Fatalf("takeover did not delete then deploy: api %v / wrangler %v", api.calls, fw.calls)
	}
}

func TestWorkersPreflightRefusesUnreachableHosts(t *testing.T) {
	cases := map[string]func(*fakeWorkersAPI){
		"has no DNS record": func(a *fakeWorkersAPI) { delete(a.dns, "www.example.org") },
		"is not proxied": func(a *fakeWorkersAPI) {
			a.dns["www.example.org"] = []map[string]any{{"type": "CNAME", "proxied": false}}
		},
		"custom domain of Worker": func(a *fakeWorkersAPI) { a.domains["example.org"] = "pages-thing" },
		"no Cloudflare zone":      func(a *fakeWorkersAPI) { a.zones = map[string]string{} },
	}
	for want, breakIt := range cases {
		t.Run(want, func(t *testing.T) {
			api := siteAPI()
			breakIt(api)
			api.serve(t)
			fw := &fakeWrangler{api: api}
			fw.install(t)
			cfg, env := siteTarget(t, workerDir(t, "admin"), workerDir(t, "site-www"), nil)
			err := Deploy(env, cfg, ModeProd, "", false, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("want %q, got %v", want, err)
			}
			if len(fw.calls) != 0 {
				t.Fatalf("nothing may change before preflight passes: %v", fw.calls)
			}
		})
	}
}

// The site binds the admin and the admin binds the site, and neither exists:
// the admin goes up without its binding, the site with all of its, then the
// admin again with everything.
func TestWorkersTwoWayBindingsOnTheFirstDeploy(t *testing.T) {
	api := siteAPI()
	api.scripts = map[string]bool{}
	api.serve(t)
	fw := &fakeWrangler{api: api}
	fw.install(t)
	liveAnswers(t, healthy())
	cfg, env := siteTarget(t, workerDir(t, "admin", "site"), workerDir(t, "site-www", "admin"), nil)

	var out bytes.Buffer
	if err := Deploy(env, cfg, ModeProd, "", false, &out); err != nil {
		t.Fatalf("deploy: %v\n%s", err, out.String())
	}
	if len(fw.configs) != 3 {
		t.Fatalf("want 3 uploads (admin bare, site, admin again), got:\n%s", strings.Join(fw.configs, "\n---\n"))
	}
	if !strings.HasPrefix(fw.configs[0], "admin "+bootstrapConfig) || strings.Contains(fw.configs[0], `"services"`) {
		t.Errorf("first admin upload should be the copy without services: %s", fw.configs[0])
	}
	if !strings.HasPrefix(fw.configs[1], "site-www wrangler.jsonc") || !strings.HasPrefix(fw.configs[2], "admin wrangler.jsonc") {
		t.Errorf("then the site, then the admin in full: %v", fw.configs[1:])
	}
	// A new Worker gets its secrets after its first upload, not before.
	var deployIdx, secretIdx int
	for i, c := range fw.calls {
		if strings.HasPrefix(c, "admin: npx wrangler deploy") && deployIdx == 0 {
			deployIdx = i + 1
		}
		if strings.HasPrefix(c, "admin: npx wrangler secret bulk") {
			secretIdx = i + 1
		}
	}
	if !(deployIdx > 0 && secretIdx > deployIdx) {
		t.Errorf("secrets before the Worker existed: %v", fw.calls)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(fw.configs[0]), bootstrapConfig)); err == nil {
		t.Error("the bootstrap copy was left behind")
	}
	if !strings.Contains(out.String(), "redeployed admin with all its bindings") {
		t.Errorf("output: %s", out.String())
	}
}

func TestWorkersLiveCheckFailureNamesTheProblem(t *testing.T) {
	api := siteAPI()
	api.serve(t)
	fw := &fakeWrangler{api: api}
	fw.install(t)
	answers := healthy()
	answers["https://example.org/"] = func() (int, http.Header, string) {
		return 302, http.Header{"Location": []string{"https://elsewhere.example/"}}, ""
	}
	asked := liveAnswers(t, answers)
	cfg, env := siteTarget(t, workerDir(t, "admin"), workerDir(t, "site-www"), nil)

	err := Deploy(env, cfg, ModeProd, "", false, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "HTTP 302 -> https://elsewhere.example/") {
		t.Fatalf("got %v", err)
	}
	if *asked != 1+liveAttempts {
		t.Errorf("asked %d times, want the admin once and the site %d times", *asked, liveAttempts)
	}
}

func TestWorkersSpecErrors(t *testing.T) {
	dir := workerDir(t, "w")
	cases := map[string]map[string]any{
		"not set (and has no": {"dir": dir, "vars": []any{"X=${NOPE}"}},
		"is not KEY=value":    {"dir": dir, "vars": []any{"JUSTAKEY"}},
		"is not key=value":    {"dir": dir, "live": map[string]any{"url": "https://x/", "json": []any{"bad"}}},
		"dir is not set":      {"name": "w"},
	}
	for want, w := range cases {
		cfg := Config{Targets: map[string]Target{"site": {Kind: KindCloudflareWork, Dev: map[string]any{"workers": []any{w}}}}}
		d := Deployment{Env: laptop(map[string]string{}, fakeGit{}), Cfg: cfg, Mode: ModeDev, Target: "site"}
		if _, err := workerSpecs(d); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
}

func TestWorkersDryRunChangesNothing(t *testing.T) {
	api := siteAPI()
	api.serve(t)
	fw := &fakeWrangler{api: api}
	fw.install(t)
	cfg, env := siteTarget(t, workerDir(t, "admin"), workerDir(t, "site-www"), nil)
	var out bytes.Buffer
	if err := Deploy(env, cfg, ModeProd, "", true, &out); err != nil {
		t.Fatal(err)
	}
	if len(fw.calls) != 0 {
		t.Errorf("dry run ran %v", fw.calls)
	}
	for _, c := range api.calls {
		if !strings.HasPrefix(c, "GET ") {
			t.Errorf("dry run changed Cloudflare: %s", c)
		}
	}
	if !strings.Contains(out.String(), "dry-run: would deploy site from") {
		t.Errorf("output: %s", out.String())
	}
}

func TestStripJSONC(t *testing.T) {
	in := `{ "a": "http://x//y", // c
	/* block */ "b": [1, 2,], "c": "say \"/*\"", }`
	var v map[string]any
	if err := json.Unmarshal(stripJSONC([]byte(in)), &v); err != nil {
		t.Fatalf("%v: %s", err, stripJSONC([]byte(in)))
	}
	if v["a"] != "http://x//y" || v["c"] != `say "/*"` {
		t.Errorf("strings damaged: %v", v)
	}
}

func TestWorkersScanDefaultIsTheWorktree(t *testing.T) {
	cfg := Config{Targets: map[string]Target{"site": {Kind: KindCloudflareWork, Prod: map[string]any{"workers": []any{}}}}}
	a, err := ArtifactScan(laptop(map[string]string{}, fakeGit{}), cfg, ModeProd, "site")
	if err != nil {
		t.Fatal(err)
	}
	if a.Vuln != VulnRepo || a.Ref != "." {
		t.Errorf("got %s %q, want repo .", a.Vuln, a.Ref)
	}
}

func TestWorkersSubsetWithClogWorkers(t *testing.T) {
	api := siteAPI()
	api.serve(t)
	fw := &fakeWrangler{api: api}
	fw.install(t)
	liveAnswers(t, healthy())
	cfg, env := siteTarget(t, workerDir(t, "admin"), workerDir(t, "site-www"), map[string]string{"CLOG_WORKERS": "admin"})
	if err := Deploy(env, cfg, ModeProd, "", false, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	for _, c := range fw.calls {
		if strings.HasPrefix(c, "site-www:") {
			t.Errorf("the site was deployed: %s", c)
		}
	}
	cfg, env = siteTarget(t, workerDir(t, "admin"), workerDir(t, "site-www"), map[string]string{"CLOG_WORKERS": "nope"})
	if err := Deploy(env, cfg, ModeProd, "", false, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), `"nope" is not in`) {
		t.Errorf("got %v", err)
	}
}

func TestWorkersOptionalSecretsGoOnlyWhenSet(t *testing.T) {
	api := siteAPI()
	api.serve(t)
	fw := &fakeWrangler{api: api}
	fw.install(t)
	liveAnswers(t, healthy())
	cfg, env := siteTarget(t, workerDir(t, "admin"), workerDir(t, "site-www"), map[string]string{"BREVO_API_KEY": "k"})
	admin := cfg.Targets["site"].Prod["workers"].([]any)[0].(map[string]any)
	admin["secrets"] = []any{"ADMIN_USERS", "BREVO_API_KEY?", "NTFY_TOKEN?"}

	var out bytes.Buffer
	if err := Deploy(env, cfg, ModeProd, "", false, &out); err != nil {
		t.Fatalf("deploy: %v\n%s", err, out.String())
	}
	if fw.stdin[0] != `{"ADMIN_USERS":"[{\"email\":\"a@b.c\"}]","BREVO_API_KEY":"k"}` {
		t.Errorf("secrets went in as %q", fw.stdin[0])
	}
	if !strings.Contains(out.String(), "secrets set: ADMIN_USERS BREVO_API_KEY\n") {
		t.Errorf("output: %s", out.String())
	}

	admin["secrets"] = []any{"ADMIN_USERS", "NTFY_TOKEN"}
	err := Deploy(env, cfg, ModeProd, "", true, &out)
	if err == nil || !strings.Contains(err.Error(), "secret NTFY_TOKEN is not in the environment") {
		t.Errorf("a required missing secret: %v", err)
	}
}

func TestWorkersSeedRunsAfterMigrationsBeforeTheUpload(t *testing.T) {
	api := siteAPI()
	api.serve(t)
	fw := &fakeWrangler{api: api}
	fw.install(t)
	liveAnswers(t, healthy())
	cfg, env := siteTarget(t, workerDir(t, "admin"), workerDir(t, "site-www"), nil)
	site := cfg.Targets["site"].Prod["workers"].([]any)[1].(map[string]any)
	site["seed"] = "./load-texts.sh https://example.org ${HOME}"

	var out bytes.Buffer
	if err := Deploy(env, cfg, ModeProd, "", true, &out); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if len(fw.calls) != 0 || !strings.Contains(out.String(), "seed ./load-texts.sh https://example.org ${HOME}") {
		t.Fatalf("a dry run plans the seed and runs nothing: %v\n%s", fw.calls, out.String())
	}

	if err := Deploy(env, cfg, ModeProd, "", false, &out); err != nil {
		t.Fatalf("deploy: %v\n%s", err, out.String())
	}
	var siteCalls []string
	for _, c := range fw.calls {
		if strings.HasPrefix(c, "site-www: ") || strings.HasPrefix(c, ".: ") {
			siteCalls = append(siteCalls, c)
		}
	}
	want := []string{
		"site-www: npx wrangler d1 migrations apply USERS_DB",
		".: bash -c ./load-texts.sh https://example.org ${HOME}", // as written: the shell expands it
		"site-www: npx wrangler deploy",
	}
	if len(siteCalls) != len(want) {
		t.Fatalf("site calls:\n%s", strings.Join(siteCalls, "\n"))
	}
	for i, w := range want {
		if !strings.HasPrefix(siteCalls[i], w) {
			t.Errorf("call %d = %q, want prefix %q", i, siteCalls[i], w)
		}
	}

	fw.calls, fw.failOn = nil, "load-texts"
	err := Deploy(env, cfg, ModeProd, "", false, &out)
	if err == nil || !strings.Contains(err.Error(), "site: seed: ./load-texts.sh") {
		t.Fatalf("a failed seed stops the deploy: %v", err)
	}
	for _, c := range fw.calls {
		if strings.HasPrefix(c, "site-www: npx wrangler deploy") {
			t.Fatal("the site was uploaded after its seed failed")
		}
	}
}
