# Releasing HarnessKit

This repository publishes three Go modules from one Git repository:

| Module path                                          | Directory      | Tag format            |
| ---------------------------------------------------- | -------------- | --------------------- |
| `github.com/VictorNaniii/harnesskit-go`              | `.`            | `vX.Y.Z`              |
| `github.com/VictorNaniii/harnesskit-go/contrib/otel` | `contrib/otel` | `contrib/otel/vX.Y.Z` |
| `github.com/VictorNaniii/harnesskit-go/mcp`          | `mcp`          | `mcp/vX.Y.Z`          |

The Go toolchain finds a sub-module version by a tag prefixed with the
sub-module's directory. All three modules are released with the same
`vX.Y.Z`, and all three releases use the `## [vX.Y.Z]` section of
`CHANGELOG.md`.

Pushing any of these tags triggers [`.github/workflows/release.yml`](.github/workflows/release.yml), which
creates a GitHub Release whose notes are the matching `CHANGELOG.md` section.
The workflow fails if that section is missing.

## About the replace directive

`contrib/otel/go.mod` and `mcp/go.mod` contain:

```
require github.com/VictorNaniii/harnesskit-go vX.Y.Z
replace github.com/VictorNaniii/harnesskit-go => ../..   // ".." in mcp
```

Keep the `replace` directive. It is applied only when the sub-module is the
main module, that is, when someone runs `go build` or `go test` inside
`contrib/otel` or `mcp` in this repository. It makes development and CI test
the sub-modules against the root code in the same commit.

Consumers never see the `replace`: Go ignores `replace` directives in
dependencies. A user who runs `go get github.com/VictorNaniii/harnesskit-go/mcp@vX.Y.Z`
gets the root module at the version named in the `require` line, which is
why that line must name a published root version that contains every root
API the sub-module uses. A sub-module whose `require` still points at an
older root version will compile in this repository (because of `replace`)
but fail for users if it depends on newer root APIs.

## Procedure

Replace `X.Y.Z` with the version you are releasing. Run everything from the
repository root unless a step says otherwise.

### 1. Prepare the release branch

```sh
git switch develop && git pull
git switch -c release/vX.Y.Z
```

- Add a `## [vX.Y.Z] - YYYY-MM-DD` section to `CHANGELOG.md`.
- Run the full verification gate from [CONTRIBUTING.md](CONTRIBUTING.md)
  for all three modules.
- Commit (`chore(release): prepare vX.Y.Z changelog and release notes`),
  push, and open a pull request from `release/vX.Y.Z` to `main`. Wait for
  CI to pass, then merge.

### 2. Tag the root module first

```sh
git switch main && git pull
git tag -a vX.Y.Z -m "vX.Y.Z"
git push origin vX.Y.Z
```

Confirm the root version is available from the public module proxy before
going further (this also asks the proxy to fetch it):

```sh
GOPROXY=https://proxy.golang.org go list -m github.com/VictorNaniii/harnesskit-go@vX.Y.Z
```

The output must be `github.com/VictorNaniii/harnesskit-go vX.Y.Z`. If the
proxy has not seen the tag yet, wait a minute and retry.

### 3. Point the sub-modules at the new root version

In each sub-module, bump the root requirement and keep the `replace`
directive:

```sh
(cd contrib/otel && go mod edit -require=github.com/VictorNaniii/harnesskit-go@vX.Y.Z && go mod tidy)
(cd mcp          && go mod edit -require=github.com/VictorNaniii/harnesskit-go@vX.Y.Z && go mod tidy)
git diff -- contrib/otel/go.mod mcp/go.mod   # only the require line should change
```

Re-run the sub-module checks:

```sh
(cd contrib/otel && go vet ./... && go test -race -count=1 ./...)
(cd mcp && go vet ./... && go test -race -count=1 ./...)
```

Commit with `build(otel,mcp): require harnesskit-go vX.Y.Z` and get it onto
`main` (pull request from a short-lived `hotfix/`-style branch, or a direct
push if branch protection allows it). Merge `main` back into `develop`.

Tip: because of the `replace` directive, the require bump resolves locally
even before the root tag exists. You can therefore make this change on the
`release/vX.Y.Z` branch in step 1, so that the root and sub-module tags all
point at the same merge commit and no follow-up commit is needed. Tag order
still matters: push the root tag and confirm it on the proxy before pushing
the sub-module tags.

### 4. Tag the sub-modules

Tag the commit on `main` that contains the bumped `require` lines:

```sh
git switch main && git pull
git tag -a contrib/otel/vX.Y.Z -m "contrib/otel/vX.Y.Z"
git tag -a mcp/vX.Y.Z -m "mcp/vX.Y.Z"
git push origin contrib/otel/vX.Y.Z mcp/vX.Y.Z
```

### 5. Verify on the module proxy

```sh
GOPROXY=https://proxy.golang.org go list -m github.com/VictorNaniii/harnesskit-go@vX.Y.Z
GOPROXY=https://proxy.golang.org go list -m github.com/VictorNaniii/harnesskit-go/contrib/otel@vX.Y.Z
GOPROXY=https://proxy.golang.org go list -m github.com/VictorNaniii/harnesskit-go/mcp@vX.Y.Z
```

Optionally confirm that a clean consumer resolves the expected root version:

```sh
cd "$(mktemp -d)" && go mod init example.com/check
GOPROXY=https://proxy.golang.org go get github.com/VictorNaniii/harnesskit-go/mcp@vX.Y.Z
go list -m github.com/VictorNaniii/harnesskit-go   # must print vX.Y.Z
```

### 6. Check the GitHub Releases

Confirm that the release workflow created three releases (`vX.Y.Z`,
`contrib/otel/vX.Y.Z`, `mcp/vX.Y.Z`) with the right notes. Only the root
release is marked "Latest". If a release is missing, re-run the workflow
from the Actions tab; it updates an existing release rather than failing.

### 7. Merge back into develop

```sh
git switch develop && git pull
git merge --no-ff main
git push origin develop
git push origin --delete release/vX.Y.Z
```

## Mistakes and retractions

Never move or delete a published tag. The module proxy and checksum database
cache versions permanently. To withdraw a bad version, release a new patch
version and add a `retract vX.Y.Z // reason` directive to the affected
module's `go.mod`.
