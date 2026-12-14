# HTTPS deployment

Caddy is the only service exposed to the host network. It terminates TLS and
proxies requests to the `app-blue` and `app-green` release slots on port 8080.
The application port must not be published on the host.

## Required environment

Set the HTTPS origin as the GitHub production environment variable
`PUBLIC_URL`:

```text
PUBLIC_URL=https://foodbox.o-r.kr
```

This Compose layout publishes Caddy on the standard HTTPS port, so omit an
explicit port from `PUBLIC_URL`.

The deploy workflow passes `PUBLIC_URL` to `scripts/deploy.sh`. The script
validates that it is an HTTPS origin without a path, extracts its hostname, and
atomically writes the immutable image digest and `DOMAIN` to the server-side
`.deploy.env` file. Compose reads `.deploy.env` with `--env-file` and passes
`DOMAIN` to Caddy. Do not add `DOMAIN` to the application secrets file `.env` or
edit `.deploy.env` manually.

The hostname extracted from `PUBLIC_URL` must have a DNS `A` record pointing to
the Oracle VM public IPv4 address. Add an `AAAA` record only when IPv6 is
configured and reachable on the VM.

Before starting Caddy, allow stateful inbound TCP traffic on ports 80 and 443
in both the Oracle Cloud NSG/security list and the host firewall. UDP 443 is
optional for HTTP/3. Outbound DNS and HTTPS access are required for certificate
issuance and renewal.

When the hostname resolves to the VM and ports 80 and 443 are reachable, Caddy
automatically obtains and renews the certificate and redirects HTTP to HTTPS.

## Persistent data

The Compose deployment must retain these mounts:

- `./db:/data` for the Foodbox file database
- `caddy_data:/data` for certificates, private keys, and other Caddy state
- `caddy_config:/config` for Caddy runtime configuration
- `./deploy:/etc/caddy:ro` for this configuration

The deployment also retains the generated `.deploy.env` file for Compose and
rollback state. Application secrets remain separately in `.env`; neither file
belongs in source control.

Do not run `docker compose down -v` in production because it removes the Caddy
volumes. Back up `./db` before deployment. Snapshots preserve legacy records
with `"menus": null`, which the Go store reads as a nil slice; non-array or
non-string menu values remain invalid.

The database is file-based and the writer owns scheduled crawl and Slack jobs,
so exactly one process may write it. Each app process takes an exclusive
`flock` on `db/.writer.lock` before writing. The holder is the writer; any other
process sharing the bind mount is a read-only standby that serves `GET`
requests and static files, runs no crawl, scheduler, or Slack work, answers
state-changing requests with `503 WRITER_STANDBY`, and reports ready on
`/healthz` only while another process holds the lock. If the lock file cannot
be opened or locked for any other reason, such as permissions or a missing
directory, the instance can never be promoted, so `/healthz` answers
`503 NOT_READY` until the cause is fixed. A standby retries the lock every second and, once it acquires the
lock, starts exactly like a fresh writer, including the startup refresh and the
09:00 scheduling rules. The kernel releases the lock when the writer exits for
any reason. Snapshot, validation, and restore helpers ignore the lock file and
never replace it; do not delete it while an app container is running.

## Automated release and rollback

Every push to `main` starts the deploy workflow. Its release verification must
pass before it builds and publishes an immutable image. The server job then
enters the GitHub `production` Environment; configure a required reviewer there
to require explicit deployment approval. PR approval is separate and is
enforced only by the repository's branch ruleset.

The VM job runs detached from SSH. Re-running the same workflow attempt
reattaches to the durable job instead of starting the operation again. A
completed failed attempt reports its recorded result again rather than
rerunning; after resolving an external preflight issue, rerun the workflow to
create a new attempt-scoped job and stage ID. Do not start a second operation
while a job reports `RUNNING` or after `EXIT:21`.

Every deployment pulls the immutable application and Caddy images before it
changes anything and snapshots the database before touching the running
release. When the active release already uses the two slots, one slot is
running, and `db/.writer.lock` exists, the deployment overlaps the releases:

1. Start the new release in the idle slot. It cannot get the lock, so it comes
   up as a healthy read-only standby beside the current writer.
2. Reconcile Caddy with `up --no-deps --wait caddy`, which recreates it only
   when its Compose definition changed, and `caddy reload`, then wait a few
   seconds for active health checks.
