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
	"fmt"
	"reflect"

	corev1 "k8s.io/api/core/v1"
	fwk "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/backend/cache"
	"k8s.io/kubernetes/pkg/scheduler/framework"
	schedlibpreemption "sigs.k8s.io/scheduler-library/pkg/preemption"
	"sigs.k8s.io/scheduler-library/pkg/upstreamsync"
	schedlib "sigs.k8s.io/scheduler-library/pkg/upstreamsync/snapshot"
)

func extractClusterSnapshotInternals(cluster *schedlib.ClusterSnapshot) (*upstreamsync.ProfileMap, *cache.Snapshot, bool) {
	if cluster == nil {
		return nil, nil, false
	}
	v := reflect.ValueOf(cluster).Elem()
	profilesField := v.FieldByName("profiles")
	snapField := v.FieldByName("schedulerSnapshot")
	if !profilesField.IsValid() || !profilesField.CanAddr() || !snapField.IsValid() || !snapField.CanAddr() {
		return nil, nil, false
	}

	profiles, ok := reflect.NewAt(profilesField.Type(), profilesField.Addr().UnsafePointer()).Elem().Interface().(*upstreamsync.ProfileMap)
	if !ok || profiles == nil {
		return nil, nil, false
	}
	schedSnap, ok := reflect.NewAt(snapField.Type(), snapField.Addr().UnsafePointer()).Elem().Interface().(*cache.Snapshot)
	if !ok || schedSnap == nil {
		return nil, nil, false
	}
	return profiles, schedSnap, true
}

// scheduleWorkloadPreemptionOnly invokes scheduler-library's preemption evaluation directly
// on cluster, bypassing Pass 1 (no-preemption placement) and Pass 2 (committed-victims wait).
// Returns (result, true) when handled directly, or (_, false) when the caller should fall back
// to cluster.ScheduleWorkload.
func scheduleWorkloadPreemptionOnly(
	ctx context.Context,
	cluster *schedlib.ClusterSnapshot,
	pods []*corev1.Pod,
	opts schedlib.ScheduleWorkloadOptions,
) (schedlib.WorkloadSchedulingResult, bool) {
	if len(opts.CommittedVictims) > 0 {
		return schedlib.WorkloadSchedulingResult{}, false
	}
	if len(pods) == 0 {
		return schedlib.WorkloadSchedulingResult{Status: fwk.NewStatus(fwk.Success)}, true
	}

	profiles, schedSnap, ok := extractClusterSnapshotInternals(cluster)
	if !ok {
		return schedlib.WorkloadSchedulingResult{}, false
	}

	podGroupInfo, err := schedlib.BuildGroupHierarchyForTest(schedSnap, pods)
	if err != nil {
		return schedlib.WorkloadSchedulingResult{
			Status: fwk.AsStatus(fmt.Errorf("failed to build pod group hierarchy: %w", err)),
		}, true
	}

	schedFramework, err := profiles.FrameworkForPodGroup(podGroupInfo)
	if err != nil {
		return schedlib.WorkloadSchedulingResult{
			Status: fwk.AsStatus(fmt.Errorf("failed to get framework for pod group: %w", err)),
		}, true
	}

	if opts.PotentialVictims == nil {
		return schedlib.WorkloadSchedulingResult{
			Status: fwk.NewStatus(fwk.Unschedulable, "no potential preemption victims provided"),
		}, true
	}

	sched := upstreamsync.NewScheduler(schedSnap, 0, 0, 1, nil)
	rootCycleState := framework.NewCycleState()
	baseSchedulingFunc := sched.BuildPodGroupSchedulingFunc(schedFramework, podGroupInfo)

	assignments, preemptedVictims, status := schedlibpreemption.EvaluateWorkloadPreemption(
		ctx,
		schedFramework,
		rootCycleState,
		podGroupInfo,
		baseSchedulingFunc,
		opts.WorkloadPreemptionOptions,
	)
	if status.IsError() {
		return schedlib.WorkloadSchedulingResult{Status: status}, true
	}
	if !status.IsSuccess() {
		return schedlib.WorkloadSchedulingResult{Status: status}, true
	}

	var podResults []schedlib.SchedulingResult
	if assignments != nil {
		podResults = make([]schedlib.SchedulingResult, 0, len(assignments.ProposedAssignments))
		for _, pa := range assignments.ProposedAssignments {
			podResults = append(podResults, schedlib.SchedulingResult{
				Pod:              pa.GetPod(),
				Status:           nil,
				SelectedNodeName: pa.GetNodeName(),
				CycleState:       pa.GetCycleState(),
			})
		}
	}
	return schedlib.WorkloadSchedulingResult{
		Status:               fwk.NewStatus(fwk.Unschedulable, "preemption required"),
		PodResults:           podResults,
		WaitingForPreemption: true,
		PreemptionVictims:    preemptedVictims,
	}, true
}
