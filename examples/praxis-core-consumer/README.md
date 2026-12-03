# core-consumer

A minimal stand-in for a downstream controller that embeds this project's
praxis core layer in its own manager. It exists to be compiled, not run.

`make verify-praxis-core-consumer` at the repository root builds it and regenerates
the praxis core CRDs and RBAC from the markers in the imported packages, then
checks the result against the manifests this repo ships. CI runs it on every
change, so a break in the import contract fails here rather than in the
downstream repository.

Running `make` from this directory does the same thing, building
`controller-gen` through the root Makefile first if it is not already there.

See [docs/PRAXIS_CORE_IMPORT.md](../../docs/PRAXIS_CORE_IMPORT.md) for the contract itself.

## Why a separate module

A downstream controller consumes this project as an ordinary dependency, so
the example must not share the root module's `go.mod`. Being nested, its
dependencies stay out of the root module and out of a real consumer's graph.

The `replace` points at the working tree, so a change and its effect on a
consumer show up in the same diff. A weekly workflow drops the replace and
resolves the module through the proxy instead, which covers the published
path.

## What it checks

| Check | Catches |
| --- | --- |
| `make build` | an unexported symbol, a changed signature, a package moved back under `internal/` |
| `make generate` | markers controller-gen cannot read out of the module cache |
| `make compare` | drift between the CRDs and core role a consumer generates and the ones this repo ships |

The CRD comparison ignores the `controller-gen.kubebuilder.io/version`
annotation, because a consumer pins its own controller-gen and that is the
only line that differs across versions. The role comparison ignores
`metadata.name`, because the consumer names the role itself.