3. Queue the final database snapshot behind the lock and stop only the old
   slot. The snapshot opens the existing `db/.writer.lock` read-only and waits
   up to 60 seconds in `flock`; it never creates the file, because a root-owned
   lock file would lock out the app UID. A missing lock file aborts before the
   old slot is stopped. The queued snapshot takes the lock as soon as the old
   writer exits, so the snapshot is consistent and no writer runs while it is
   taken. The standby acquires the lock about a second after the snapshot
   releases it.
4. Wait for the new slot to log `database writer lock acquired`, then run the
   runtime, API, UI, database, and single-writer checks.

Caddy keeps serving throughout. `lb_policy first` with `lb_try_duration 30s`
and a 250 ms retry interval sends requests to the first slot that accepts a
connection, so a stopped or missing slot is skipped and requests are held and
retried instead of failing. Public `GET` traffic is answered by the standby
while the lock changes hands. Because `lb_policy first` prefers `app-blue`
whenever it is healthy, `GET` requests can also reach a standby `app-blue`
while both slots run; a standby serves the same stored menus and only rejects
writes, which the public edge blocks anyway.

Caddy's active health checks fail for the stopped slot after every cutover.
Those checks log at Info level, so the Caddyfile keeps only warnings and errors
from `http.handlers.reverse_proxy.health_checker.active`; failed proxied
requests are still logged. Both the app and Caddy containers rotate their
`json-file` logs at 10 MB with three files.

No writer changes hands between 08:55 and 09:05 Asia/Seoul. A writer stopped
during the 09:00 Slack send loses that message, and a writer started at or
after 09:00 schedules its first notification for the next day. A deployment or
manual rollback that reaches the handover inside that window logs the wait and
pauses until 09:05 before stopping the old writer; in overlap mode the standby
keeps running meanwhile. The workflows poll for 30 minutes, so the wait never
fails them. Automatic recovery after a failed cutover does not wait.

Compose orphan removal is never used, so a slot that the active Compose file
defines is never removed implicitly. After a successful operation, containers
of services that the new Compose file no longer defines, such as the single
`app` service, the slots after a rollback to that layout, or legacy services,
are removed by name through the saved previous Compose file, and only after
every one of them is proven stopped. If one is still running, the operation
leaves it in place and exits `11` for inspection.

A failure before the old slot is stopped removes the new slot, restores the
release files and Caddy configuration, and leaves the original writer serving
(exit `10`). A failure after the old slot is stopped follows the recovery rules
below. Manual rollback and automatic recovery use the same slot swap.

Other cutovers stop the writer first. The first Go deployment stops the whole
legacy stack. A Go release without the slot layout or without the lock file
stops only its app service and keeps Caddy running. The final stopped-state
snapshot is then taken before the new writer starts. Moving from the old single
`app` layout to the slots is therefore not seamless: the old Caddyfile does not
retry, so expect about two seconds of `502`/`503` responses until the new
Caddyfile is loaded.

If no previous successful Go release exists, failure stops the target,
restores that exact final database snapshot
and the original configuration-existence state, and remains stopped. If a
previous Go release exists, failure restores its exact immutable configuration
and verifies runtime, API, UI, database, and single-writer health. Rows safely
added after the snapshot are retained; the complete snapshot is restored only
when database integrity cannot be preserved.

The API check compares `/api/menu` with the database. It accepts menu objects
both with and without `lunchPlan`, so releases before and after that field
can deploy or roll back to each other. A non-null `lunchPlan` must be a
non-empty string on a valid menu, and a response must not mix both shapes.

The manual rollback workflow swaps the active release with the stored previous
immutable Go release. It refuses to run while unresolved deployment or rollback
transaction state exists under `.deploy-state`; inspect and resolve that state
rather than deleting it to bypass the guard.

### Retention

After a deployment or rollback finishes with exit `0`, the durable job removes
old operational state while holding the deployment lock. A retention problem is
reported in the job log and never changes the operation result. The limits are
constants in `scripts/job.sh`:

- `backups/db-*`: newest 5; `rejected-db-*` quarantine copies are kept
- `.deploy-state/preflight-backups/db-*`: newest 5
- `.deploy-state/releases/`: only the release named by `previous-release`
- `.deploy-state/jobs/`: newest 10 finished jobs and the current job
- Images: only images named for the Foodbox GHCR repository or Caddy are
  considered. The current and previous release images and Caddy pins, and the
  image of every existing container, are kept; anything else in that set is
  removed explicitly by image ID.
