# Gateway API conformance

Runs the upstream Gateway API conformance suite, its own `TestConformance`,
against the controller, on demand, in a kind cluster of its own. The suite is
v1.7.0 and needs Go 1.27, so it lives in this nested module. The root module
does not depend on it and it gates no PR.

## Run

```console
make conformance-up        # kind cluster, Gateway API CRDs, MetalLB
make conformance-deploy    # build and deploy the manager, create the GatewayClass
make conformance-run       # run the suite, write a report and a log
make conformance-down      # delete the cluster
```

One test:

```console
make conformance-run CONFORMANCE_RUN_TEST=HTTPRouteSimpleSameNamespace
```

Needs Go, kubectl and a container engine. It has been run with docker only.
kind and kustomize are the versions the root Makefile pins. To deploy another
way, skip `conformance-deploy` and create the GatewayClass yourself: the suite
never creates it.

## Variables

The `CONFORMANCE_*` variables in `Makefile` take the make command line or the
environment. Lists, such as `CONFORMANCE_SKIP_TESTS`, are comma-separated.
`CONFORMANCE_FLAGS` passes further flags to the suite, such as `--debug`,
`--cleanup-base-resources=false` or `-test.timeout=2h`; there is no time limit
by default. The report's version is read from the checkout when the suite
runs, so deploy and run from the same checkout.

`CONFORMANCE_CRD_CHANNEL=experimental` installs the experimental channel,
which a listener's request filters need. Gateway API refuses experimental
CRDs over standard ones, so give that cluster a `CONFORMANCE_CLUSTER_NAME` of
its own.

## Another Praxis build

Pass `CONFORMANCE_INSTALL` an overlay of `config/gateway-api` that sets
`--praxis-image`, pinned by its amd64 manifest digest: Praxis publishes amd64
only, and an arm64 node cannot pick a platform from the index digest.

## Supported features

By default the suite is given no features and reads them from the
GatewayClass `status.supportedFeatures` (`NewConformanceTestSuite` in the
suite's `utils/suite/suite.go`), so the controller holds the only list. A
GatewayClass that publishes none fails the run at once.

The suite skips that read when one test is named. The test then runs whatever
its features, and the report counts it only if they are core to the profile or
listed in `CONFORMANCE_SUPPORTED_FEATURES`.

## Reports

Each run writes `<UTC time>-<class>[-<test>].yaml`, the suite's report, and a
`.log` of the same name with the full output, starting with the command line.
`reports` is git-ignored.

## Without the container

Where the host can reach the LoadBalancer addresses, such as Linux with
docker:

```console
cd test/conformance
KUBECONFIG=$PWD/gwapi-conformance.kubeconfig go test -run '^TestConformance$' -v -timeout 0 \
  sigs.k8s.io/gateway-api/conformance -args --gateway-class=praxis --conformance-profiles=GATEWAY-HTTP
```

## Checking the harness

`make -C test/conformance check` builds the suite, checks `go.mod` is tidy
and runs shellcheck over the scripts. The root `make lint` and
`make lint-extra` do not reach in here.
