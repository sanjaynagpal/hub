# mavenrepo — Architecture

Status: **Draft for review**
Scope: `mavenrepo` (this repo's Go server) as deployed to `mvn-dev-repo.slab.com`
Audience: peer reviewers familiar with the codebase or willing to read `main.go`

For day-to-day setup/operation tasks rather than design rationale, see
[`operator-runbook.md`](operator-runbook.md).

## 1. Purpose

Host Maven artifacts that aren't available from public repositories (Maven
Central, etc.) — third-party downloads an operator has vetted, such as an
Erlang/OTP release published under a `groupId`/`artifactId` this org
controls. It is explicitly **not** a general-purpose artifact repository
manager: no proxying/caching of *public* upstream repos like Maven Central,
no UI, no RBAC, no support for arbitrary `mvn deploy` traffic at scale.
Where those are needed, the recommendation is Sonatype Nexus or a similar
tool (see [`maven-repo-runbook.md`](maven-repo-runbook.md)).

## 2. Goals / non-goals

**Goals**
- Serve artifacts to Maven/Gradle clients as a standard-shaped Maven
  repository (correct `maven-metadata.xml`, checksums, directory layout).
- Keep the write surface as small as possible — this repo's contents change
  rarely and are always operator-vetted, so the design optimizes for that,
  not for high-frequency CI-driven publishing.
- Single static binary, no runtime dependencies, minimal operational surface.
- Reproducible, fleet-manageable deployment (Ansible), not a hand-configured
  snowflake host.

**Non-goals**
- Accepting routine `mvn deploy` traffic from CI or developer machines (see
  §6, this was considered and rejected for this deployment).
- Running as a Hub Proxy or Hub Mirror (`-upstream`/`-mirror`) — this is a
  deployment choice, not a software limitation: `mavenrepo` gained a general
  Hub Proxy/Mirror capability (see the README's "Proxy mode"/"Mirror mode"
  sections and `proxy.go`) after this document was first written, but
  `mvn-dev-repo.slab.com` has no upstream Hub to replicate from — it *is*
  the source of truth — so it stays a plain standalone `-read-only` Hub.
- Multi-tenancy, RBAC, or a web UI.

## 3. System context

```mermaid
flowchart LR
    subgraph Consumers
        dev["Developer / CI build<br/>(mvn, gradle)"]
    end

    subgraph "mvn-dev-repo.slab.com"
        mavenrepo["mavenrepo (Go binary)<br/>systemd service, TLS on 443<br/>-read-only"]
        disk[("Repository filesystem<br/>/var/lib/mavenrepo/repo")]
        acmeclient["acmeclient<br/>cert-renew.timer, daily"]
        certs[("TLS cert files<br/>/etc/mavenrepo/tls/...")]
    end

    subgraph "Ansible control node"
        operator["Operator"]
        playbook["publish-artifact.yml"]
    end

    ca["Internal CA<br/>ACME (RFC 8555) endpoint"]
    notify["Notification hook<br/>(-notify-cmd, e.g. Slack)"]

    dev -- "HTTPS GET" --> mavenrepo
    mavenrepo -- "read" --> disk
    mavenrepo -- "reads, reloads on change" --> certs

    operator -- "downloads artifact, runs playbook" --> playbook
    playbook -- "SSH: copy files, run mavenrepo -regen" --> disk

    acmeclient -- "checks expiry; HTTP-01 challenge + issuance" --> ca
    acmeclient -- "writes cert" --> certs
    acmeclient -- "renewal_upcoming / _succeeded / _failed" --> notify
```

Two independent write paths into the filesystem were considered — HTTP `PUT`
(what `mvn deploy` uses) and direct placement by Ansible — and this
deployment uses only the second. §6 covers why.

## 4. Component architecture

### 4.1 `mavenrepo` (the Go binary)

Standard library only, no third-party dependencies. This deployment only
exercises `main.go` (standalone/hub mode) — the binary also has a sibling
`proxy.go` implementing Hub Proxy/Mirror mode (`-upstream`/`-mirror`), not
used on this host; see the non-goals note in §2. In standalone mode, one
`http.HandlerFunc` dispatches on method:

| Method | Handling |
|---|---|
| `GET`/`HEAD` | `http.FileServer(http.Dir(repoRoot))` — directory listing and file serving come from the stdlib for free |
| `PUT` | `handlePut` — writes the uploaded file, then triggers metadata regeneration (disabled entirely under `-read-only`, see §6) |
| `DELETE` | `handleDelete` — removes a file (also disabled under `-read-only`) |

