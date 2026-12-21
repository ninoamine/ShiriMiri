# ShiriMiri

An all-in-one delivery platform for Kubernetes (Helm and manifests, with data
source lifecycle planned). First slice: a fast, cache-first Helm installer.

## What works today

```
shirimiri render  <release> --chart <ref> [--values <ref>]... [--set k=v]...
shirimiri install <release> --chart <ref> [--namespace ns] [--context ctx]
shirimiri cache clear
```

- **Chart sources:** local path, `oci://host/repo/chart:1.2.3`,
  `git+https://host/org/repo.git?ref=v1&path=charts/app`, `s3://bucket/key.tgz`
  (use `--s3-endpoint`, `--s3-insecure` for MinIO; credentials from the usual
  `AWS_*` environment variables), `https://.../chart.tgz`.
- **Values** accept any of the same sources, independent of the chart's source.
- **Cache:** `$XDG_CACHE_HOME/shirimiri`. Pinned versions (semver tags, commit
  SHAs) are cached forever; mutable refs (branches, S3 keys, HTTP URLs) are
  re-checked after 5 minutes. `--refresh` bypasses the cache. Git sources are
  shallow clones with history dropped.
- **Render:** Helm SDK, client-side. No cluster call and no `helm` binary needed.
- **Skip unchanged:** a hash of the rendered manifests is stored in ConfigMap `shirimiri-release-<release>`; an identical re-install is skipped (`--force` overrides).
- **Namespace:** `install` does not create it unless you pass `--create-namespace` (API: `"createNamespace": true`).
- **Apply:** server-side apply (field manager `shirimiri`), Namespaces and CRDs
  first, every object labelled `shirimiri.io/release=<release>`.

## Not yet

Release state and prune, hooks and tests, uninstall, chart dependencies that are
not vendored in `charts/`, git auth, registry login, a UI.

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
set. `/data/cache` holds the chart cache and can be deleted at any time.
