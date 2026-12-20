# Contributing

Thank you for your interest in contributing! Start by
reading the [development conventions]. Submissions that
do not follow the conventions will be rejected.

[development conventions]: https://github.com/praxis-proxy/conventions/blob/main/docs/conventions.md

## Getting Started

1. Fork the repository and clone your fork
2. Build and test: `make build && make test-unit`
3. Run comprehensive checks locally before pushing: `make test`

Requirements are listed in the [README.md].

[README.md]: README.md

## Picking Up an Issue

Find an [open issue] and check its assignees, recent
comments and linked pull requests. If someone is already
working on it, ask how you can help.

If the issue is unassigned, leave a comment asking a
[maintainer] to confirm it's ready for you to take.

> I'd like to work on this. Is it ready, and can you
> assign it to me?

Maintainers can check or complete triage, which requires
both a milestone and a place on a project board. You
don't need access to the board. Wait for a maintainer to
assign you or confirm on the issue that you can start.

[open issue]: https://github.com/praxis-proxy/gateway-controller/issues
[maintainer]: MAINTAINERS.md

## Requesting a Feature

Choose **Enhancement** when you [open an issue][new] to
request a new capability. Describe what you need and
why. Use **Feature** to track work under an existing
epic. For questions or early ideas, use [Praxis Discussions].

[new]: https://github.com/praxis-proxy/gateway-controller/issues/new/choose
[Praxis Discussions]: https://github.com/orgs/praxis-proxy/discussions

## Larger Changes

Features that span multiple PRs, introduce new
architectural patterns, or affect the public interface
go through the [proposal process].

[proposal process]: https://github.com/praxis-proxy/enhancements/blob/main/docs/process.md

## Pull Request Gates

Follow these conventions when preparing a pull request.

- A maximum added lines count of production code (tests, docs, examples excluded)
- `Signed-off-by` trailer on every commit (`git commit -s`)
- Cryptographically signed commits (GPG or SSH)
- Human authorship: commits authored or signed-off by tools are rejected
- Conventional commit subjects (`type(scope): summary`, ≤72 chars)

See the [development conventions] for details and override labels.

## Code Quality

All pull requests must:

- Pass `make test` locally (comprehensive checks: verify, lint, test-unit, test-integration, kind-up, test-e2e)
- Have meaningful commit messages following conventional format
- Include tests for new functionality
- Update documentation if applicable

## Commits

Sign every commit with your GPG or SSH key:

```console
git commit -s  # Adds Signed-off-by trailer
```

Commits must be cryptographically signed. See GitHub's
[commit signature verification] documentation for setup.

[commit signature verification]: https://docs.github.com/en/authentication/managing-commit-signature-verification

### Commit Message Format

Use conventional commits:

```
type(scope): summary

Optional body describing the change in more detail.
Wrap at 72 characters.

Resolves #issue-number
```

**Types:** build, chore, ci, docs, feat, fix, perf, refactor, test

**Example:**

```
feat(crd): add RateLimit policy field

Allow controllers to configure rate limit parameters
per policy. Adds new fields to the CRD and updates
validation rules.

Resolves #42
```
