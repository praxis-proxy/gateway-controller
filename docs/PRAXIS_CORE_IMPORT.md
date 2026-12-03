# Importing the praxis core layer

This project's praxis core layer — the `Proxy` and `Policy` APIs in group
`praxis.io`, and the controllers that reconcile them — is importable as an
ordinary Go module, so a downstream controller can run it inside its own
manager rather than deploying this project's binary alongside its own.

The two layers are siblings in both trees, and the directory names match:

| Layer | API | Controllers | Group |
| --- | --- | --- | --- |
| Praxis | `api/praxis/v1alpha1` | `pkg/controller/praxis` | `praxis.io` |
| AI Gateway | `api/aigateway/v1alpha1` | `pkg/controller/aigateway` | `aigateway.praxis.io` |

The AI Gateway layer is not part of this contract. It is a facade that lowers
to the praxis API, so the dependency runs one way only: praxis never imports
it, and a lint rule enforces the direction.

A worked example lives in
[`examples/praxis-core-consumer`](../examples/praxis-core-consumer). CI compiles it on every
change, so the snippets below are kept honest.

## 1. Depend on the module

```console
go get github.com/praxis-proxy/gateway-controller@<commit>
```

There are no semver tags yet, so pin a pseudo-version off `main`. Tagged
releases will follow; until then treat the API as unstable and expect to move
with us.

We track the latest controller-runtime and Kubernetes libraries rather than
declaring a support floor, so minimal version selection may pull your build
up. At the time of writing the praxis core layer needs nothing newer than
controller-runtime v0.25.2 and Kubernetes v0.37.0.

## 2. Register the types and the controllers

```go
import praxiscore "github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"

scheme := runtime.NewScheme()
utilruntime.Must(clientgoscheme.AddToScheme(scheme))
utilruntime.Must(praxiscore.AddToScheme(scheme))

mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: scheme /* and yours */})
// ...
if err := praxiscore.AddToManager(mgr, praxiscore.Options{}); err != nil {
    return err
}
```

`AddToManager` is the supported entry point. It registers both controllers and
the field indexes they rely on. The reconciler types are exported only so that
tests can drive them directly — construct them yourself and you are outside
the contract, because a field added later will compile to its zero value in
your repository.

`Options` is empty today. It exists so that adding a setting later does not
change the signature.

## 3. Generate the CRDs and RBAC

Rather than vendoring YAML, generate both from the markers in the imported
packages. `go.mod` then pins the code and the manifests together, so they
cannot drift:

```make
$(CONTROLLER_GEN) crd \
  paths=github.com/praxis-proxy/gateway-controller/api/praxis/... \
  output:crd:artifacts:config=config/crd/bases

$(CONTROLLER_GEN) rbac:roleName=praxis-core-role \
  paths=github.com/praxis-proxy/gateway-controller/pkg/controller/praxis/... \
  output:rbac:artifacts:config=config/rbac/praxis-core
```

Both paths are recursive and name the praxis core layer explicitly. The two layers
are sibling packages, so selecting one never depends on excluding the other.
This repo generates `config/rbac/role.yaml` from the same path, so that file
is the reference copy of the role.

Generating a separate role rather than merging into your own keeps your
hand-written rules and their justifications untouched; bind both.

Any controller-gen from v0.19.0 to v0.23.0 produces identical output from
these markers apart from the `controller-gen.kubebuilder.io/version`
annotation.

## 4. Manager options

This layer ships `CacheOptions()` and `ClientOptions()`, which label-scope the
informers for the child objects it owns (ConfigMap, Deployment, Service) and
route reads of those types past the cache. They are an optimisation, not a
requirement, and you are not expected to adopt your dependency's manager
configuration wholesale.

One thing is worth knowing if you do adopt them: **take both or neither.** The
scoped cache reports an unlabelled or foreign object as absent, and the
controller's refusal to adopt or overwrite a foreign object occupying a child
name depends on reading those objects live. Applying the cache scoping without
the client settings turns that check into a silent overwrite. If that pairing
is awkward for you, say so and we will export a single helper that merges both
into options you already own.

Secrets need no decision from you. This layer requests only `get` on Secrets —
a controller able to list and watch Secrets cluster-wide is a much larger
grant — and reads them through `mgr.GetAPIReader()`, which bypasses the cache
whatever your manager is configured to do. No Secret informer is ever started,
so there is nothing here to get wrong.

## What is not covered

- **Running both controllers in one cluster.** This project and a downstream
  controller both install cluster-scoped `praxis.io` CRDs, and two managers
  reconciling the same `Proxy` would fight. Treat the installs as mutually
  exclusive.
- **Your manager's MVS outcome.** `examples/praxis-core-consumer` proves the layer
  compiles and generates; it cannot reproduce dependency resolution against
  your module graph.
