// Package conformance keeps the upstream Gateway API conformance suite in go.mod: hack/run.sh builds and runs the suite's
// own TestConformance.
package conformance

import _ "sigs.k8s.io/gateway-api/conformance"
