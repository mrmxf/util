//  Copyright ©2017-2025  Mr MXF   info@mrmxf.com
//  BSD-3-Clause License           https://opensource.org/license/bsd-3-clause/

package ci

// configHelp is printed by `clog CI --config-help`. It is plain text kept in
// its own file so it can be edited without touching code. Audience: a coder
// (or an AI) who knows Infisical and GitHub/GitLab but has not wired this
// particular setup before. Keep it terse, literal and copy-pasteable; no
// backticks (Go raw string).
const configHelp = `clog CI --config-help : CI secrets via Infisical OIDC

STATUS
  implemented: config contract, clog CI run / require / policy / should / get / mode / targets /
  target, the mrmxf/clog workflows. No staging: a run is dev or prod (D-I.12).

MODEL
  CI yaml     : triggers + OIDC permission + one "clog CI run -- clog <verb>" per job. No secrets.
  .clog.yaml  : every non-secret value, incl. which Infisical project/env/identity to use.
  Infisical   : secrets only. CI logs in with the platform OIDC token (no stored credential).
  workflows   : mrmxf/clog/.github/workflows/{build-check,deploy-probe}.yaml@workflows
                  (@workflows moves; pin a release @vX.Y.Z to hold still)
                  (first step mrmxf/clog/.github/actions/clog-prepare); GitLab: mrmxf/clog gitlab/clog.gitlab-ci.yml
  gate        : clog CI show policy --format env >> $GITHUB_ENV
                  -> build_mode deploy_mode do_build do_deploy deploy_targets
                  -> if: env.do_build == 'true'   /   if: env.do_deploy == 'true'
                  (or in a script:  clog CI should deploy || exit 0)
  deploy      : one run per target (D-I.14):
                  for t in $deploy_targets; do
                    CLOG_TARGET="$t" clog CI run -- bash -c 'clog CI require deploy && clog deploy' || exit 1
                  done
  flow        : clog CI run -- clog <verb>
                = clog CI mode -> platform OIDC token -> POST <domain>/api/v1/auth/oidc-auth/login
                  -> GET <domain>/api/v4/secrets (imports merged) -> exec <verb> with secrets in env
                  (no Infisical CLI needed in CI; laptop uses the infisical login session)

MODE -> INFISICAL (clog CI mode decides; see clog CI mode --help)
  mode  when                                        infisical env  identity   login
  dev   laptop, PR, branch push, dispatch           dev            dev-uuid   OIDC (laptop: user login)
  prod  tag push / schedule that ci.policy.deploy.  prod           prod-uuid  OIDC
        prod accepts (tag glob + a vX.Y.Z release tag)
  Build mode and deploy mode are always the same. A PR gets NO secrets, ever.
  Force a mode: CLOG_MODE=prod (CLOG_ENV still read with a warning; =stage is an error).

.CLOG.YAML (keys are lowercase; values below are the contract)
  ci:
    artifact: "<name>"                       # workflows: build uploads / deploy downloads it
    title: "<slack title>"
    policy:                                  # clog CI show policy --help
      actors: [<login>]                      # optional: only these accounts build/deploy in CI
      build: [branch, tag, dispatch]         # branch|tag|dispatch|schedule|pr|local
      deploy:                                # keyed by MODE; PRs never deploy
        dev:  {branches: [main, rc, dev]}    # globs, * also matches "/"
        prod: {tags: ["v*"]}                       # + schedule: true to let scheduled runs deploy
    stack:                                   # what this repo builds: clog CI stack list
      - {name: site, type: hugo}             # hugo | golang | golang-lib | container | tinygo | node
      - name: web                            # node: npm ci + npm run build (bc-npm); list it
        type: node                           #   BEFORE a golang stack that embeds its output
        with: {dir: web, out: dist, artifact: web}   # artifact => _clog_build/artifacts/web-<version>.tar.gz
      - name: app                            # golang: bc-golang, per stack
        type: golang
        with: {go-main: ./cmd/app, exe: app, title: App, tags: [webembed],
               platforms: [linux/amd64, linux/arm64, darwin/amd64, darwin/arm64, windows/amd64, windows/arm64]}
      - name: box                            # a verb can name one: clog deploy prod box
        type: container
        enabled: ${BUILD_IMAGE:-true}        # optional: false, $VAR, or ${VAR:-default} (unset = on)
        with:                                # make-phase settings: clog CI stack get with.<key>
          containerfile: Containerfile       # bc-podman: rootless, FROM scratch is fine
          platforms: [linux/amd64, linux/arm64]
          go-main: cmd/server                # cross-compiled on the host, no emulation
    modes:                                   # per-mode BUILD settings: clog CI mode get <key>
      dev:  {base-url: "http://localhost:1313/", hugo-flags: "--buildDrafts", noindex: "true"}
      prod: {base-url: "https://example.com/"}       # hugo-flags unset = hugo's defaults per mode
    targets:                                 # deploy destinations: clog CI target list / target get
      bucket:
        kind: bucket                         # container-registry | bucket | github-release | gitlab-release
                                             # cloudflare-pages | cloudflare-workers | github-pages | gitlab-pages
        require: [AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY]   # secrets this destination needs
        # modes: [prod]                      # optional; default: the modes with a data block
        dev:  {bucket: "<s3-bucket>", prefix: "bin/dev"}
        prod: {bucket: "<s3-bucket>", prefix: "bin/{tag}"}    # tokens {tag} {version} {sha} {mode}
      registry:
        kind: container-registry             # pushes _clog_build/artifacts/<stack>.oci with podman
        stack: box                           # which stack built it (default: the first)
        modes: [prod]
        require: [DOCKER_PAT]                # used through a temp auth file, never argv
        prod: {image: "docker.io/<ns>/<name>:{tag}", also-tags: [latest], user: "<ns>"}
      site:                                  # a composable site: ordered Workers (web + the ones it uses)
        kind: cloudflare-workers             # each: a wrangler project; deployed with wrangler, in order
        require: [CLOUDFLARE_API_TOKEN, CLOUDFLARE_ACCOUNT_ID]
        prod:
          workers:
            - {dir: admin, secrets: [ADMIN_USERS], migrate: [ADMIN_DB],
               live: {url: "https://example.org/admin/health", json: ["adminDb=true"]}}
            - dir: web
              name: web                      # optional: --name (else the config's)
              routes: ["example.org/*"]      # optional: --route; preflighted (DNS, custom domains, owner)
              vars: ["CANONICAL_HOST=example.org", "SITE_VERSION={tag}", "FROM=${SENDER:-x@example.org}"]
              before: ./check.sh             # optional: the repo's own preflight
              seed: ./load.sh https://example.org  # optional: after migrations, before the upload
              live: [{url: "https://example.org/", header: "x-site-worker: web"}]
                                             # CLOG_TAKEOVER=1 to move routes from another Worker
    require:                                 # extra checks, merged with the target's require
      deploy: {optional: [HOOK_SLACK]}
    infisical:
      domain: "https://eu.infisical.com"     # exact instance URL (EU != app.infisical.com)
      project-id: "<uuid>"                   # Project Settings -> Project ID; same as .infisical.json workspaceId
      project-slug: "<slug>"
      path: "/<repo>"                        # folder with this repo's secrets
      audience: ""                           # optional; OIDC aud clog requests, default = domain
      env: {dev: dev, prod: prod}            # mode -> Infisical env slug
      identity:
        github: {dev-uuid: "<uuid>", prod-uuid: "<uuid>"}
        gitlab: {dev-uuid: "<uuid>", prod-uuid: "<uuid>"}
  identity uuid = Access Control -> Identities -> <name> -> Identity ID. NOT the name.
  also commit .infisical.json {"workspaceId": "<project-id>"} for laptop infisical CLI.

INFISICAL PROJECT LAYOUT
  envs     : dev, prod
  folders  : /shared (org-wide: HOOK_SLACK, DOCKER_PAT), /<repo> (repo secrets)
  import   : in EACH env, /<repo> -> Add secret import -> env=<same env>, path=/shared
             path is the FOLDER (/shared). NOT /shared/HOOK_SLACK (silently imports nothing).
  verify   : infisical export --projectId=<id> --env=dev --path=/<repo> --format=json
             must list the repo secrets AND the /shared ones.

MACHINE IDENTITIES (one per platform x {dev,prod}; name e.g. gh-<org>-dev, gl-<org>-prod)
  1 create at org level, add to the project.
  2 project role: custom, read-only, ONE env.
      ci-read-dev : secrets read + folders read + secret-imports read, environment=dev
      ci-read-prod: same, environment=prod
    NOT "viewer": viewer reads every env, so a branch push could read prod.
  3 Authentication -> Add -> OIDC Auth (the identity is useless until this exists):

    GitHub Actions
      OIDC Discovery URL : https://token.actions.githubusercontent.com
      Issuer             : https://token.actions.githubusercontent.com
      Audiences          : <ci.infisical.domain>          # clog requests the token with this audience
      Subject  dev-uuid  : repo:<owner>/<repo>:ref:refs/*        # refs/* not refs/heads/*: a tag
                                                                   # whose release is not prod is a dev build
      Subject  prod-uuid : repo:<owner>/<repo>:ref:refs/tags/v*
      Claims             : none - see GOTCHAS (job_workflow_ref)
    GitLab CI (gitlab.com)
      OIDC Discovery URL : https://gitlab.com
      Issuer             : https://gitlab.com
      Audiences          : <ci.infisical.domain>          # must equal id_tokens aud in .gitlab-ci.yml
      Subject  dev-uuid  : project_path:<group>/<project>:ref_type:*:ref:*
      Subject  prod-uuid : project_path:<group>/<project>:ref_type:tag:ref:v*
    Access Token TTL     : 900 (a job, not a day)

GOTCHAS
  - Audiences blank = audience check SKIPPED (signature, issuer, subject still checked).
    OK while reading claims; set it before real secrets, or any token minted for another
    service with a matching subject can be replayed to Infisical.
  - Subject/claims match exact OR bash glob, where * also matches "/":
    refs/heads/* covers feature/x; repo:<owner>/* would admit EVERY repo of the owner.
  - Subject format drifts: GitHub repos created after 2026-07-15 may present
    repo:<owner>@<owner-id>/<repo>@<repo-id>:... Read the real claims (below) before binding.
  - Reusable workflows: sub is the CALLER repo; the shared workflow shows up in job_workflow_ref.
    Do NOT bind a job_workflow_ref claim. It changes with every workflow path, repo and tag a
    caller pins (@workflows, @vX.Y.Z), so no one value holds across a fleet mid-migration, and
    a stale one 403s every job. sub already limits which repos and refs authenticate.
  - Scheduled prod runs present a BRANCH subject (refs/heads/<default>). A tags-only prod
    identity rejects them. Either do not schedule prod, or bind prod to a GitHub Environment:
    job "environment: prod" -> sub = repo:<owner>/<repo>:environment:prod.
  - Pull requests (esp. forks) never reach Infisical: clog CI run skips the fetch and runs the command without secrets.
  - GitHub needs "permissions: id-token: write" on the caller workflow AND the reusable job.
  - GitLab needs, per job:   id_tokens: {INFISICAL_ID_TOKEN: {aud: <ci.infisical.domain>}}
  - infisical CLI flag names differ by version (--jwt vs --oidc-jwt); clog CI run avoids the CLI in CI.
  - infisical run does not mask output. Never echo secrets; on GitHub clog emits ::add-mask::.

READ THE REAL OIDC CLAIMS (print claims, never the token)
  clog CI oidc   in a CI job: the claims this job presents + the Subjects to bind for this repo
                 on a laptop: reads every identity's bound Subject and checks it (exit 1 on a problem)
  A failed login already names the token's sub/aud/ref. By hand:
  GitHub step (job has id-token: write):
    curl -sH "Authorization: bearer $ACTIONS_ID_TOKEN_REQUEST_TOKEN" \
      "$ACTIONS_ID_TOKEN_REQUEST_URL&audience=https://eu.infisical.com" \
    | python3 -c 'import sys,json,base64;p=json.load(sys.stdin)["value"].split(".")[1];print(json.dumps({k:v for k,v in json.loads(base64.urlsafe_b64decode(p+"==")).items() if k in("iss","aud","sub","ref","job_workflow_ref")},indent=1))'
  GitLab job (with id_tokens above):
    python3 -c 'import os,json,base64;p=os.environ["INFISICAL_ID_TOKEN"].split(".")[1];c=json.loads(base64.urlsafe_b64decode(p+"=="));print({k:c.get(k) for k in("iss","aud","sub","ref","ref_type")})'

VERIFY FROM A LAPTOP (user login: infisical login --domain=<ci.infisical.domain>)
  names only : infisical export --projectId=<id> --env=<env> --path=/<repo> --format=json | jq -r '.[].key'
  oidc bound : curl -sH "Authorization: Bearer $(infisical user get token --plain)" \
                 <domain>/api/v1/auth/oidc-auth/identities/<identity-uuid> | jq .identityOidcAuth
               "does not have OIDC Auth attached" = step 3 not done.
  imports    : curl -sH "Authorization: Bearer $(infisical user get token --plain)" \
                 "<domain>/api/v2/secret-imports?projectId=<id>&environment=<env>&path=/<repo>" | jq '.secretImports[]|{importPath}'
  subjects   : clog CI oidc
  local run  : clog CI run --dry-run -- clog deploy     (then without --dry-run)`
