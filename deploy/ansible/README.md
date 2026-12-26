# Ansible: mavenrepo fleet deployment

Deploys `mavenrepo` (a systemd service that terminates TLS itself on ports 443
and 80) to every host in the `mavenrepo_servers` group — currently just
`mvn-dev-repo.slab.com`. For a hand-installed box behind nginx instead, see
`deploy/nginx/README.md`.

## Layout

| Path | Purpose |
|---|---|
| `inventory.ini` | Hosts in the `mavenrepo_servers` group |
| `playbook.yml` | The whole deploy: build, install, configure, start |
| `group_vars/mavenrepo_servers/vars.yml` | Non-secret defaults (domain, ports, paths, TLS mode) |
| `group_vars/mavenrepo_servers/vault.yml.example` | Template for the vaulted secrets file (copy → fill in → `ansible-vault encrypt`) |
| `templates/*.j2` | systemd units and LB config, rendered per-host |
| `files/` | Build output lands here (`mavenrepo-linux-amd64`) — gitignored, not checked in |
| `publish-artifact.yml` | Publishes one artifact version by placing files directly + running `mavenrepo -regen` — the operator's actual "add an artifact" workflow |
| `group_vars/mavenrepo_lb/vars.yml` | Non-secret LB config (`mavenrepo_lb_port`, `mavenrepo_lb_backend_port`) — only read for hosts in the optional `mavenrepo_lb` group |
| `templates/mavenrepo-lb-stream.conf.j2` | nginx `stream{}` TCP-passthrough load balancer config — only deployed to `mavenrepo_lb` hosts |

## What changed in the repo to make this possible

1. **`-pass-file` flag added to `main.go`.** The server only took the write
   password as a bare `-pass` flag before, which would've sat in plaintext in
   the systemd unit and been visible to any local user via `ps`/`/proc`.
   `-pass-file` points at a mode-0600 file owned by the service user instead; the playbook
   writes the vaulted password there rather than putting it on the command
   line. `-pass` still works for quick manual runs.
2. **`cmd/acmeclient` (a minimal stdlib-only RFC 8555 ACME client) replaced
   the earlier `deploy/nginx/renew-cert.sh`.** That script assumed a bespoke
   REST contract for the internal CA (endpoint, auth, request/response
   shape) that was never confirmed — full of `TODO`s as a result. ACME is a
   fixed protocol instead of a per-CA contract to reverse-engineer, so
   `acmeclient` works against any conformant CA (step-ca, Vault PKI's ACME
   support, etc.) with no such confirmation needed. It reads
   `DOMAIN`/`ACME_DIRECTORY_URL`/etc. from the environment, so the same
   binary is copied to every host unmodified — per-host values come from the
   templated systemd unit's `Environment=` lines, same pattern as before.
3. **A systemd unit for `mavenrepo` itself didn't exist yet** (only the nginx
   cert-renewal timer did) — added as `templates/mavenrepo.service.j2`, run
   under a dedicated non-root `mavenrepo` system user with `ProtectSystem=strict`.
4. **Hub terminates TLS itself** (`-tls-cert`/`-tls-key`, `tls.go`), replacing
   the nginx vhost this playbook used to install.
5. **`-read-only` flag added to `main.go`.** This repo holds artifacts an
   operator vets and publishes manually (e.g. a downloaded `erlang-otp`
   release, not something on Maven Central), and `mvn deploy` credential
   management (rotation, distributing them to every dev/CI job, revocation)
   isn't worth the overhead at this write volume. So PUT/DELETE are rejected
   outright (405) regardless of credentials. Set `mavenrepo_read_only: false`
   in `vars.yml` if `mvn deploy` credential management ever stops being the
   harder problem for a given host.
6. **`-regen <version-dir>` flag added to `main.go`.** The server's core
   behavior is regenerating `maven-metadata.xml` after every `PUT` — that
   never happens for files placed directly on disk, so `<latest>`/`<release>`/
   `<versions>` would silently go stale. `-regen` runs that same regeneration
   logic as a one-shot CLI command and exits; `publish-artifact.yml` calls it
   after copying files into place. Because `-read-only` hosts have no HTTP
   write path at all, `-regen` (run via this playbook) is the *only* writer —
   no race with the server's internal mutex is possible.

## Variables

Set in `group_vars/mavenrepo_servers/vars.yml` (non-secret, committed):

- `mavenrepo_domain` — `mvn-dev-repo.slab.com`
- `mavenrepo_tls_mode` — `self_signed` (default, for now), `acme` or
  `external` (see "Certificates from another process"). Use `acme` once
  `acme_directory_url` points at the real internal CA — no code changes needed,
  since ACME is a fixed protocol rather than a contract this repo has to guess
  at.
- `mavenrepo_external_cert_file` / `mavenrepo_external_key_file` — `external`
  mode only.
