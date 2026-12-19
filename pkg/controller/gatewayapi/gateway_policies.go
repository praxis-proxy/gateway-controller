package gatewayapi

import (
	"context"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
	"github.com/praxis-proxy/gateway-controller/pkg/controller/praxis"
)

// the workload that asks the publisher about a policy: what it calls its
// listener and chain, its one filter, and its port
const (
	probeName   = "probe"
	probeFilter = "policy"
	probePort   = 8080
)

// pinnedPolicies answers the publisher's reads of policies with those gather
// read, so that what attach decided on and what is rendered are one reading
// of each. one gather did not find is not found.
type pinnedPolicies struct {
	client.Client
	policies []*praxisv1alpha1.Policy
}

func (c pinnedPolicies) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	into, isPolicy := obj.(*praxisv1alpha1.Policy)
	if !isPolicy {
		return c.Client.Get(ctx, key, obj, opts...)
	}
	at := slices.IndexFunc(c.policies, func(pinned *praxisv1alpha1.Policy) bool {
		return client.ObjectKeyFromObject(pinned) == key
	})
	if at < 0 {
		return apierrors.NewNotFound(praxisv1alpha1.GroupVersion.WithResource("policies").GroupResource(), key.Name)
	}
	c.policies[at].DeepCopyInto(into)
	return nil
}

// publisherOf is publisher with the policies pinned to those given.
func (r *GatewayReconciler) publisherOf(policies []*praxisv1alpha1.Policy) *praxis.WorkloadPublisher {
	publisher := r.publisher()
	publisher.Client = pinnedPolicies{Client: publisher.Client, policies: policies}
	return publisher
}

// policyProblems says why each of the policies cannot be run for a gateway,
// by name, for those that cannot: its document does not render, or a file it
// reads from a secret or a configmap is not there. it asks the publisher, of
// a workload that runs the policy and nothing else, so that what is found
// out here is what publishing would find out, before a listener is served on
// the strength of it.
func (r *GatewayReconciler) policyProblems(ctx context.Context, gateway *gatewayv1.Gateway,
	policies []*praxisv1alpha1.Policy,
) (map[string]string, error) {
	publisher := r.publisherOf(policies)
	var problems map[string]string
	for _, policy := range policies {
		workload := &praxis.Workload{
			Owner: gateway, Name: gatewayWorkloadName(gateway), Namespace: gateway.Namespace,
			Spec: &praxisv1alpha1.ProxySpec{
				Image:     r.ProxyImage,
				Listeners: []praxisv1alpha1.Listener{{Name: probeName, Port: probePort, FilterChains: []string{probeName}}},
				FilterChains: []praxisv1alpha1.ProxyFilterChain{{Name: probeName, Filters: []praxisv1alpha1.FilterEntry{{
					Name: probeFilter,
					Ref:  &praxisv1alpha1.FilterReference{Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind, Name: policy.Name},
				}}}},
			},
		}
		rendered, renderErr, err := publisher.Render(ctx, workload)
		if err != nil {
			return nil, err
		}
		var found []string
		if renderErr != nil {
			found = []string{renderErr.Error()}
		} else {
			found = publisher.ResolveReferences(ctx, workload, rendered)
		}
		if len(found) == 0 {
			continue
		}
		// without where the workload that asked has the policy
		for at := range found {
			found[at] = strings.TrimPrefix(found[at], `chain "`+probeName+`" filter "`+probeFilter+`": `)
			found[at] = strings.TrimPrefix(found[at], `filter chain "`+probeName+`": `)
		}
		problem := strings.Join(found, "; ")
		if problems == nil {
			problems = map[string]string{}
		}
		problems[policy.Name] = problem
	}
	return problems, nil
}

// readsSources reports whether a policy reads a file from a secret or a
// configmap, which no watch of the layer's reports the coming or going of.
func readsSources(policy *praxisv1alpha1.Policy) bool {
	return slices.ContainsFunc(policy.Spec.Files, func(file praxisv1alpha1.FileReference) bool {
		return file.SecretRef != nil || file.ConfigMapRef != nil
	})
}

// sourcesRead says which of the policies' file sources are to be read
// again: missing reports a policy that reads some and cannot be run, which
// one appearing may cure, and present a policy that reads some and can,
// which one going would stop.
func sourcesRead(policies []*praxisv1alpha1.Policy, problems map[string]string) (missing, present bool) {
	for _, policy := range policies {
		if !readsSources(policy) {
			continue
		}
		if problems[policy.Name] != "" {
			missing = true
		} else {
			present = true
		}
	}
	return missing, present
}
