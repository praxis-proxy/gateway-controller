package main

import (
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
)

func TestManagerOptions(t *testing.T) {
	for _, leaderElect := range []bool{true, false} {
		opts := managerOptions(runtime.NewScheme(), "0", "", leaderElect)

		if !opts.LeaderElectionReleaseOnCancel {
			t.Errorf("leader election %t: the lease must be released when the manager stops", leaderElect)
		}
		if opts.LeaderElection != leaderElect {
			t.Errorf("leader election = %t, want %t", opts.LeaderElection, leaderElect)
		}
		if opts.Cache.ByObject == nil || opts.Client.Cache == nil {
			t.Errorf("leader election %t: the shared cache and client options are not carried", leaderElect)
		}
	}
}

func TestGatewayAPIOptions(t *testing.T) {
	const image = "mirror.example/praxis@sha256:mirrored"

	if got := gatewayAPIOptions(image).ProxyImage; got != image {
		t.Errorf("gateway image = %q, want %q, the image resolved for --praxis-image", got, image)
	}
}
