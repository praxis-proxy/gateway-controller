package attach

import (
	"slices"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// reference is one reference from a Gateway API object to another object.
type reference struct {
	fromKind      gatewayv1.Kind
	fromNamespace string
	group         gatewayv1.Group
	kind          gatewayv1.Kind
	namespace     string
	name          gatewayv1.ObjectName
}

// permitted reports whether the reference stays in its namespace or a
// ReferenceGrant in the namespace it points into allows it.
func (w *world) permitted(ref reference) bool {
	if ref.namespace == ref.fromNamespace {
		return true
	}

	return slices.ContainsFunc(w.grants, func(grant *gatewayv1.ReferenceGrant) bool {
		return grant.Namespace == ref.namespace &&
			slices.ContainsFunc(grant.Spec.From, ref.comesFrom) &&
			slices.ContainsFunc(grant.Spec.To, ref.pointsTo)
	})
}

func (r reference) comesFrom(from gatewayv1.ReferenceGrantFrom) bool {
	return from.Group == gatewayv1.GroupName &&
		from.Kind == r.fromKind &&
		string(from.Namespace) == r.fromNamespace
}

func (r reference) pointsTo(target gatewayv1.ReferenceGrantTo) bool {
	return target.Group == r.group &&
		target.Kind == r.kind &&
		orDefault(target.Name, r.name) == r.name
}
