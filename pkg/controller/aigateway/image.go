package aigateway

import "cmp"

// DefaultImage is the Praxis runtime image the AIGateway controller renders
// into the Proxy resources it owns, and the image the e2e suite runs the
// Proxy layer against when nothing overrides it.
//
// It is pinned by digest, not by tag. The controller renders native Praxis
// configuration, so the runtime has to understand the configuration this
// version of the controller emits: a tag that moved underneath us would pair
// the controller with a runtime that silently rejects, or misreads, what it
// generates. Bumping this is therefore a deliberate act, taken together with
// whatever configuration change requires the newer runtime.
//
// Published Praxis 0.8.0, linux/amd64.
const DefaultImage = "ghcr.io/praxis-proxy/praxis@sha256:02a5e7f8b7999516e5311cb80deb40b43dd30ef98e0a1a8c92d6d6fdd15ace2b"

// ImageEnvVar is the environment variable an installation sets to override
// DefaultImage. The RELATED_IMAGE_ prefix is the OLM convention: it is how
// release tooling discovers the images an operator bundle needs so they can
// be mirrored for a disconnected install.
const ImageEnvVar = "RELATED_IMAGE_PRAXIS"

// ResolveImage returns the Praxis runtime image to use, preferring an
// installation's override over the compiled-in default. An empty override
// selects DefaultImage, so a controller built and run straight from source
// still renders a working Proxy.
func ResolveImage(override string) string {
	return cmp.Or(override, DefaultImage)
}
