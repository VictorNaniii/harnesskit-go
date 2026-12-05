# Security Policy

## Supported versions

HarnessKit is pre-1.0. Security fixes are made on the latest minor release
line only. The root module and the optional sub-modules (`contrib/otel`,
`mcp`) share version numbers.

| Version | Supported |
| ------- | --------- |
| 0.2.x   | Yes       |
| < 0.2   | No        |

## Reporting a vulnerability

Please do not report security vulnerabilities through public GitHub issues,
discussions, or pull requests.

Report them privately through GitHub Security Advisories:

1. Go to <https://github.com/VictorNaniii/harnesskit-go/security/advisories/new>
   (repository "Security" tab -> "Report a vulnerability").
2. Include:
   - the affected module(s), package(s) and version or commit;
   - a description of the issue and its impact;
   - steps or a minimal program to reproduce it;
   - any suggested fix or mitigation.

Do not include real API keys or other secrets in your report.

## What to expect

- Acknowledgement within 7 days.
- An initial assessment (accepted, needs more information, or declined)
  within 14 days.
- For accepted reports, a fix is developed privately and released as a patch
  version of the supported release line. A GitHub Security Advisory is then
  published, and a CVE is requested where appropriate. Reporters are credited
  unless they ask not to be.

## Scope

In scope: code in this repository, including the root module and the
`contrib/otel` and `mcp` sub-modules. Examples of relevant issues include
sandbox escapes from the `os.OpenRoot`-confined artifact store, path
traversal in file keys, credential leakage from providers (for example API
keys in logs or errors), and denial of service from malformed provider
streams.

Vulnerabilities in third-party dependencies of the sub-modules (OpenTelemetry,
MCP go-sdk) or in the Go standard library should be reported upstream. CI runs
`govulncheck` weekly against all three modules to catch known issues.
