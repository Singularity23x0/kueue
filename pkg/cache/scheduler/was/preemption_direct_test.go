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
	"slices"
	"testing"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/klog/v2"
	kubefeatures "k8s.io/kubernetes/pkg/features"
	"sigs.k8s.io/controller-runtime/pkg/client"
	schedlib "sigs.k8s.io/scheduler-library/pkg/upstreamsync/snapshot"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/podtracker"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
)

type countingPreemptionFilter struct {
	mayFitCalls int
	alwaysFit   bool
	preempted   map[workload.Reference]bool
}

func (f *countingPreemptionFilter) PreemptWorkload(wlKey workload.Reference) {
	if f.preempted == nil {
		f.preempted = make(map[workload.Reference]bool)
	}
	f.preempted[wlKey] = true
}

func (f *countingPreemptionFilter) UnpreemptWorkload(wlKey workload.Reference) {
	delete(f.preempted, wlKey)
}

func (f *countingPreemptionFilter) MayFit() bool {
	f.mayFitCalls++
	return f.alwaysFit
}

func TestScheduleWorkloadPreemptionOnly(t *testing.T) {
	featuregatetesting.SetFeatureGatesDuringTest(t, utilfeature.DefaultFeatureGate, featuregatetesting.FeatureOverrides{
		kubefeatures.GenericWorkload:                 true,
		kubefeatures.TopologyAwareWorkloadScheduling: true,
		kubefeatures.CompositePodGroup:               true,
	})
	features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, true)
	features.SetFeatureGateDuringTest(t, features.SchedulerLibraryDeepIntegration, true)

	ctx := t.Context()
	nodes := []*corev1.Node{
		testingnode.MakeNode("node1").
			Label(corev1.LabelHostname, "node1").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("4"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		testingnode.MakeNode("node2").
			Label(corev1.LabelHostname, "node2").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("4"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj(),
	}

	victim1Key := workload.NewReference("default", "victim-1")
	victim2Key := workload.NewReference("default", "victim-2")
	tracker := &podtracker.Tracker{}
	tracker.Track(testingpod.MakePod("v1-pod", "default").
		UID("v1-uid").
		Annotation(kueue.WorkloadAnnotation, "victim-1").
		NodeName("node1").
		Request(corev1.ResourceCPU, "4").
		Obj())
	tracker.Track(testingpod.MakePod("v2-pod", "default").
		UID("v2-uid").
		Annotation(kueue.WorkloadAnnotation, "victim-2").
		NodeName("node2").
		Request(corev1.ResourceCPU, "4").
		Obj())

	factory, err := NewWASSimulatorFactory(klog.NewContext(ctx, logr.Discard()), nil)
	if err != nil {
		t.Fatalf("NewWASSimulatorFactory failed: %v", err)
	}
	sim, err := factory.NewSimulator(ctx, nodes, tracker)
	if err != nil {
		t.Fatalf("NewSimulator failed: %v", err)
	}

	// Verify reflection extraction succeeds on real *schedlib.ClusterSnapshot.
	wasSim, ok := sim.(*wasSimulator)
	if !ok {
		t.Fatalf("NewSimulator returned %T, want *wasSimulator", sim)
	}
	snap, ok := wasSim.wasSnapshot.(*schedlib.ClusterSnapshot)
	if !ok {
		t.Fatalf("wasSnapshot is %T, want *schedlib.ClusterSnapshot", wasSim.wasSnapshot)
	}
	if profiles, schedSnap, extracted := extractClusterSnapshotInternals(snap); !extracted || profiles == nil || schedSnap == nil {
		t.Fatalf("extractClusterSnapshotInternals failed: extracted=%t profiles=%v schedSnap=%v", extracted, profiles, schedSnap)
	}

	pg := utiltesting.MakePodGroup("incoming-pg", "default").GangMinCount(1).Obj()
	if err := sim.AddPodGroup(ctx, pg); err != nil {
		t.Fatalf("AddPodGroup failed: %v", err)
	}
	incomingPod := testingpod.MakePod("inc-0", "default").
		UID("inc-0-uid").
		Request(corev1.ResourceCPU, "4").
		Obj()
	incomingPod.Spec.SchedulingGroup = &corev1.PodSchedulingGroup{PodGroupName: new("incoming-pg")}

	t.Run("matches ScheduleWorkload on successful preemption and reprieval", func(t *testing.T) {
		candidates := []workload.Reference{victim1Key, victim2Key}
		filterBase := &countingPreemptionFilter{alwaysFit: true}
		want := sim.ScheduleWorkload(
			ctx,
			[]*corev1.Pod{incomingPod},
			simulator.WithPreemptionCandidates(slices.Values(candidates)),
			simulator.WithPreemptionFilter(filterBase),
		)

		filterDirect := &countingPreemptionFilter{alwaysFit: true}
		got := sim.ScheduleWorkload(
			ctx,
			[]*corev1.Pod{incomingPod},
			simulator.WithPreemptionCandidates(slices.Values(candidates)),
			simulator.WithPreemptionFilter(filterDirect),
			simulator.WithPreemptionOnly(true),
		)

		if got.Error != nil {
			t.Fatalf("PreemptionOnly returned unexpected error: %v", got.Error)
		}
		if diff := cmp.Diff(want.PodPlacements, got.PodPlacements); diff != "" {
			t.Errorf("PodPlacements mismatch (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff(want.PreemptionVictims, got.PreemptionVictims); diff != "" {
			t.Errorf("PreemptionVictims mismatch (-want +got):\n%s", diff)
		}
		if len(got.PreemptionVictims) != 1 || got.PreemptionVictims[0] != victim1Key {
			t.Errorf("PreemptionVictims = %v, want [%s]", got.PreemptionVictims, victim1Key)
		}
		// Direct path skips Pass 1's initial MayFit() call.
		if filterDirect.mayFitCalls >= filterBase.mayFitCalls {
			t.Errorf("expected fewer MayFit calls with PreemptionOnly: got %d, baseline %d", filterDirect.mayFitCalls, filterBase.mayFitCalls)
		}
	})

	t.Run("zero candidates returns unschedulable without calling MayFit", func(t *testing.T) {
		filter := &countingPreemptionFilter{alwaysFit: true}
		got := sim.ScheduleWorkload(
			ctx,
			[]*corev1.Pod{incomingPod},
			simulator.WithPreemptionCandidates(slices.Values([]workload.Reference(nil))),
			simulator.WithPreemptionFilter(filter),
			simulator.WithPreemptionOnly(true),
		)
		if got.Error != nil {
			t.Fatalf("unexpected error: %v", got.Error)
		}
		if filter.mayFitCalls != 0 {
			t.Errorf("MayFit called %d times for 0 candidates, want 0", filter.mayFitCalls)
		}
		placement := got.PodPlacements[client.ObjectKeyFromObject(incomingPod)]
		if placement == nil || placement.IsSuccess() {
			t.Errorf("expected failed placement for 0 candidates, got %+v", placement)
		}
	})

	t.Run("rejects SimulateEmpty combined with PreemptionOnly", func(t *testing.T) {
		got := sim.ScheduleWorkload(
			ctx,
			[]*corev1.Pod{incomingPod},
			simulator.WithSimulateEmpty(true),
			simulator.WithPreemptionOnly(true),
		)
		if got.Error == nil {
			t.Fatal("expected error when combining SimulateEmpty and PreemptionOnly, got nil")
		}
	})

	t.Run("falls back to ScheduleWorkload when CommittedPreemptionVictims is non-empty", func(t *testing.T) {
		// CommittedPreemptionVictims contract: committed victims must already be absent from
		// the simulator snapshot (e.g. removed via PreemptWorkload) so Pass 2 can detect that
		// the workload fits once those victims finish terminating.
		unpreempt, err := sim.PreemptWorkload(ctx, victim1Key)
		if err != nil {
			t.Fatalf("PreemptWorkload(%s) failed: %v", victim1Key, err)
		}
		defer func() {
			if err := unpreempt(); err != nil {
				t.Fatalf("unpreempt(%s) failed: %v", victim1Key, err)
			}
		}()

		got := sim.ScheduleWorkload(
			ctx,
			[]*corev1.Pod{incomingPod},
			simulator.WithCommittedPreemptionVictims([]workload.Reference{victim1Key}),
			simulator.WithPreemptionCandidates(slices.Values([]workload.Reference{victim2Key})),
			simulator.WithPreemptionOnly(true),
		)
		if got.Error != nil {
			t.Fatalf("unexpected error with CommittedPreemptionVictims fallback: %v", got.Error)
		}
		if len(got.PreemptionVictims) != 0 {
			t.Errorf("expected waiting on committed victim with 0 new victims, got %v", got.PreemptionVictims)
		}
		placement := got.PodPlacements[client.ObjectKeyFromObject(incomingPod)]
		if placement == nil || placement.Node != "node1" {
			t.Errorf("expected placement on node1 waiting for committed victim, got %+v", placement)
		}
	})

	t.Run("snapshot remains clean after repeated PreemptionOnly calls", func(t *testing.T) {
		got := sim.ScheduleWorkload(ctx, []*corev1.Pod{incomingPod})
		if got.Error != nil {
			t.Fatalf("unexpected error: %v", got.Error)
		}
		placement := got.PodPlacements[client.ObjectKeyFromObject(incomingPod)]
		if placement == nil || placement.IsSuccess() {
			t.Errorf("expected full cluster to remain unschedulable without preemption, got %+v", placement)
		}
	})
}
