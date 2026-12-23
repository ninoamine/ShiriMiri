# ShiriMiri

An all-in-one delivery platform for Kubernetes (Helm and manifests, with data
source lifecycle planned). First slice: a fast, cache-first Helm installer.

## What works today

```
shirimiri render  <release> --chart <ref> [--values <ref>]... [--set k=v]...
shirimiri install <release> --chart <ref> [--namespace ns] [--context ctx]
shirimiri cache clear        # empties the Valkey chart cache
```

- **Chart sources:** local path, `oci://host/repo/chart:1.2.3` (the tag is optional: the newest version is used),
  `git+https://host/org/repo.git?ref=v1&path=charts/app`, `s3://bucket/key.tgz`
  (use `--s3-endpoint`, `--s3-insecure` for MinIO; credentials from the usual
  `AWS_*` environment variables), `https://.../chart.tgz`.
- **Values** accept any of the same sources, independent of the chart's source.
- **Cache:** Valkey only, nothing is cached on disk (set `SHIRIMIRI_VALKEY_ADDR`; without it every source is fetched each time). Pinned versions (semver tags, commit
  SHAs) are cached forever; mutable refs (branches, S3 keys, HTTP URLs) are
  re-checked after 5 minutes. `--refresh` bypasses the cache. Git sources are
  shallow clones with history dropped.
- **Render:** Helm SDK, client-side. No cluster call and no `helm` binary needed.
- **Skip unchanged:** a hash of the rendered manifests is stored in ConfigMap `shirimiri-release-<release>`; an identical re-install is skipped (`--force` overrides).
- **Namespace:** `install` does not create it unless you pass `--create-namespace` (API: `"createNamespace": true`).
- **Prune and uninstall:** the state ConfigMap also records an inventory of applied objects. After a successful apply, objects the chart no longer renders are deleted; `shirimiri uninstall <release> [--dry-run]` (API: `DELETE /v1/installs/{release}?namespace=ns&dryRun=true`) deletes everything the release applied, then its state. Namespaces and CRDs are never deleted. A failed apply prunes nothing.
- **Apply:** server-side apply (field manager `shirimiri`), Namespaces and CRDs
  first, every object labelled `shirimiri.io/release=<release>`.

## Not yet

Hooks and tests, chart dependencies that are
not vendored in `charts/`, deploying into contexts.

## Develop

```
go test ./...
go build ./cmd/shirimiri
```

## Run as a server (Docker)

```
export SHIRIMIRI_TOKEN=$(openssl rand -hex 24)
docker compose up --build
curl -H "Authorization: Bearer $SHIRIMIRI_TOKEN" localhost:8080/v1/installs \
  -d '{"release":"web","chart":"oci://ghcr.io/org/charts/app:1.2.3","namespace":"web"}'
```

The token is mandatory; the server refuses to start without it. The cluster comes
from the mounted kubeconfig, or from the in-cluster service account when none is
set.

## UI and contexts

Open `http://localhost:8080/`. The first visit asks you to create the first account (username and password, 10 characters minimum). After that, sign in with it.

A **context** is a logical isolation boundary, such as `development`, `quality` or `production`. Each has a unique name (letters, digits and dashes, not case sensitive), a description, a color and labels. A `default` context exists from the start and cannot be deleted. Switch context from the menu in the header, like switching realms in Keycloak. Deploying into contexts is not part of this feature yet.

Contexts, users and sessions live in PostgreSQL (migrations run at startup). Contexts are cached in Valkey; the cache lifetime is editable under **Settings** (default 5 minutes, or `SHIRIMIRI_CACHE_TTL` such as `10m` until you save a value), and **Refresh cache** empties it. If Valkey is down the UI and API keep working from the database.

| Variable | Meaning |
| --- | --- |
| `SHIRIMIRI_DATABASE_URL` | PostgreSQL connection string (required for `serve`) |
| `SHIRIMIRI_VALKEY_ADDR` | Valkey `host:port` (required for `serve`; the server still runs if it is unreachable) |
| `SHIRIMIRI_VALKEY_PASSWORD` | Valkey password, if any |
| `SHIRIMIRI_CACHE_TTL` | Initial cache lifetime, a Go duration (default `5m`) |
| `SHIRIMIRI_SECRET_KEY` | Passphrase (16+ characters) that encrypts stored PaaS credentials (AES-256-GCM). Without it, credentials cannot be saved |