Every filesystem-touching request path is resolved through `safePath`
(`filepath.Clean` + join against `repoRoot`, then verified to still be under
`repoRoot`) — the sole path-traversal guard. All writes serialize through a
single package-level `sync.Mutex`.

Relevant flags for this deployment:

| Flag | Value here | Purpose |
|---|---|---|
| `-addr` | `:443` | HTTPS listener |
| `-tls-cert` / `-tls-key` | under `/etc/mavenrepo/tls/` | Certificate and key, re-read when they change |
| `-http-addr` | `:80` | Redirect to HTTPS, plus ACME challenges in `acme` mode |
| `-hsts-max-age` | `4320h` | `Strict-Transport-Security` |
| `-root` | `/var/lib/mavenrepo/repo` | Repository filesystem root |
| `-read-only` | set | Reject `PUT`/`DELETE` with 405, regardless of credentials |
| `-regen <dir>` | invoked by Ansible, not the running service | One-shot metadata rebuild for a version directory; exits without starting a server |

`-user`/`-pass`/`-pass-file`/`-read-auth` exist for the general-purpose case
(a repo that *does* take `mvn deploy` traffic) but are unused here — under
`-read-only` there is no write path for them to guard, so this deployment
provisions no write credentials at all.

### 4.2 TLS termination

The server terminates TLS itself (`tls.go`); there is no reverse proxy.

- TLS 1.2 minimum with Go's default cipher suites, HTTP/2, HSTS.
- The certificate is re-read when its files change, so renewal needs no
  restart or reload. A failed reload keeps the previous certificate.
- A `PUT` body that stalls for 60 seconds is aborted (not reachable on this
  host, which rejects writes). There is no timeout for stalled downloads.
- The port 80 listener only redirects and serves ACME challenges; it never
  touches the repository.
- The service runs as non-root with `CAP_NET_BIND_SERVICE` for ports 80/443.
- Trade-off: the process exposed to the network is also the one with access to
  the repository files.

### 4.3 Metadata regeneration (shared core logic)

The server treats itself as authoritative for `maven-metadata.xml`; a
client-uploaded copy is discarded in favor of one rebuilt from what's
actually on disk. This is the one piece of genuinely non-obvious behavior in
the codebase and it matters here specifically because **this deployment's
only writer bypasses the code path that normally triggers it**:

```mermaid
sequenceDiagram
    participant Normal as mvn deploy - not used here
    participant This as This deployment
    participant FS as Filesystem
    participant Regen as regenerateForVersionDir

    Normal->>FS: PUT artifact file
    Normal->>Regen: called automatically by handlePut

    This->>FS: Ansible copies file directly
    Note over This,FS: handlePut is never invoked -<br/>nothing triggers regeneration
    This->>Regen: mavenrepo -regen VERSION_DIR - explicit, separate step
    Regen->>FS: rebuild maven-metadata.xml + .md5/.sha1
```

`regenerateForVersionDir(verDir)` (refactored out of the `PUT`-triggered
`regenerateForArtifact` so both paths share one implementation) rebuilds:
- version-level `<snapshot>`/`<snapshotVersions>` metadata, only if `verDir`
  ends in `-SNAPSHOT` (not expected to be used on this deployment — see §7);
- artifact-level `<versions>`/`<latest>`/`<release>`, always, one directory up.

Because `-read-only` removes the HTTP write path entirely, `-regen` (run only
by the Ansible playbook) is the *only* writer to the filesystem — there is no
concurrent-write scenario for the mutex to protect against on this
deployment, which sidesteps a class of races that a routinely-`mvn deploy`d
host would need to think about more carefully.

### 4.4 Ansible (deployment + publish tooling)

`deploy/ansible/`:

| File | Role |
|---|---|
| `playbook.yml` | Cross-compiles `linux/amd64` locally, installs the binary + systemd unit under a dedicated non-root `mavenrepo` system user, provisions TLS (`self_signed`, `acme` or `external`, see §4.5/§7) |
| `publish-artifact.yml` | The operator's actual artifact-publishing workflow (§5) |
| `templates/*.j2` | systemd units (`mavenrepo`, `cert-renew`) + LB config, parameterized per-host |
| `group_vars/mavenrepo_servers/vars.yml` | Non-secret host config, including `mavenrepo_read_only: true` and the `acme_*` renewal/notification settings |
| `group_vars/mavenrepo_servers/vault.yml.example` | Template for vaulted secrets — unused for this host in its current (read-only, self-signed) configuration |