- Volumes: only dangling anonymous volumes (64-hex names). Named volumes,
  including `caddy_data` and `caddy_config`, are never removed.

Images pulled by digest have no tag and appear as `<none>:<none>`, so never run
`docker image prune` or delete dangling images on the VM; that removes the
rollback image. Retention does not touch `.env`, `.deploy.env`, `db/`, or
`failed-transactions/`.

The detached operation reports these final results:

| Exit | Meaning |
| --- | --- |
| `0` | Deployment or rollback completed and passed its verification checks. |
| `2` | The invocation, durable-job request, or staged bundle is invalid. |
| `10` | The operation did not complete, but the Go release active at its start was restored and verified. |
| `11` | Automatic safety or recovery could not be completed or proved; inspect the VM before another operation. |
| `12` | No previous successful Go release existed; DB/config were restored exactly and the stack remains stopped. |
| `20` | Preflight or safety checks rejected the operation before changing the active release. |
| `21` | The detached job lost its definitive result; inspect the VM and durable job state before continuing. |

## Routing and security

- `/healthz` remains public and is also used by Caddy for active upstream health
  checks. It must be fast and must not call Slack, Clova, or the menu vendor.
  Its `data.version` is the release commit SHA, so during an overlapping
  cutover each response shows which slot's release served it.
- `/api/crawl`, `/api/upload`, `/api/menu/manual`, `/api/slack/notify`,
  `/api/events/save`, and `/api/events/delete` (all of `/api/events/*`) are
  intentionally returned as 404 at the public edge; `GET /api/events` stays
  public. Run equivalent administrative operations from the
  server or add application-level authentication before exposing them.
- Request bodies are limited to the configured 10 MB upload limit.
- Vite assets under `/assets/` are cached for one year because their names are
  content-hashed. The root page and `index.html` are always revalidated.
- Access logs are emitted as JSON to stdout. Compose rotates the Caddy and app
  container logs, so they cannot fill the server disk.
- HSTS is enabled for this hostname only. Do not add `includeSubDomains` unless
  every subdomain is permanently available over HTTPS.

## Validate

Validate the Caddyfile without starting the production stack:

```bash
docker run --rm \
  -e DOMAIN=foodbox.o-r.kr \
  -v "$PWD/deploy:/etc/caddy:ro" \
  caddy:2.11.4-alpine@sha256:5f5c8640aae01df9654968d946d8f1a56c497f1dd5c5cda4cf95ab7c14d58648 \
  caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile
```

For manual Compose diagnostics on the server, use the generated deployment
environment explicitly:

```bash
docker compose --env-file .deploy.env config --quiet
docker compose --env-file .deploy.env ps
```

Management requests must reach the writer. A stopped slot keeps its container,
so select the running slot:

```bash
docker compose --env-file .deploy.env ps --status running --services | grep '^app-'
```

After deployment, verify the public behavior:

```bash
curl --fail --show-error --location https://foodbox.o-r.kr/healthz
curl --fail --show-error https://foodbox.o-r.kr/api/menu
curl --head http://foodbox.o-r.kr/
curl --include https://foodbox.o-r.kr/api/crawl
```

The HTTP request should redirect to HTTPS, and the blocked administrative route
should return 404.

## Host maintenance

These one-time VM settings keep the small instance from running out of disk or
memory. Apply them manually from a Bash shell; deployments never change them.

Cap the systemd journal at 200 MB:

```bash
sudo mkdir -p /etc/systemd/journald.conf.d
printf '[Journal]\nSystemMaxUse=200M\n' |
  sudo tee /etc/systemd/journald.conf.d/foodbox.conf >/dev/null
sudo systemctl restart systemd-journald
journalctl --disk-usage
```

Add a 1 GB swap file with low swappiness when the VM has none:

```bash
swapon --show
sudo fallocate -l 1G /swapfile
sudo chmod 600 /swapfile
sudo mkswap /swapfile
sudo swapon /swapfile
echo '/swapfile none swap sw 0 0' | sudo tee -a /etc/fstab
printf 'vm.swappiness=10\n' | sudo tee /etc/sysctl.d/99-foodbox-swap.conf
sudo sysctl --system
```

Caddy manages certificates, so disable the legacy certbot renewal timer if it
is still installed:

```bash
systemctl list-timers 'certbot*' 'snap.certbot*'
sudo systemctl disable --now certbot.timer
```

On snap installs the timer is `snap.certbot.renew.timer`.
