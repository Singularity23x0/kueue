//go:build exclude_scheduler_library

package was

import (
	"context"
	"errors"

	"k8s.io/client-go/rest"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
)

var errSchedulerLibraryExcluded = errors.New(
	"scheduler-library integration is compiled out of this binary. Disable the SchedulerLibraryIntegration feature gate.",
)

func NewWASSimulatorFactory(ctx context.Context, restConfig *rest.Config) (simulator.Factory, error) {
	return nil, errSchedulerLibraryExcluded
}

func NewWASClusterStateAdapter(ctx context.Context, restConfig *rest.Config) (simulator.ClusterState, error) {
	return nil, errSchedulerLibraryExcluded
}