## PaaS

Inside a context, the **PaaS** entry in the left menu lists that context's platform services (empty at first). **Add** opens a dialog with a type.

### Kubernetes

Connect-only: ShiriMiri never creates a cluster. A context can have several (staging, production…). Two ways to connect:

- **A kubeconfig**, pasted as text. Certificates must be inlined: `kubectl config view --raw --minify --flatten`. Kubeconfigs that read local files, run helper programs (`exec`, cloud login plugins) or disable certificate checks are refused.
- **An API URL and a token** (a service account token, e.g. `kubectl create token <account> -n <namespace> --duration=8760h`), plus the cluster CA certificate unless it is publicly trusted.

The connection is tested when you save and shown as `connected` or `unreachable` with the reason. Deleting a cluster only forgets the connection, and is refused while a service is installed on it.

**Docker Desktop's Kubernetes with Docker Compose:** its kubeconfig says `https://127.0.0.1:6443`, which inside the app's container is the container itself. Put `https://kubernetes.docker.internal:6443` in **API server address** (the certificate is valid for that name, so verification stays on). `docker-compose.yml` pins that name to the host and sets a public DNS server (`SHIRIMIRI_DNS`, default 1.1.1.1) because Docker Desktop's resolver fails on some public names.

### S3

Two ways to add one:

- **Connect to an existing S3:** endpoint URL, region, access key and secret key. Works with AWS S3 and compatible services (MinIO, Dell ECS, Garage…); no cluster needed. The connection is tested on save (a bucket listing).
- **Install (Garage):** you choose one of the context's Kubernetes clusters (the option is disabled until the context has one) and a chart source: OCI, git or S3, with optional credentials. The install uses that cluster's stored connection, goes into namespace `shirimiri-<context>` (created if missing) as release `garage-<name>`, runs in the background and shows `installing`, `installed` or `failed`. Deleting it uninstalls first; if the cluster cannot be reached, **Remove the record only** drops the entry and leaves the cluster alone. Setting up Garage's layout, keys and buckets is not automated yet.

Garage's chart is published in git and as an OCI artifact. The default is the git source pinned to a tag: `git+https://git.deuxfleurs.fr/Deuxfleurs/garage.git?ref=v2.6.0&path=script/helm/garage`. `oci://git.deuxfleurs.fr/deuxfleurs/charts/garage` also works; without a `:tag` the newest semantic version is used, as `helm install oci://...` does.

Credentials of every PaaS are encrypted in PostgreSQL (`SHIRIMIRI_SECRET_KEY`), never shown again, and a blank field keeps the stored one when editing. A context that still has PaaS cannot be deleted.

## Private sources

Credentials come from environment variables and are scoped to one host, so a
token is never sent to a different server.

| Source | Variables |
| --- | --- |
| Git over HTTPS | `SHIRIMIRI_GIT_HOST` (default `github.com`), `SHIRIMIRI_GIT_TOKEN` |
| Git over SSH (`git+ssh://git@host/org/repo.git`) | `SHIRIMIRI_GIT_HOST`, `SHIRIMIRI_GIT_SSH_KEY` (path to a private key; host key checked against `~/.ssh/known_hosts`) |
| OCI registry | `SHIRIMIRI_OCI_HOST`, `SHIRIMIRI_OCI_USERNAME`, `SHIRIMIRI_OCI_PASSWORD` |
| S3 | the usual `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` (or `MINIO_ACCESS_KEY` / `MINIO_SECRET_KEY`) |

Fetched private content is stored in the cache like any other, so protect Valkey like any store of secrets.

`render` assumes Kubernetes 1.31 unless you pass `--kube-version`; `install` asks the cluster.

## Docker Desktop's Kubernetes

Docker Desktop's kubeconfig points at `https://127.0.0.1:6443`, which inside the
container is the container itself, so the server fails with `reach cluster:
connection refused`. Use a copy of the kubeconfig whose `server:` is
`https://kubernetes.docker.internal:6443` (that name is in the cluster's
certificate; `host.docker.internal` is not) and map it in compose:

```yaml
    extra_hosts:
      - "kubernetes.docker.internal:host-gateway"
```