### 4.5 `cmd/acmeclient` (TLS provisioning)

Independent single-file Go binary (`cmd/acmeclient/main.go`), same
stdlib-only discipline as `mavenrepo` itself, but a separate build/binary.
Only used when `mavenrepo_tls_mode: acme`; in `external` mode another process
issues, monitors and renews the certificate, and the playbook only checks that
the server can read it. Run daily via `cert-renew.timer` (systemd) as the `mavenrepo` user, it owns the
certificate files the server reads (§4.2).

| Behavior | Detail |
|---|---|
| Issuance protocol | ACME (RFC 8555) via the HTTP-01 challenge, against `mavenrepo_tls_mode: acme`'s `acme_directory_url` — see [`acme-protocol.md`](acme-protocol.md) for the protocol itself |
| Renewal trigger | Reads the *installed* certificate's actual `NotAfter` on every run and renews only within `-renew-before-days` (default 14) — not an assumed lifetime, so the same logic holds whether the CA issues day- or month-scale certificates |
| Notifications | Optional `-notify-cmd` shell hook (e.g. a Slack webhook — see `deploy/nginx/notify-cert-renewal.sh.example`) fires once as a heads-up at `-notify-before-days` (default 21, deduplicated per certificate serial number), then again on each actual renewal's success or failure |
| Escape hatch | `-force` (`acme_force_renew: true`) skips the expiry check and renews unconditionally on every run — the tool's original behavior, for operators who'd rather lean on the CA's own rate limiting than have this tool decide when to renew |

Under the default (non-`-force`) mode, most daily timer runs are a local
file read and a date comparison — no CA contact at all — which is what
makes it safe to run daily regardless of the CA's actual certificate
lifetime.

## 5. Publish workflow (the only write path)

```mermaid
sequenceDiagram
    actor Operator
    participant CN as Ansible control node
    participant Host as mvn-dev-repo.slab.com
    participant FS as Repository filesystem

    Operator->>CN: download artifact (e.g. erlang-otp 26.2.5.11)
    Operator->>CN: ansible-playbook publish-artifact.yml -e ...
    CN->>CN: stat local files (sha1 + md5 checksums)
    CN->>Host: copy artifact file(s) into version directory
    CN->>Host: write .sha1 / .md5 sidecars
    CN->>Host: run mavenrepo -regen GROUP/ARTIFACT/VERSION - as mavenrepo user
    Host->>FS: rebuild artifact-level maven-metadata.xml + checksums
    Note over Operator,FS: No HTTP request involved, no credentials needed
```

`org.erlang.otp` splits into groupId `org.erlang`, artifactId `otp` (Maven
coordinates always need both segments — flagged for reviewer confirmation
this matches the intended namespacing).

## 6. Key decision: read-only + operator-publish, not `mvn deploy`

**Decision**: this deployment runs `-read-only`; there is no credentialed
`PUT` path.

**Alternative considered**: HTTP Basic auth on `PUT` (`-user`/`-pass-file`),
the general-purpose path the server already supports, used the normal way —
developers/CI run `mvn deploy` with credentials configured in
`settings.xml`.

**Why rejected for this deployment**: credential lifecycle management
(distribution to every developer and CI job that needs to publish, rotation,
revocation when someone leaves or a credential leaks) is ongoing operational
overhead. Given this repo's actual write pattern — an operator manually
vetting and publishing an occasional third-party artifact — that overhead
isn't justified by the write volume. Removing the credentialed write path
entirely removes an entire class of risk (leaked/stale credentials, an
open write endpoint reachable from anywhere `mvn deploy` could run) rather
than just managing it.

**Trade-off accepted**: publishing an artifact now requires SSH/Ansible
access to the control node instead of just Maven credentials, and only
happens through a human-initiated playbook run — appropriate given the
expected frequency, but worth revisiting if publish volume grows enough that
this becomes a bottleneck.

**Enforcement is single-layer**: `-read-only` is the only thing that blocks
writes. The earlier nginx front added an independent `limit_except GET HEAD`;
that went away when the server took over TLS. With the flag dropped from the
unit file, writes would be open, since no write credentials are provisioned.

## 7. Known gaps / open items

- **Security hardening**: HTTP server timeouts, an app-layer upload size cap,
  sanitized error responses (no server-side path leakage), built-in
  request/access logging (`-access-log`, on by default), and
  not advertising the server software were reviewed and closed — see the README's "Security
  hardening" section for the full list of what's implemented vs. still
  open (no auth rate limiting, no `nosniff` header). Path traversal was
  reviewed and confirmed guarded at both the read (`http.Dir`) and write
  (`safePath`) paths.