- `mavenrepo_https_port`, `mavenrepo_http_port`, `mavenrepo_hsts_max_age`,
  `mavenrepo_tls_dir`, `mavenrepo_cert_dir`, `mavenrepo_acme_webroot`
- `mavenrepo_disable_nginx` — `true` by default; stops and disables nginx so
  Hub can take ports 80/443 (see "Moving off nginx")
- `mavenrepo_install_dir`, `mavenrepo_data_dir`,
  `mavenrepo_system_user`/`_group`, `mavenrepo_read_auth`, `mavenrepo_log_retention_days`, `mavenrepo_log_max_size`, `mavenrepo_dashboard`, `mavenrepo_live_addresses`, `mavenrepo_catalog`,
  `mavenrepo_self_signed_days`, `acme_directory_url`, `acme_eab_kid`
- `acme_renew_before_days` / `acme_notify_before_days` — how close to the
  certificate's *actual* expiry (not an assumed lifetime — acmeclient checks
  the installed cert directly) to renew, and how far ahead of that to send a
  one-time heads-up via `acme_notify_cmd`. Defaults `14`/`21`.
- `acme_notify_cmd` — shell command run on renewal_upcoming/renewal_succeeded/renewal_failed
  (empty by default — no notifications sent). See the comment in `vars.yml`
  for the environment variables it receives.
- `acme_force_renew` — `false` by default. Set `true` to skip the expiry
  check entirely and renew on every timer run instead, the tool's original
  behavior — for operators who'd rather lean on the CA's own rate limits (or
  lack thereof) than have `acmeclient` decide when to renew.
- `mavenrepo_read_only` — `true` by default (matches this repo's actual usage:
  operator-published artifacts only, no `mvn deploy`). Set `false` for a host
  that should accept normal authenticated `mvn deploy` uploads over HTTP.

Secrets (vaulted, **not** committed):

- `mavenrepo_deploy_user` / `mavenrepo_deploy_password` — Basic auth for
  writes. **Only needed if `mavenrepo_read_only: false`** — a fully
  read-only host never provisions write credentials, since there's no HTTP
  write path for them to guard.
- `acme_eab_hmac_key` — only read when `mavenrepo_tls_mode: acme` and
  `acme_eab_kid` (vars.yml) is set, i.e. only if the internal CA requires
  external account binding.

## First run

With the defaults as committed (`mavenrepo_read_only: true`,
`mavenrepo_tls_mode: self_signed`), no vault is needed at all yet:

```bash
cd deploy/ansible
ansible-playbook playbook.yml
```

Once you flip either default (accepting `mvn deploy` uploads, or switching to
the internal CA), set up the vault first:

```bash
cp group_vars/mavenrepo_servers/vault.yml.example group_vars/mavenrepo_servers/vault.yml
$EDITOR group_vars/mavenrepo_servers/vault.yml   # fill in real values
ansible-vault encrypt group_vars/mavenrepo_servers/vault.yml

ansible-playbook playbook.yml --ask-vault-pass
```

