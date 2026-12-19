package llmd

import (
	"context"
	"log"
	"os"
	"testing"
	"time"

	"github.com/praxis-proxy/e2e-framework/pkg/env"
	"github.com/praxis-proxy/e2e-framework/pkg/envconf"
	"github.com/praxis-proxy/e2e-framework/pkg/envfuncs"
)

var testEnv = env.New()

func TestMain(m *testing.M) {
	if path := os.Getenv("VCLUSTER_BIN"); path != "" {
		vindCluster.WithPath(path)
	}
	log.Printf("Suite setup: provisioning Vind cluster %s", clusterName)
	testEnv.Setup(
		envfuncs.CreateCluster(vindCluster, clusterName),
		envfuncs.CreateNamespace(managerNamespace),
		installManager,
		envfuncs.CreateNamespace(fixtureNamespace),
		installKServe,
		installStableModel,
	)

	var cleanupErr error
	testEnv.Finish(func(ctx context.Context, _ *envconf.Config) (context.Context, error) {
		log.Printf("Suite cleanup: deleting Vind cluster %s", clusterName)
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		// Use the original provider so cleanup also works if setup failed before
		// CreateCluster could put the provider in the framework context.
		cleanupErr = vindCluster.Destroy(cleanupCtx)
		return ctx, cleanupErr
	})

	code := testEnv.Run(m)
	if cleanupErr != nil {
		log.Printf("delete Vind cluster %s: %v", clusterName, cleanupErr)
		code = 1
	}
	os.Exit(code)
}
