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
