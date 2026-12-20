package gatewayapi

import (
	"slices"

	"sigs.k8s.io/gateway-api/pkg/features"
)

// the one list of what the layer supports. gatewayclass status publishes it
// in this order, which the api requires to be ascending by name, and the
// conformance suite takes it as --supported-features.
//
// an extended feature is listed only once the v1.7.0 suite passes its tests.
// HTTPRoutePathRedirect is left out: a praxis redirect cannot replace a
// matched prefix.
var supportedFeatures = []features.FeatureName{
	features.SupportGateway,
	features.SupportGatewayHTTPListenerIsolation,
	features.SupportGatewayInfrastructure,
	features.SupportGatewayPort8080,
	features.SupportHTTPRoute,
	features.SupportHTTPRoute307RedirectStatusCode,
	features.SupportHTTPRoute308RedirectStatusCode,
	features.SupportHTTPRouteHostRewrite,
	features.SupportHTTPRouteMethodMatching,
	features.SupportHTTPRouteNamedRouteRule,
	features.SupportHTTPRouteParentRefPort,
	features.SupportHTTPRoutePathRewrite,
	features.SupportHTTPRoutePortRedirect,
	features.SupportHTTPRouteResponseHeaderModification,
	features.SupportHTTPRouteSchemeRedirect,
	features.SupportReferenceGrant,
}

func SupportedFeatures() []features.FeatureName {
	return slices.Clone(supportedFeatures)
}
