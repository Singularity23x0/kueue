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
	"fmt"
	"slices"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/klog/v2"
	kubefeatures "k8s.io/kubernetes/pkg/features"
	ctrl "sigs.k8s.io/controller-runtime"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/podtracker"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
)

type alwaysFitFilter struct{}

func (alwaysFitFilter) PreemptWorkload(workload.Reference)   {}
func (alwaysFitFilter) UnpreemptWorkload(workload.Reference) {}
func (alwaysFitFilter) MayFit() bool                         { return true }

// BenchmarkPreemptionDirect isolates the pure savings of skipping Pass 1 inside
// ScheduleWorkload on a fixed 1,000-node snapshot with 190/200 pods fitting before
// Pass 1 fails (MayFit() == true at 0 victims, matching M0 == Fit demoted to Preempt).
func BenchmarkPreemptionDirect(b *testing.B) {
	featuregatetesting.SetFeatureGatesDuringTest(b, utilfeature.DefaultFeatureGate, featuregatetesting.FeatureOverrides{
		kubefeatures.GenericWorkload:                 true,
		kubefeatures.TopologyAwareWorkloadScheduling: true,
		kubefeatures.CompositePodGroup:               true,
	})
	features.SetFeatureGateDuringTest(b, features.SchedulerLibraryIntegration, true)
	features.SetFeatureGateDuringTest(b, features.SchedulerLibraryDeepIntegration, true)

	const (
		totalNodes    = 1000
		group1Nodes   = 132
		freeGroup1    = 95 // 95 * 2 = 190 pod slots free < 200 requested
		requestedPods = 200
	)

	ctrl.SetLogger(logr.Discard())
	ctx := ctrl.LoggerInto(klog.NewContext(b.Context(), logr.Discard()), logr.Discard())
	nodes := make([]*corev1.Node, totalNodes)
	for i := range totalNodes {
		host := fmt.Sprintf("node-%d", i)
		group := "other"
		if i < group1Nodes {
			group = "group-1"
		}
		nodes[i] = testingnode.MakeNode(host).
			Label(corev1.LabelHostname, host).
			Label("node-group", group).
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10"),
				corev1.ResourceMemory: resource.MustParse("100Gi"),
				corev1.ResourcePods:   resource.MustParse("110"),
			}).
			Ready().
			Obj()
	}

	tracker := &podtracker.Tracker{}
	// Victim 0 blocks the remaining 37 nodes of group-1 (6 CPU each, leaving 4 CPU < 5 CPU).
	blockerKey := workload.NewReference("default", "blocker-wl")
	for i := freeGroup1; i < group1Nodes; i++ {
		podName := fmt.Sprintf("blocker-%d", i)
		tracker.Track(testingpod.MakePod(podName, "default").
			UID(podName).
			Annotation(kueue.WorkloadAnnotation, "blocker-wl").
			NodeName(nodes[i].Name).
			Request(corev1.ResourceCPU, "6").
			Request(corev1.ResourceMemory, "60Gi").
			Obj())
	}

	// Non-group-1 decoy victims to test multi-victim prefix search (hi=16).
	decoyKeys := make([]workload.Reference, 15)
	for d := range decoyKeys {
		wlName := fmt.Sprintf("decoy-%d", d)
		decoyKeys[d] = workload.NewReference("default", wlName)
		nodeIdx := group1Nodes + d*10
		podName := fmt.Sprintf("%s-pod", wlName)
		tracker.Track(testingpod.MakePod(podName, "default").
			UID(podName).
			Annotation(kueue.WorkloadAnnotation, wlName).
			NodeName(nodes[nodeIdx].Name).
			Request(corev1.ResourceCPU, "6").
			Request(corev1.ResourceMemory, "60Gi").
			Obj())
	}

	factory, err := NewWASSimulatorFactory(ctx, nil)
	if err != nil {
		b.Fatalf("NewWASSimulatorFactory failed: %v", err)
	}
	sim, err := factory.NewSimulator(ctx, nodes, tracker)
	if err != nil {
		b.Fatalf("NewSimulator failed: %v", err)
	}

	pg := utiltesting.MakePodGroup("bench-pg", "default").GangMinCount(requestedPods).Obj()
	if err := sim.AddPodGroup(ctx, pg); err != nil {
		b.Fatalf("AddPodGroup failed: %v", err)
	}
	incomingPods := make([]*corev1.Pod, requestedPods)
	for i := range requestedPods {
		podName := fmt.Sprintf("inc-%d", i)
		p := testingpod.MakePod(podName, "default").
			UID(podName).
			NodeSelector("node-group", "group-1").
			Request(corev1.ResourceCPU, "5").
			Request(corev1.ResourceMemory, "50Gi").
			Obj()
		p.Spec.SchedulingGroup = &corev1.PodSchedulingGroup{PodGroupName: new("bench-pg")}
		incomingPods[i] = p
	}

	hi16Candidates := append(slices.Clone(decoyKeys), blockerKey)

	scenarios := []struct {
		name           string
		candidates     []workload.Reference
		preemptionOnly bool
		wantVictims    int
	}{
		{name: "ZeroCandidates/Baseline", candidates: nil, preemptionOnly: false, wantVictims: 0},
		{name: "ZeroCandidates/PreemptionOnly", candidates: nil, preemptionOnly: true, wantVictims: 0},
		{name: "Hi1Victim/Baseline", candidates: []workload.Reference{blockerKey}, preemptionOnly: false, wantVictims: 1},
		{name: "Hi1Victim/PreemptionOnly", candidates: []workload.Reference{blockerKey}, preemptionOnly: true, wantVictims: 1},
		{name: "Hi16Victims/Baseline", candidates: hi16Candidates, preemptionOnly: false, wantVictims: 1},
		{name: "Hi16Victims/PreemptionOnly", candidates: hi16Candidates, preemptionOnly: true, wantVictims: 1},
	}

	for _, sc := range scenarios {
		b.Run(sc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				res := sim.ScheduleWorkload(
					ctx,
					incomingPods,
					simulator.WithPreemptionCandidates(slices.Values(sc.candidates)),
					simulator.WithPreemptionFilter(alwaysFitFilter{}),
					simulator.WithPreemptionOnly(sc.preemptionOnly),
				)
				if res.Error != nil {
					b.Fatalf("ScheduleWorkload failed: %v", res.Error)
				}
				if len(res.PreemptionVictims) != sc.wantVictims {
					b.Fatalf("PreemptionVictims = %d, want %d", len(res.PreemptionVictims), sc.wantVictims)
				}
			}
		})
	}
}