- **TLS**: currently self-signed (`mavenrepo_tls_mode: self_signed`,
  `deploy/nginx/gen-self-signed-cert.sh`), which is untrusted by any client
  by design. Migrating to the internal CA (`mavenrepo_tls_mode: acme`) now
  just needs `acme_directory_url` pointed at the CA's real ACME endpoint (and
  `acme_eab_kid`/vaulted `acme_eab_hmac_key` if it requires external account
  binding) — see §4.5 for what `cmd/acmeclient` (the client that handles
  this) actually does, and [`acme-protocol.md`](acme-protocol.md) for the
  protocol itself. No code or contract-confirmation work is needed first,
  unlike the original design's bespoke REST API assumption — ACME is a fixed
  protocol, so this works against any conformant CA (step-ca, Vault PKI's
  ACME support, etc.) unmodified. Still open: confirming the internal CA
  actually speaks ACME and has an EAB requirement, if any. If the CA's
  certificates arrive through another process instead, use
  `mavenrepo_tls_mode: external`.
- **Writes on a writeable host**: the server holds its write lock while a `PUT`
  body streams in, and writes straight to the final path, so a slow upload
  delays other writes and readers can see a partial file. Not reachable here
  under `-read-only`.
- **Snapshot support is present but unused here**: the metadata regeneration
  logic handles `-SNAPSHOT` versions (timestamped and literal), but this
  deployment's use case (vetted, versioned third-party releases) doesn't
  exercise that path. Worth confirming with reviewers whether snapshot
  support is expected on this host at all, or whether it's dead weight for
  this particular deployment.
- **No automated test coverage for the Ansible layer**: `go test ./...`
  covers `main.go`/`main_test.go` (auth, read-only rejection, metadata
  regeneration incl. the direct-placement `-regen` path, checksum
  consistency, path-traversal safety, version comparison, and the
  `/-/hub/events`/`/-/hub/manifest` endpoints Hub Proxy/Mirror mode
  depends on), `proxy.go`/`proxy_test.go` (fetch-through caching,
  singleflight collapsing, event-driven invalidation, and mirror-mode
  full sync/reconciliation — none of it exercised by this deployment, see
  §2), and `cmd/acmeclient` (JWS/JWK correctness, an end-to-end issuance
  against a mock ACME server with real signature verification, and the
  expiry/notify/`-force` renewal logic from §4.5). The playbooks themselves
  have been
  syntax/template-validated but not run against a live host as part of any
  CI.
- **Single-host by default**, but an opt-in two-backend HA topology now
  exists: an nginx `stream{}` TCP-passthrough load balancer in front of two
  independent backends, each running the same single-host stack (own TLS
  termination, own local disk). See "Optional: two-backend HA with a load
  balancer" in `deploy/ansible/README.md`. It relies on Ansible's own
  per-host task execution to fan writes out to both backends (not a
  distributed-consensus mechanism) — adequate for this repo's infrequent,
  human-supervised publish pattern, not a general solution for
  high-frequency writes. Not enabled for `mvn-dev-repo.slab.com` today; would
  need the DNS/hostname changes described there to adopt.

## 8. File map

| Path | What |
|---|---|
| `tls.go`, `tls_test.go` | HTTPS listener, certificate reload, HTTP redirect and ACME challenges |
| `main.go`, `main_test.go` | The server (standalone/hub mode — what this deployment runs) |
| `proxy.go`, `proxy_test.go` | Hub Proxy/Mirror mode (`-upstream`/`-mirror`) — not used by this deployment, see §2 |
| `cmd/acmeclient/` | Minimal stdlib-only ACME (RFC 8555) client that provisions the server's TLS cert from the internal CA |
| `README.md` | User-facing usage, flags, build/run instructions |
| `docs/maven-repo-runbook.md` | Broader comparison vs. Jetty/Nexus — background for scope decisions |
| `docs/architecture.md` | This document |
| `docs/operator-runbook.md` | Task-oriented setup/ops guide for this deployment |
| `docs/acme-protocol.md` | Protocol-level reference for ACME (RFC 8555) itself |
| `Dockerfile` | Containerized build (alternative to the systemd deployment described here) |
| `deploy/nginx/` | Optional nginx reverse-proxy setup, plus certificate scripts and timer |
| `deploy/ansible/` | Fleet deployment + artifact-publish automation |
