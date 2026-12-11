# Releasing portos-go

The tag is the release: Go modules are served from the repository by `proxy.golang.org`, so there is no registry
account and no token.

## How a release happens

1. Contract updates arrive as pull requests from the daily **Contract update** workflow
   (`.github/workflows/contract-update.yml`). It reads `next` on `@portpowered/reference-data`; when that is newer
   than `contract.json`'s `referenceData`, it runs `scripts/generate.sh update`, builds and tests, then pushes
   `contract/reference-data-<version>` and opens a pull request whose title starts with `feat!:`, `feat:` or `fix:`
   (from `portos-sdkgen diff`). Run it by hand from the Actions tab with any dist-tag or exact version.
   - A pull request opened with `GITHUB_TOKEN` does not start CI; the workflow already ran the same checks.
     Push an empty commit to the branch (or close and reopen) if you want CI on it.
   - If the repository does not let GitHub Actions create pull requests, the workflow opens an issue linking the
     branch instead. To allow pull requests: Settings > Actions > General > Workflow permissions >
     "Allow GitHub Actions to create and approve pull requests".
2. Pick the version from the commits since the last tag (`feat!:` bumps the minor while we are at 0.x, `feat:` the
   minor, `fix:` the patch). Set `Version` in `client.go` to it in a pull request and merge it.
3. Tag `main` and push the tag:

   ```sh
   git tag v0.1.0 && git push origin v0.1.0
   ```

4. **Release** (`.github/workflows/release.yml`) runs CI on the tag, checks the tag equals `v` + `Version`, creates the
   GitHub release with generated notes and the contract version, and requests the version from
   `proxy.golang.org` so `go get github.com/portpowered/portos-go@v0.1.0` works at once.

Rollback is fix-forward: release a patch, and add a `retract` directive in `go.mod` for the bad version.

## One-time setup

None for publishing. CI and the release use only `GITHUB_TOKEN` (`contents: write` for the release).

## Generator and contract pins

`contract.json` pins both inputs of `generated/`:

- `referenceData`: the `@portpowered/reference-data` version. The contract-update workflow moves it.
- `sdkgen`: the `portos-sdkgen` commit (or tag) to run. Move it by hand in a pull request, run
  `scripts/generate.sh`, and commit the result; CI fails if `generated/` differs from what the pins produce.
