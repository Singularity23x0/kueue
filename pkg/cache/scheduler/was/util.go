//go:build !exclude_scheduler_library

/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package was

import (
	"context"

	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	schedulerconfig "k8s.io/kubernetes/pkg/scheduler/apis/config"
	schedLibSimulator "sigs.k8s.io/scheduler-library/pkg/simulator"
)

func newSchedulingSimulator(
	ctx context.Context,
	restConfig *rest.Config,
	cfg *schedulerconfig.KubeSchedulerConfiguration,
	opts ...schedLibSimulator.SimulatorOption,
) (*schedLibSimulator.SchedulingSimulator, error) {
	if restConfig == nil {
		restConfig = &rest.Config{Host: offlineHost}
	}
	roClient, err := schedLibSimulator.NewReadonlyClient(restConfig)
	if err != nil {
		return nil, err
	}
	// The enabled plugins read the cluster from the snapshot rather than from the
	// informers, so back the factory with a fake client to keep the scheduler-library
	// from watching the cluster on its own.
	// TODO(#13534): when DRA plugins are enabled, give them the real cluster state,
	// e.g. through a real-client informer factory or schedLibSimulator.WithSharedDRAManager.
	informerFactory := informers.NewSharedInformerFactory(fake.NewClientset(), 0)
	return schedLibSimulator.NewSchedulingSimulator(withWASLogger(ctx), cfg, roClient, informerFactory, opts...)
}

func newWASSchedulerConfig() *schedulerconfig.KubeSchedulerConfiguration {
	feasibilityProfile := newProfileBuilder(feasibilityProfileScheduler).
		withQueueSort().
		withDefaultBinder().
		withNodeUnschedulable().
		withTaintToleration().
		withNodeAffinity().
		withNodePorts().
		withGangScheduling().
		build()

	placementProfile := newProfileBuilder(placementProfileScheduler).
		withQueueSort().
		withDefaultBinder().
		withNodeUnschedulable().
		withTaintToleration().
		withNodeAffinity().
		withNodePorts().
		withGangScheduling().
		withNodeResourcesFit(schedulerconfig.LeastAllocated).
		withTopologyAware().
		withDefaultPreemption(10, 100).
		build()

	return &schedulerconfig.KubeSchedulerConfiguration{
		Profiles: []schedulerconfig.KubeSchedulerProfile{
			feasibilityProfile,
			placementProfile,
		},
	}
}
