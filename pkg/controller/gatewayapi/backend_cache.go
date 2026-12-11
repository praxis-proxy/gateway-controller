package gatewayapi

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// newBackendCache builds the cache the layer reads and watches route backends
// through, and adds it to the manager. the manager's own cache holds only the
// services that carry the managed-by label, and a route's backend is anyone's.
func newBackendCache(ctx context.Context, mgr ctrl.Manager) (cache.Cache, error) {
	backends, err := cache.New(mgr.GetConfig(), cache.Options{
		HTTPClient: mgr.GetHTTPClient(),
		Scheme:     mgr.GetScheme(),
		Mapper:     mgr.GetRESTMapper(),
		// a read of any other kind fails rather than starting an informer on
		// every object of that kind in the cluster
		ReaderFailOnMissingInformer: true,
		DefaultTransform:            cache.TransformStripManagedFields(),
	})
	if err != nil {
		return nil, fmt.Errorf("create the backend cache: %w", err)
	}

	for _, kind := range []client.Object{&corev1.Service{}, &discoveryv1.EndpointSlice{}, &corev1.Namespace{}} {
		if _, err := backends.GetInformer(ctx, kind, cache.BlockUntilSynced(false)); err != nil {
			return nil, fmt.Errorf("add the %T informer to the backend cache: %w", kind, err)
		}
	}

	if err := mgr.Add(startedWithCaches{backends}); err != nil {
		return nil, fmt.Errorf("add the backend cache to the manager: %w", err)
	}
	return backends, nil
}

// startedWithCaches has the manager start a cache with its own and wait for
// it to sync before any controller runs. a cache added bare starts later,
// with the other runnables, and is not waited for.
type startedWithCaches struct {
	cache.Cache
}

func (c startedWithCaches) GetCache() cache.Cache {
	return c.Cache
}
