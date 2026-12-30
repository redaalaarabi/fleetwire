# Verify a release

The release workflow signs the checksum file and every container image with
[cosign](https://docs.sigstore.dev/) keyless signing. The archives and the
agent snaps are covered by the signed checksum file. A software bill of
materials (SPDX, from Syft) is attached for every archive and snap.

You need cosign 3 or later.

## The signer's identity

The signing certificate names the repository that ran the release workflow,
as it was called at that moment, and a later rename does not change it.
Releases up to v0.2.0 were signed as `Ai-assistant-KIRA/fleetwire`, before
the account was renamed to `redaalaarabi`. Later releases are signed as
`redaalaarabi/fleetwire`. The downloads and images of every release are
under `redaalaarabi`.

```console
$ VERSION=v0.2.0
$ OWNER=Ai-assistant-KIRA   # redaalaarabi for releases after v0.2.0
$ IDENTITY=https://github.com/$OWNER/fleetwire/.github/workflows/release.yml@refs/tags/$VERSION
```

## Binaries

```console
$ BASE=https://github.com/redaalaarabi/fleetwire/releases/download/$VERSION
$ curl -fLO "$BASE/checksums.txt" -fLO "$BASE/checksums.txt.sigstore.json"
$ cosign verify-blob \
    --bundle checksums.txt.sigstore.json \
    --certificate-identity "$IDENTITY" \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com \
    checksums.txt
$ curl -fLO "$BASE/fleetwire_${VERSION#v}_linux_amd64.tar.gz"
$ sha256sum --ignore-missing -c checksums.txt
```

Check the archives only after the signature check succeeds. In releases
after v0.1.1 the checksum file also lists the agent snaps (v0.1.1
attached its snaps by hand, without checksums), so they are checked the
same way:

```console
$ curl -fLO "$BASE/fleetwire-agent_${VERSION}_amd64.snap"
$ sha256sum --ignore-missing -c checksums.txt
$ sudo snap install --dangerous "./fleetwire-agent_${VERSION}_amd64.snap"
```

`--dangerous` is still needed: the snap is not in the Snap Store, so
snapd has no store signature for it; the checksum file's signature takes
that role.

## Container images

Image tags have no leading `v`:

```console
$ cosign verify "ghcr.io/redaalaarabi/fleetwire-api:${VERSION#v}" \
    --certificate-identity "$IDENTITY" \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

The same command works for `fleetwire-bridge` and `fleetwire-ingest`.
