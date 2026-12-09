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
	"errors"

	v1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	schedLibSimulator "sigs.k8s.io/scheduler-library/pkg/simulator"
	schedlibstate "sigs.k8s.io/scheduler-library/pkg/state"
)

var _ simulator.ClusterState = (*clusterStateAdapter)(nil)

type clusterStateAdapter struct {
	mainState    *schedlibstate.ClusterState
	emptyState   *schedlibstate.ClusterState
	shallowState *schedlibstate.ClusterState

	nodes map[string]*v1.Node
	pods  map[client.ObjectKey]*v1.Pod
}

// NewWASClusterStateAdapter returns a simulator.ClusterState serving
// as an adapter for scheduler-library's state.ClusterState.
// The adapter holds two instances of state.ClusterState:
//   - one to approximate the cluster, and
//   - one to simulate the state of the cluster without any Kueue managed workloads.
//
// The adapter considers Pods as managed by Kueue only if they hold a non-empty
// reference to their owner Workload via kueue.WorkloadAnnotation.
func NewWASClusterStateAdapter(
	ctx context.Context,
	restConfig *rest.Config,
	opts ...schedLibSimulator.SimulatorOption,
) (*clusterStateAdapter, error) {
	schedSim, err := newSchedulingSimulator(ctx, restConfig, newWASSchedulerConfig(), opts...)
	if err != nil {
		return nil, err
	}
	newAdapter := &clusterStateAdapter{
		nodes: make(map[string]*v1.Node),
		pods:  make(map[client.ObjectKey]*v1.Pod),
	}
	if newAdapter.mainState, err = schedSim.NewClusterState(withWASLogger(ctx)); err != nil {
		return nil, err
	}
	if newAdapter.emptyState, err = schedSim.NewClusterState(withWASLogger(ctx)); err != nil {
		return nil, err
	}
	if newAdapter.shallowState, err = schedSim.NewClusterState(withWASLogger(ctx)); err != nil {
		return nil, err
	}
	return newAdapter, nil
}

// NewSimulator implements [simulator.ClusterState].
func (cs *clusterStateAdapter) NewSimulator(ctx context.Context, options ...simulator.Option) (simulator.SchedulerSimulator, error) {
	panic("unimplemented")
}

// SyncNodes adds/updates the state of the Nodes in both cluster state instances.
// Nodes are identified by their Name.
func (cs *clusterStateAdapter) SyncNodes(ctx context.Context, nodes ...*v1.Node) {
	log := ctrl.LoggerFrom(ctx)
	for _, node := range nodes {
		oldNode, found := cs.nodes[node.Name]
		if found {
			cs.mainState.Cache.UpdateNode(log, oldNode, node)
			cs.shallowState.Cache.UpdateNode(log, oldNode, node)
			cs.emptyState.Cache.UpdateNode(log, oldNode, node)
		} else {
			cs.mainState.Cache.AddNode(log, node)
			cs.shallowState.Cache.AddNode(log, node)
			cs.emptyState.Cache.AddNode(log, node)
		}
		cs.nodes[node.Name] = node
	}
}

// DeleteNodes removes specified nodes form both state instances.
func (cs *clusterStateAdapter) DeleteNodes(ctx context.Context, nodes ...string) error {
	log := ctrl.LoggerFrom(ctx)
	errs := make([]error, 0, len(nodes))
	for _, nodeName := range nodes {
		node, found := cs.nodes[nodeName]
		if !found {
			continue
		}
		errs = append(
			errs,
			cs.mainState.Cache.RemoveNode(log, node),
			cs.shallowState.Cache.RemoveNode(log, node),
			cs.emptyState.Cache.RemoveNode(log, node),
		)
		delete(cs.nodes, nodeName)
	}
	return errors.Join(errs...)
}

// SyncPods adds/updates the state of the Pods in both state instances.
// The "empty" state is only updated for Pods that are not managed by Kueue.
// It remains clean of Kueue-managed Pods.
func (cs *clusterStateAdapter) SyncPods(ctx context.Context, pods ...*v1.Pod) error {
	log := ctrl.LoggerFrom(ctx)
	errs := make([]error, 0, len(pods))
	for _, pod := range pods {
		errs = append(errs, cs.syncPod(log, pod))
	}
	return errors.Join(errs...)
}

// DeletePods deletes specified Pods form both state instances,
// modifying the "empty" state only for Pods that are not managed by Kueue.
func (cs *clusterStateAdapter) DeletePods(ctx context.Context, pods ...client.ObjectKey) error {
	log := ctrl.LoggerFrom(ctx)
	errs := make([]error, 0, len(pods))
	for _, podKey := range pods {
		pod, found := cs.pods[podKey]
		if !found {
			continue
		}
		errs = append(errs, cs.removePod(log, pod))
	}
	return errors.Join(errs...)
}

func (cs *clusterStateAdapter) syncPod(log klog.Logger, pod *v1.Pod) error {
	podKey := client.ObjectKeyFromObject(pod)
	oldPod, found := cs.pods[podKey]
	if found && managedByKueue(oldPod) == managedByKueue(pod) && oldPod.Spec.NodeName == pod.Spec.NodeName && oldPod.UID == pod.UID {
		return cs.updatePod(log, oldPod, pod)
	}
	if found {
		if err := cs.removePod(log, oldPod); err != nil {
			return err
		}
	}
	return cs.addPod(log, pod)
}

func (cs *clusterStateAdapter) updatePod(log klog.Logger, oldPod *v1.Pod, newPod *v1.Pod) error {
	errs := []error{
		cs.mainState.Cache.UpdatePod(log, oldPod, newPod),
		cs.shallowState.Cache.UpdatePod(log, oldPod, newPod),
	}
	if !managedByKueue(oldPod) {
		errs = append(errs, cs.emptyState.Cache.UpdatePod(log, oldPod, newPod))
	}
	err := errors.Join(errs...)
	if err == nil {
		cs.pods[client.ObjectKeyFromObject(newPod)] = newPod
	}
	return err
}

func (cs *clusterStateAdapter) removePod(log klog.Logger, pod *v1.Pod) error {
	errs := []error{
		cs.mainState.Cache.RemovePod(log, pod),
		cs.shallowState.Cache.RemovePod(log, pod),
	}
	if !managedByKueue(pod) {
		errs = append(errs, cs.emptyState.Cache.RemovePod(log, pod))
	}
	err := errors.Join(errs...)
	if err == nil {
		delete(cs.pods, client.ObjectKeyFromObject(pod))
	}
	return err
}

func (cs *clusterStateAdapter) addPod(log klog.Logger, pod *v1.Pod) error {
	errs := []error{
		cs.mainState.Cache.AddPod(log, pod),
		cs.shallowState.Cache.AddPod(log, pod),
	}
	if !managedByKueue(pod) {
		errs = append(errs, cs.emptyState.Cache.AddPod(log, pod))
	}
	err := errors.Join(errs...)
	if err == nil {
		cs.pods[client.ObjectKeyFromObject(pod)] = pod
	}
	return err
}

func managedByKueue(pod *v1.Pod) bool {
	wl, hasWl := pod.Annotations[kueue.WorkloadAnnotation]
	return hasWl && wl != ""
}
