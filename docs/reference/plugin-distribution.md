# Plugin distribution

How a plugin is packaged, published, installed and withdrawn. Command examples
for activate, rollback, disable and remove are in the
[Plugin SDK guide](plugin-sdk.md#manage-installed-versions).

## Trust model

An operator trusts a publisher by configuring its Ed25519 public key. Nothing
else confers trust: not the repository, its popularity, or the download URL.
The publisher signs a catalog that names each binary by platform, URL, size and
SHA256. The runtime verifies that signature and digest before every call.

A signature proves who published a binary, not that it is safe. A plugin runs as
a separate process with the runtime user's operating system access. It receives
its own configuration and a minimal environment, but **it is not sandboxed**:
declared permissions are reviewed by the operator and are not enforced.

## Release format

A release is one executable per platform, so there is no archive to extract and
no install script.

| Asset | Content |
| --- | --- |
| `<plugin>_<version>_<os>_<arch>` | Executable, at most 256 MiB. |
| `catalog.signed.json` | Signed catalog, at most 4 MiB. |
| `manifest.json` | Plugin manifest, including configuration version and permissions. |
| `<asset>.modules.txt` | Go module inventory of that binary. |
| `LICENSE`, `SHA256SUMS` | License and checksums for manual checks. |

The signed catalog is `{"payload": base64, "signature": base64}`. The payload
holds `protocol`, `expires_at`, `releases` and `revoked`. A release holds
`manifest`, `os`, `arch`, `url`, `sha256`, `size` and optional `notes`.

`manifest.runtime` declares `sdk_range`, `core_range` and optional
`permissions` with `network`, `filesystem`, `credentials` and `operations`
lists.

## Publish a release

Create a key once, and keep the private key outside the repository:

```sh
go run ./cmd/pluginctl keygen --private-key publisher.key --public-key publisher.pub
```

For plugins in this repository, `.github/workflows/plugin-release.yml` runs when
a tag named `plugin-<name>-v<version>` is pushed. Before the first release:

1. Create a `plugin-release` environment with required reviewers.
2. Add `publisher.key` as its `PLUGIN_SIGNING_KEY` secret.
3. Restrict who can create `plugin-*` tags, and enable immutable releases.

The tag version must match the manifest version. The workflow builds four
platforms, signs the catalog, attests build provenance and creates the release.
Check provenance with `gh attestation verify <file> --repo <owner>/<repo>`;
`pluginctl` does not check it.

To build the same assets elsewhere, run `scripts/release/plugin-release.sh`; its
header lists the inputs.

### Catalogs and indexes

Each release carries its own catalog, valid for 90 days. Expiry stops new
installs, not installed versions. A shared index of several publishers or
versions is not provided, and there is no search across sources.

## Install

```sh
pluginctl catalog --catalog URL --public-key publisher.pub
pluginctl install --catalog URL --public-key publisher.pub \
  --id acme.metrics --version 1.1.0 --dir /var/lib/consize/plugins
```

Install checks platform and compatibility before downloading, then size and
digest before the version appears. It does not run the plugin. Downloads use
HTTPS, follow redirects only on the same host (or from `github.com` to GitHub's
asset hosts), and time out after two minutes.

### Offline install

Copy the catalog and binary to the machine, then:

```sh
pluginctl install --catalog-file catalog.signed.json --artifact ./acme_1.1.0_linux_amd64 \
  --public-key publisher.pub --id acme.metrics --version 1.1.0
```

The same signature, expiry, size and digest checks apply.

### First-party releases

The Kubernetes and Prometheus releases use the same IDs as the built-in
plugins. To run a release, leave the matching built-in disabled in the runtime
configuration.

## Review permissions

The first activation, and any activation whose capabilities, permissions or
publisher key differ from the active version, stops and prints what changed and a
digest. Review it, then repeat the command with `--approve <digest>`. The
candidate is not run before approval.

## Updates

```sh
pluginctl updates --catalog URL --public-key publisher.pub --id acme.metrics \
  --dir /var/lib/consize/plugins
```

This lists newer releases with their notes, permission changes and
compatibility, and records any revocations in the catalog. It installs nothing.
Plugin configuration is not migrated: if `configuration_version` changes, update
the configuration before activating, which runs the health check against it.

## Revocation and emergency response

A publisher revokes a binary by listing it in a newly signed catalog:

```json
"revoked": [{"id": "acme.metrics", "sha256": "…", "reason": "credential leak", "block_all": false}]
```

Operators apply it with `pluginctl updates`. **Revocations are not fetched
automatically**, so schedule that command. A revoked release cannot be installed
or activated, and a running one starts no new changes. With `block_all` it is
not run at all, including for rollback. A later or older catalog cannot lift a
revocation; an administrator does that by deleting `<id>.revoked.json`.

To stop a plugin immediately, without a catalog:

```sh
pluginctl disable --id acme.metrics --dir /var/lib/consize/plugins       # no new changes
pluginctl disable --all --id acme.metrics --dir /var/lib/consize/plugins # no calls at all
```

## Records

`pluginctl history --dir …` shows who installed, activated, rolled back,
disabled, removed or revoked what, with source, digest, signer and outcome. A
`started` record with no outcome means the command was interrupted. The log is
`operations.jsonl` in the install root. It is not part of the Consize audit
store and is not tamper-evident, so protect and back up that directory.

## API and UI

`GET /api/plugins` includes `distribution` for installed packages: state,
running, active and previous versions, digest, signer, source, permissions and
the result of the last update check. Changes are made with `pluginctl` on the
host; there is no API to make them, and the web UI does not show these fields.