Requirements: **Go already installed on the control machine yourself** — the
playbook doesn't provision it, only checks for it and fails with a clear
message (not a bare `command not found`) if it's missing before attempting
the build. The first play cross-compiles `linux/amd64` locally, so no Go
toolchain is needed on the target hosts. Also needed: SSH + sudo access to
`mvn-dev-repo.slab.com`, and DNS for that name already pointed at the host
(outside this playbook's scope).

## Publishing an artifact

For a read-only host, this is the only way artifacts get added — there's no
`mvn deploy` path. Download the artifact yourself, then:

```bash
ansible-playbook publish-artifact.yml \
  -e mvn_group_id=org.erlang \
  -e mvn_artifact_id=otp \
  -e mvn_version=26.2.5.11 \
  -e '{"source_files": [
        {"src": "/home/operator/downloads/otp-26.2.5.11.tar.gz", "dest": "otp-26.2.5.11.tar.gz"},
        {"src": "/home/operator/downloads/otp-26.2.5.11.pom",    "dest": "otp-26.2.5.11.pom"}
      ]}'
```

This lands the files at `{{ mavenrepo_data_dir }}/org/erlang/otp/26.2.5.11/`,
writes matching `.sha1`/`.md5` sidecars (what `mvn deploy` would've produced
automatically), then runs `mavenrepo -regen org/erlang/otp/26.2.5.11` on the
host to rebuild `org/erlang/otp/maven-metadata.xml` — so `<latest>`,
`<release>`, and `<versions>` immediately reflect the new version. Maven
coordinates always split into a groupId *and* an artifactId; `org.erlang.otp`
as one string was read here as groupId `org.erlang`, artifactId `otp` — adjust
if your namespacing convention means something else.

A minimal `.pom` (with matching `groupId`/`artifactId`/`version` and
`<packaging>` set to the file's type, e.g. `tar.gz`) isn't strictly required
for the file to be servable, but most build tools expect one to resolve the
coordinate as a dependency — worth including if consumers will pull this via
`<dependency>` rather than a hardcoded URL.

## Optional: two-backend HA with a load balancer

By default this deploys one host. To run two independent backends behind a
TCP-passthrough load balancer instead:

1. **Repoint DNS.** `mavenrepo_domain` (the client-facing name, e.g.
   `mvn-dev-repo.slab.com`) needs to resolve to the *load balancer's* IP, not
   a backend's. Backends keep serving TLS for that same domain name (their
   cert's CN/SAN doesn't change) — they just aren't the thing DNS points at
   anymore.
2. **Give the two backends their own inventory host names**, distinct from
   `mavenrepo_domain` (e.g. `mvn-dev-repo-a.slab.com`,
   `mvn-dev-repo-b.slab.com` — these are only used for SSH/inventory, not
   shown to clients), and list both under `[mavenrepo_servers]` in
   `inventory.ini`. `mavenrepo_domain` in `vars.yml` stays as the single
   public name — both backends generate/request a cert for that same name.
3. **Add a third host** under `[mavenrepo_lb]` in `inventory.ini`
   (commented-out example already there).
4. `ansible-playbook playbook.yml` — the LB play matches zero hosts and does
   nothing unless `[mavenrepo_lb]` is populated, so this whole section is
   opt-in and doesn't affect the existing single-host deployment.

**How it works**: the LB's nginx uses the `stream{}` module (not `http{}`) to
proxy raw TCP — it does **not** terminate TLS or inspect the request. Each
backend's `mavenrepo` does that itself, as in the single-host case. The LB
just picks a backend from `upstream mavenrepo_backends` (round-robin, passive
health checks only — open-source nginx has no active health checking) and
forwards the encrypted bytes through untouched.

**Publishing now fans out automatically.** `publish-artifact.yml` targets
`hosts: mavenrepo_servers` — with two hosts in that group, Ansible already
runs the copy/checksum/`-regen` steps against both, in parallel, per task,
and reports success/failure per host. A partial failure (one backend
succeeds, the other doesn't) is visible directly in the playbook's output;
since every step is idempotent, re-running `publish-artifact.yml` safely
reconciles a backend that failed without re-doing anything unnecessary on
the one that already succeeded. There's no two-phase-commit — this is
adequate for infrequent, human-supervised publishes, not a guarantee you'd
want for high-frequency automated writes.

**What this doesn't do**: firewall the backends' `:443` off from direct
public access (so traffic could bypass the LB entirely) — add that
separately if it matters for your network (varies by distro's
firewall manager, deliberately left out of this playbook).

## Notes

- Re-running the playbook is safe: binary and unit changes restart
  `mavenrepo`; cert generation uses `creates:` so an existing cert is left
  alone (self-signed certs aren't re-issued on every run, and the CA-issued one
  is only re-fetched by `cert-renew.timer`).
- Switching `mavenrepo_tls_mode` from `self_signed` to `acme` later will not by
  itself replace the self-signed cert on disk — delete
  `{{ mavenrepo_cert_dir }}/fullchain.pem` on the host first.

## Certificates from another process

Set `mavenrepo_tls_mode: external` when something else obtains, monitors and
renews the certificate. Set `mavenrepo_external_cert_file` and
`mavenrepo_external_key_file` if it writes anywhere other than
`{{ mavenrepo_cert_dir }}/`.

That process must:

- write a PEM chain (leaf first) and an unencrypted PEM key;
- keep both readable by the `mavenrepo` user after every renewal (for example
  owner `root`, group `mavenrepo`, key mode `0640`), along with the directories
  above them, outside `/home`, `/root` and `/run/user`;
- replace each file by renaming a new one into place;
- have both files in place before the playbook runs. On a new host, the first
  run creates the `mavenrepo` user and then fails at the certificate check;
  deliver the files and run it again.

`mavenrepo` re-reads changed files without a restart. It doesn't check expiry,
so monitoring stays with that process. With two backends, deliver to both.

In this mode the playbook never changes the files, and it disables a
`cert-renew.timer` left from `acme` mode.

## Moving off nginx

On a host deployed by the earlier nginx-fronted playbook, one run does the
cutover: it copies the certificate, key and ACME account from
`/etc/nginx/certs/` (once), stops and disables nginx, removes the old vhost and
restarts `mavenrepo` on ports 80/443. Expect a short outage between stopping
nginx and the restart. nginx and `/etc/nginx/certs/` are left installed; to
roll back, run `systemctl stop mavenrepo` on the host (it holds ports 80/443),
then check out the previous revision and re-run its playbook.
