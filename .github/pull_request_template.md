## Summary

<!-- What does this change and why? Link issues with "Closes #123". -->

## Type

- [ ] feat
- [ ] fix
- [ ] docs
- [ ] refactor / perf
- [ ] test
- [ ] build / ci / chore

## Modules touched

- [ ] root (`github.com/VictorNaniii/harnesskit-go`)
- [ ] `contrib/otel`
- [ ] `mcp`

## Checklist

- [ ] Targets `develop` (feature/fix branches) or `main` (release/* and hotfix/* only).
- [ ] Commit messages follow Conventional Commits.
- [ ] Root `go.mod` still has zero external dependencies (`go list -m all` prints one line).
- [ ] The verification gate in CONTRIBUTING.md passes for every touched module.
- [ ] `gofmt -l` reports nothing for changed files.
- [ ] New or changed `.go` / `.md` files are pure ASCII.
- [ ] Tests run offline (no live API keys required).
- [ ] `CHANGELOG.md` updated for user-visible changes.
