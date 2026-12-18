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

package scheduler

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/component-base/featuregate"
	"k8s.io/klog/v2"
	kubefeatures "k8s.io/kubernetes/pkg/features"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/was"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	"sigs.k8s.io/kueue/pkg/util/routine"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingdra "sigs.k8s.io/kueue/pkg/util/testingjobs/dra"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
)

type schedLibBenchMode int

const (
	schedLibBenchNone schedLibBenchMode = iota
	schedLibBenchDeep
	schedLibBenchMixed
	schedLibBenchDeepLowVictimFrag
	schedLibBenchDeepZeroCandidates
	schedLibBenchDeepCohortTwoStrategies
)

func BenchmarkSchedulerTAS(b *testing.B) {
	deepFeatureGates := map[featuregate.Feature]bool{
		kubefeatures.GenericWorkload:                 true,
		kubefeatures.TopologyAwareWorkloadScheduling: true,
		kubefeatures.CompositePodGroup:               true,
		features.SchedulerLibraryIntegration:         true,
		features.SchedulerLibraryDeepIntegration:     true,
	}

	cases := map[string]struct {
		// nodes is the total number of nodes in the simulated cluster.
		nodes int
		// nodeGroups is the number of node groups (e.g. racks or zones) the nodes are divided into.
		nodeGroups int
		// requestedPods is the number of pods in the pending workload we try to schedule.
		requestedPods int
		// requestedNodeFractionPercent is the percentage of a single node's capacity
		// (CPU and Memory) that each pod in the requested workload requires.
		// For example, 50 means each pod requires 50% of a node's resources.
		requestedNodeFractionPercent int
		// numResources is the number of resources per node (CPU, Memory, plus mock custom resources).
		numResources int
		// devicesPerNode is the number of DRA devices each node publishes in a ResourceSlice.
		// When set, each Pod also claims devices through a ResourceClaimTemplate: one for the
		// admitted Pods, the same fraction of a node for the requested ones.
		devicesPerNode int
		// promiseEvery makes every promiseEvery-th admitted Workload one whose Pods are not bound
		// yet, so the device check takes its devices as promises. The Pods of the others run and
		// hold their devices through allocated ResourceClaims.
		promiseEvery int
		// schedLibMode configures SchedulerLibraryIntegration simulator wiring and workload layout.
		schedLibMode schedLibBenchMode
		// unmanagedPods is the number of background real Pods (without WorkloadAnnotation)
		// tracked via cqCache.TrackPod across the cluster nodes.
		unmanagedPods int
		featureGates  map[featuregate.Feature]bool
	}{
		"nodes=1000/nodeGroups=8/pods=200/res=30": {
			nodes:                        1000,
			nodeGroups:                   8,
			requestedPods:                200,
			requestedNodeFractionPercent: 50,
			numResources:                 30,
		},
		"nodes=1000/nodeGroups=8/pods=200/res=2/devices=8": {
			nodes:                        1000,
			nodeGroups:                   8,
			requestedPods:                200,
			requestedNodeFractionPercent: 50,
			numResources:                 2,
			devicesPerNode:               8,
			promiseEvery:                 4,
			featureGates: map[featuregate.Feature]bool{
				features.TASNodeFeasibilityForAllLevels: true,
				features.KueueDRAIntegration:            true,
				features.KueueDRADeviceFeasibility:      true,
			},
		},
		"SchedulerLibrary=Deep/nodes=1000/nodeGroups=8/pods=200/res=2": {
			nodes:                        1000,
			nodeGroups:                   8,
			requestedPods:                200,
			requestedNodeFractionPercent: 50,
			numResources:                 2,
			promiseEvery:                 4,
			schedLibMode:                 schedLibBenchDeep,
			unmanagedPods:                500,
			featureGates:                 deepFeatureGates,
		},
		"SchedulerLibrary=Mixed/nodes=1000/nodeGroups=8/pods=200/res=2": {
			nodes:                        1000,
			nodeGroups:                   8,
			requestedPods:                200,
			requestedNodeFractionPercent: 50,
			numResources:                 2,
			promiseEvery:                 4,
			schedLibMode:                 schedLibBenchMixed,
			unmanagedPods:                250,
			featureGates:                 deepFeatureGates,
		},
		"SchedulerLibrary=Deep/LowVictimFragmentation": {
			nodes:                        1000,
			nodeGroups:                   8,
			requestedPods:                200,
			requestedNodeFractionPercent: 50,
			numResources:                 2,
			promiseEvery:                 4,
			schedLibMode:                 schedLibBenchDeepLowVictimFrag,
			unmanagedPods:                500,
			featureGates:                 deepFeatureGates,
		},
		"SchedulerLibrary=Deep/DemotedZeroCandidates": {
			nodes:                        1000,
			nodeGroups:                   8,
			requestedPods:                200,
			requestedNodeFractionPercent: 50,
			numResources:                 2,
			promiseEvery:                 4,
			schedLibMode:                 schedLibBenchDeepZeroCandidates,
			unmanagedPods:                500,
			featureGates:                 deepFeatureGates,
		},
		"SchedulerLibrary=Deep/DemotedCohortTwoStrategies": {
			nodes:                        1000,
			nodeGroups:                   8,
			requestedPods:                200,
			requestedNodeFractionPercent: 50,
			numResources:                 2,
			promiseEvery:                 4,
			schedLibMode:                 schedLibBenchDeepCohortTwoStrategies,
			unmanagedPods:                500,
			featureGates:                 deepFeatureGates,
		},
	}
	for name, tc := range cases {
		b.Run(name, func(b *testing.B) {
			features.SetFeatureGatesDuringTest(b, tc.featureGates)
			numDevices := int64(tc.devicesPerNode)
			requestedDevices := numDevices * int64(tc.requestedNodeFractionPercent) / 100
			numNodes := tc.nodes
			numNodeGroups := tc.nodeGroups
			numRequestedPods := tc.requestedPods
			requestedNodeFractionPercent := tc.requestedNodeFractionPercent
			numResources := tc.numResources

			now := time.Now()
			branchingFactor := max(int(math.Sqrt(float64(numNodes))), 1)

			nodes := make([]corev1.Node, numNodes)

			type nodeCap struct {
				cpu int64
				ram int64
				dev int64
			}
			caps := make([]nodeCap, numNodes)
			var deviceObjs []client.Object
			if numDevices > 0 {
				deviceObjs = append(deviceObjs,
					testingdra.MakeDeviceClass("gpu.example.com").Obj(),
					utiltesting.MakeResourceClaimTemplate("gpu-one", "default").
						DeviceRequest("gpu", "gpu.example.com", 1).
						Obj(),
					utiltesting.MakeResourceClaimTemplate("gpu-req", "default").
						DeviceRequest("gpu", "gpu.example.com", requestedDevices).
						Obj(),
				)
			}

			var deepNodeIndices, shallowNodeIndices []int
			var group1Indices, group2Indices, otherGroupIndices []int
			blockID := 0
			nodeID := 0
			for i := range numNodes {
				nodeID++
				if nodeID == branchingFactor {
					nodeID = 0
					blockID++
				}
				host := fmt.Sprintf("node-%d-%d", blockID, nodeID)
				gName := fmt.Sprintf("group-%d", blockID%numNodeGroups+1)

				allocatable := corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("10"),
					corev1.ResourceMemory: resource.MustParse("100Gi"),
					corev1.ResourcePods:   resource.MustParse("110"),
				}
				// 0 and 1 are CPU/Memory, additional ones are mocked.
				for r := 2; r < numResources; r++ {
					allocatable[corev1.ResourceName(fmt.Sprintf("example.com/res-%d", r))] = resource.MustParse("10")
				}

				nw := testingnode.MakeNode(host).
					Label("cloud.com/topology-block", fmt.Sprintf("b-%d", blockID)).
					Label(corev1.LabelHostname, host).
					Label("tas-node", "true").
					Label("node-group", gName).
					StatusAllocatable(allocatable).
					Ready()
				if tc.schedLibMode == schedLibBenchMixed {
					if blockID%2 == 0 {
						nw.Label("tas-pool", "deep")
						deepNodeIndices = append(deepNodeIndices, i)
					} else {
						nw.Label("tas-pool", "shallow")
						shallowNodeIndices = append(shallowNodeIndices, i)
					}
				}
				if gName == "group-1" {
					group1Indices = append(group1Indices, i)
				} else {
					otherGroupIndices = append(otherGroupIndices, i)
					if gName == "group-2" {
						group2Indices = append(group2Indices, i)
					}
				}
				nodes[i] = *nw.Obj()
				caps[i] = nodeCap{cpu: 10, ram: 100, dev: numDevices}
				if numDevices > 0 {
					deviceObjs = append(deviceObjs, testingdra.MakeResourceSlice(host+"-gpus", "gpu.example.com").
						NodeName(host).
						Pool(host+"-gpus", 1, 1).
						Devices("gpu", int(numDevices), "model", "a100").
						Obj())
				}
			}

			var workloads []kueue.Workload
			var runningPods []*corev1.Pod
			jobGVK := batchv1.SchemeGroupVersion.WithKind("Job")

			type podPlace struct {
				node int
				dev  int64
			}

			appendAdmittedWorkload := func(
				wlIdx int,
				priority int32,
				cqName kueue.ClusterQueueReference,
				lqName kueue.LocalQueueName,
				flavorName kueue.ResourceFlavorReference,
				cpuReq, ramReq int64,
				placed []podPlace,
				assignments map[string]int32,
			) {
				levels := []string{corev1.LabelHostname}
				ta := utiltestingapi.MakeTopologyAssignment(levels)
				for h, count := range assignments {
					ta.Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{h}, count).Obj())
				}

				cpuReqStr := strconv.FormatInt(cpuReq, 10)
				ps := utiltestingapi.MakePodSet("main", len(placed)).
					Request(corev1.ResourceCPU, cpuReqStr).
					Request(corev1.ResourceMemory, fmt.Sprintf("%dGi", ramReq))
				for r := 2; r < numResources; r++ {
					ps.Request(corev1.ResourceName(fmt.Sprintf("example.com/res-%d", r)), cpuReqStr)
				}

				podCount := int64(len(placed))
				totalCPUStr := strconv.FormatInt(cpuReq*podCount, 10)
				totalRAMStr := fmt.Sprintf("%dGi", ramReq*podCount)
				psa := utiltestingapi.MakePodSetAssignment("main").
					Assignment(corev1.ResourceCPU, flavorName, totalCPUStr).
					Assignment(corev1.ResourceMemory, flavorName, totalRAMStr).
					TopologyAssignment(ta.Obj())
				for r := 2; r < numResources; r++ {
					psa.Assignment(corev1.ResourceName(fmt.Sprintf("example.com/res-%d", r)), flavorName, totalCPUStr)
				}
				if numDevices > 0 {
					ps.ResourceClaimTemplate("gpu", "gpu-one")
					psa.Assignment("example.com/gpu", flavorName, strconv.FormatInt(podCount, 10))
				}

				wl := utiltestingapi.MakeWorkload(fmt.Sprintf("wl-%d", wlIdx), "default").
					UID(types.UID(fmt.Sprintf("wl-%d", wlIdx))).
					Queue(lqName).
					Priority(priority).
					PodSets(*ps.Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(cqName).
						PodSets(psa.Obj()).Obj(), now).
					AdmittedAt(true, now).
					Obj()

				if numDevices > 0 {
					utiltestingapi.AppendOwnerReference(wl, jobGVK, wl.Name, wl.Name+"-job", new(true), new(true))
				}
				workloads = append(workloads, *wl)
				if (numDevices > 0 || tc.schedLibMode != schedLibBenchNone) && (tc.promiseEvery == 0 || wlIdx%tc.promiseEvery != 0) {
					for k, p := range placed {
						host := nodes[p.node].Name
						podName := fmt.Sprintf("%s-%d", wl.Name, k)
						pw := testingpod.MakePod(podName, "default").
							UID(podName).
							Annotation(kueue.WorkloadAnnotation, wl.Name).
							Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
							Label(constants.PodSetLabel, "main").
							NodeName(host).
							Request(corev1.ResourceCPU, cpuReqStr).
							Request(corev1.ResourceMemory, fmt.Sprintf("%dGi", ramReq))
						if numDevices > 0 {
							pw.OwnerReferenceWithUID(wl.Name, jobGVK, wl.Name+"-job").
								ResourceClaimTemplate("gpu", "gpu-one").
								ResourceClaimStatus("gpu", podName+"-gpu")
							deviceObjs = append(deviceObjs, utiltesting.MakeResourceClaim(podName+"-gpu", "default").
								DeviceRequest("gpu", "gpu.example.com", 1).
								Allocated("gpu", "gpu.example.com", host+"-gpus", fmt.Sprintf("gpu-%d", p.dev)).
								ReservedFor(podName).
								Obj())
						}
						runningPods = append(runningPods, pw.Obj())
					}
				}
			}

			// Pre-populate the cluster with admitted workloads until it is full.
			wlIdx := 1
			fillPool := func(nodeIndices []int, cqName kueue.ClusterQueueReference, lqName kueue.LocalQueueName, flavorName kueue.ResourceFlavorReference, priorityOffset int32) {
				for poolIdx := 1; ; poolIdx++ {
					cpuReq := int64(poolIdx%10) + 1
					ramReq := int64(poolIdx%100) + 1
					podsCount := (poolIdx*10)%int(math.Sqrt(float64(numNodes))) + 1

					var placed []podPlace
					podsPlaced := 0
					assignments := make(map[string]int32)
					capsBackup := make([]nodeCap, len(nodeIndices))
					for k, j := range nodeIndices {
						capsBackup[k] = caps[j]
					}

					for _, j := range nodeIndices {
						if podsPlaced >= podsCount {
							break
						}
						for caps[j].cpu >= cpuReq && caps[j].ram >= ramReq && (numDevices == 0 || caps[j].dev >= 1) && podsPlaced < podsCount {
							caps[j].cpu -= cpuReq
							caps[j].ram -= ramReq
							caps[j].dev--
							podsPlaced++
							assignments[nodes[j].Labels[corev1.LabelHostname]]++
							placed = append(placed, podPlace{node: j, dev: numDevices - caps[j].dev - 1})
						}
					}

					if podsPlaced < podsCount {
						for k, j := range nodeIndices {
							caps[j] = capsBackup[k]
						}
						break
					}

					appendAdmittedWorkload(wlIdx, priorityOffset+int32(wlIdx), cqName, lqName, flavorName, cpuReq, ramReq, placed, assignments)
					wlIdx++
				}
			}

			placeSinglePerNode := func(nodeIndices []int, priority int32, cqName kueue.ClusterQueueReference, lqName kueue.LocalQueueName, flavorName kueue.ResourceFlavorReference, cpuReq, ramReq int64) {
				placed := make([]podPlace, 0, len(nodeIndices))
				assignments := make(map[string]int32, len(nodeIndices))
				for _, j := range nodeIndices {
					caps[j].cpu -= cpuReq
					caps[j].ram -= ramReq
					placed = append(placed, podPlace{node: j})
					assignments[nodes[j].Labels[corev1.LabelHostname]]++
				}
				appendAdmittedWorkload(wlIdx, priority, cqName, lqName, flavorName, cpuReq, ramReq, placed, assignments)
				wlIdx++
			}

			switch tc.schedLibMode {
			case schedLibBenchMixed:
				fillPool(deepNodeIndices, "cq-deep", "lq-deep", "tas-flavor-deep", 0)
				fillPool(shallowNodeIndices, "cq-shallow", "lq-shallow", "tas-flavor-shallow", 0)
			case schedLibBenchDeepLowVictimFrag:
				// Leave 95 group-1 nodes free (190 pod slots < 200 requested) and block the
				// remaining 37 group-1 nodes with a single lowest-priority workload (wl-1, hi=1),
				// so Pass 1 places 190 pods before failing and freeing wl-1 alone admits all 200.
				blockedGroup1 := group1Indices[min(95, len(group1Indices)):]
				placeSinglePerNode(blockedGroup1, 1, "tas-main", "tas-main", "tas-flavor", 6, 60)
				fillPool(otherGroupIndices, "tas-main", "tas-main", "tas-flavor", 10)
			case schedLibBenchDeepZeroCandidates:
				// Leave 95 group-1 nodes free (190 pod slots) and block 37 group-1 nodes with
				// high-priority workloads so Pass 1 does realistic near-fit placement before failing
				// and entering scheduleWithPreemption with 0 eligible candidates.
				blockedGroup1 := group1Indices[min(95, len(group1Indices)):]
				placeSinglePerNode(blockedGroup1, 1000, "tas-main", "tas-main", "tas-flavor", 6, 60)
				fillPool(otherGroupIndices, "tas-main", "tas-main", "tas-flavor", 1001)
			case schedLibBenchDeepCohortTwoStrategies:
				// Block 37 group-1 nodes with a high-priority cq-a workload (190/200 pods fit).
				blockedGroup1 := group1Indices[min(95, len(group1Indices)):]
				placeSinglePerNode(blockedGroup1, 1000, "cq-a", "lq-a", "tas-flavor", 6, 60)
				// Single borrowing workload in cq-b on 20 group-2 nodes (200 CPU > 100 CPU nominal),
				// giving cq-a one cohort reclaim candidate so classicalPreemptionStrategy yields
				// two strategies ({true}, {false}), both with MayFit() == true at 0 victims.
				borrowNodes := group2Indices[:min(20, len(group2Indices))]
				placeSinglePerNode(borrowNodes, 1, "cq-b", "lq-b", "tas-flavor", 10, 100)
				fillPool(otherGroupIndices, "cq-a", "lq-a", "tas-flavor", 1001)
			default:
				allNodeIndices := make([]int, numNodes)
				for i := range numNodes {
					allNodeIndices[i] = i
				}
				fillPool(allNodeIndices, "tas-main", "tas-main", "tas-flavor", 0)
			}

			var unmanagedPods []*corev1.Pod
			if tc.unmanagedPods > 0 {
				unmanagedPods = make([]*corev1.Pod, tc.unmanagedPods)
				for i := range tc.unmanagedPods {
					podName := fmt.Sprintf("unmanaged-bg-%d", i)
					// Keep 0 CPU/Memory requests so 2x50% pending Pods still fit per node
					// in Deep mode while exercising real unmanaged Pod tracking.
					unmanagedPods[i] = testingpod.MakePod(podName, "default").
						UID(podName).
						NodeName(nodes[i%numNodes].Name).
						Obj()
				}
			}

			requestedCPU := int64(10 * requestedNodeFractionPercent / 100)
			requestedRAM := int64(100 * requestedNodeFractionPercent / 100)
			requestedCPUStr := strconv.FormatInt(requestedCPU, 10)
			var requestedOpts []workload.InfoOption
			if numDevices > 0 {
				requestedOpts = append(requestedOpts, workload.WithPreprocessedDRAResources(
					map[kueue.PodSetReference]corev1.ResourceList{"main": {"example.com/gpu": *resource.NewQuantity(requestedDevices, resource.DecimalSI)}}, nil))
			}

			makeRequestedWl := func(wlName string, lqName kueue.LocalQueueName, nodeGroup string, count int, priority int32) *kueue.Workload {
				psReq := utiltestingapi.MakePodSet("main", count).
					Request(corev1.ResourceCPU, requestedCPUStr).
					Request(corev1.ResourceMemory, fmt.Sprintf("%dGi", requestedRAM)).
					NodeSelector(map[string]string{"node-group": nodeGroup}).
					UnconstrainedTopologyRequest()
				for r := 2; r < numResources; r++ {
					psReq.Request(corev1.ResourceName(fmt.Sprintf("example.com/res-%d", r)), requestedCPUStr)
				}
				if numDevices > 0 {
					psReq.ResourceClaimTemplate("gpu", "gpu-req")
				}
				return utiltestingapi.MakeWorkload(wlName, "default").
					UID(types.UID(wlName)).
					Queue(lqName).
					Priority(priority).
					PodSets(*psReq.Obj()).
					Obj()
			}

			tasTopology := utiltestingapi.MakeTopology("tas-topology").
				Levels("cloud.com/topology-block", corev1.LabelHostname).
				Obj()

			makeFlavorQuotaObj := func(flavorName, cpuQuota, memQuota, cpuBorrow, memBorrow string) kueue.FlavorQuotas {
				fq := utiltestingapi.MakeFlavorQuotas(flavorName).
					Resource(corev1.ResourceCPU, cpuQuota, cpuBorrow).
					Resource(corev1.ResourceMemory, memQuota, memBorrow)
				for r := 2; r < numResources; r++ {
					fq.Resource(corev1.ResourceName(fmt.Sprintf("example.com/res-%d", r)), cpuQuota, cpuBorrow)
				}
				if numDevices > 0 {
					fq.Resource("example.com/gpu", cpuQuota, cpuBorrow)
				}
				return *fq.Obj()
			}

			var (
				tasFlavors     []*kueue.ResourceFlavor
				cqs            []kueue.ClusterQueue
				lqs            []kueue.LocalQueue
				requestedWls   []*kueue.Workload
				wantPreemptees bool
				wantExactIdx   int
			)
			wantPreemptees = true
			switch tc.schedLibMode {
			case schedLibBenchMixed:
				tasFlavors = []*kueue.ResourceFlavor{
					utiltestingapi.MakeResourceFlavor("tas-flavor-deep").
						NodeLabel("tas-node", "true").
						NodeLabel("tas-pool", "deep").
						TopologyName("tas-topology").
						Obj(),
					utiltestingapi.MakeResourceFlavor("tas-flavor-shallow").
						NodeLabel("tas-node", "true").
						NodeLabel("tas-pool", "shallow").
						TopologyName("tas-topology").
						Obj(),
				}
				cqs = []kueue.ClusterQueue{
					*utiltestingapi.MakeClusterQueue("cq-deep").
						Annotation(kueue.PreferredAssignmentPlannerAnnotation, string(kueue.KubeSchedulerDeepIntegration)).
						Preemption(kueue.ClusterQueuePreemption{
							WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
						}).
						ResourceGroup(makeFlavorQuotaObj("tas-flavor-deep", "100000", "1000000Gi", "", "")).
						Obj(),
					*utiltestingapi.MakeClusterQueue("cq-shallow").
						Annotation(kueue.PreferredAssignmentPlannerAnnotation, string(kueue.KubeSchedulerShallowIntegration)).
						Preemption(kueue.ClusterQueuePreemption{
							WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
						}).
						ResourceGroup(makeFlavorQuotaObj("tas-flavor-shallow", "100000", "1000000Gi", "", "")).
						Obj(),
				}
				lqs = []kueue.LocalQueue{
					*utiltestingapi.MakeLocalQueue("lq-deep", "default").ClusterQueue("cq-deep").Obj(),
					*utiltestingapi.MakeLocalQueue("lq-shallow", "default").ClusterQueue("cq-shallow").Obj(),
				}
				// Run 1 Deep + 1 Shallow scheduling cycle per benchmark iteration.
				requestedWls = []*kueue.Workload{
					makeRequestedWl("requested-wl-deep", "lq-deep", "group-1", numRequestedPods, int32(wlIdx)),
					makeRequestedWl("requested-wl-shallow", "lq-shallow", "group-2", numRequestedPods, int32(wlIdx)),
				}
			case schedLibBenchDeepCohortTwoStrategies:
				wantPreemptees = false
				tasFlavors = []*kueue.ResourceFlavor{
					utiltestingapi.MakeResourceFlavor("tas-flavor").
						NodeLabel("tas-node", "true").
						TopologyName("tas-topology").
						Obj(),
				}
				cqs = []kueue.ClusterQueue{
					*utiltestingapi.MakeClusterQueue("cq-a").
						Cohort("bench-cohort").
						Annotation(kueue.PreferredAssignmentPlannerAnnotation, string(kueue.KubeSchedulerDeepIntegration)).
						Preemption(kueue.ClusterQueuePreemption{
							WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
							ReclaimWithinCohort: kueue.PreemptionPolicyAny,
						}).
						ResourceGroup(makeFlavorQuotaObj("tas-flavor", "50000", "500000Gi", "", "")).
						Obj(),
					*utiltestingapi.MakeClusterQueue("cq-b").
						Cohort("bench-cohort").
						Annotation(kueue.PreferredAssignmentPlannerAnnotation, string(kueue.KubeSchedulerDeepIntegration)).
						Preemption(kueue.ClusterQueuePreemption{
							WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
							ReclaimWithinCohort: kueue.PreemptionPolicyAny,
						}).
						ResourceGroup(makeFlavorQuotaObj("tas-flavor", "100", "1000Gi", "50000", "500000Gi")).
						Obj(),
				}
				lqs = []kueue.LocalQueue{
					*utiltestingapi.MakeLocalQueue("lq-a", "default").ClusterQueue("cq-a").Obj(),
					*utiltestingapi.MakeLocalQueue("lq-b", "default").ClusterQueue("cq-b").Obj(),
				}
				requestedWls = []*kueue.Workload{
					makeRequestedWl("requested-wl", "lq-a", "group-1", numRequestedPods, 10),
				}
			default:
				tasFlavors = []*kueue.ResourceFlavor{
					utiltestingapi.MakeResourceFlavor("tas-flavor").
						NodeLabel("tas-node", "true").
						TopologyName("tas-topology").
						Obj(),
				}
				cqWrapper := utiltestingapi.MakeClusterQueue("tas-main").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(makeFlavorQuotaObj("tas-flavor", "100000", "1000000Gi", "", ""))
				if tc.schedLibMode != schedLibBenchNone {
					cqWrapper.Annotation(kueue.PreferredAssignmentPlannerAnnotation, string(kueue.KubeSchedulerDeepIntegration))
				}
				cqs = []kueue.ClusterQueue{*cqWrapper.Obj()}
				lqs = []kueue.LocalQueue{
					*utiltestingapi.MakeLocalQueue("tas-main", "default").ClusterQueue("tas-main").Obj(),
				}
				reqPriority := int32(wlIdx + 100)
				if tc.schedLibMode == schedLibBenchDeepZeroCandidates {
					reqPriority = 10
					wantPreemptees = false
				}
				if tc.schedLibMode == schedLibBenchDeepLowVictimFrag {
					reqPriority = 1000
					wantExactIdx = 1
				}
				requestedWls = []*kueue.Workload{
					makeRequestedWl("requested-wl", "tas-main", "group-1", numRequestedPods, reqPriority),
				}
			}

			objs := []client.Object{
				utiltesting.MakeNamespaceWrapper("default").Obj(),
				tasTopology,
			}
			for i := range nodes {
				objs = append(objs, &nodes[i])
			}
			objs = append(objs, deviceObjs...)

			ctx, log := utiltesting.ContextWithLog(b)

			buildClient := func() client.Client {
				return utiltesting.NewClientBuilder(kueue.AddToScheme, corev1.AddToScheme).
					WithObjects(objs...).
					WithLists(
						&kueue.WorkloadList{Items: workloads},
						&kueue.LocalQueueList{Items: lqs},
						&kueue.ClusterQueueList{Items: cqs},
					).
					WithStatusSubresource(&kueue.Workload{}).
					WithInterceptorFuncs(interceptor.Funcs{
						SubResourceApply: func(ctx context.Context, client client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
							return nil // discard updates to speed up bench loop
						},
						SubResourcePatch: func(ctx context.Context, client client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
							return nil // discard updates to speed up bench loop
						},
					}).
					Build()
			}

			populateCache := func(cqCache *schdcache.Cache) {
				cqCache.AddOrUpdateTopology(log, tasTopology)
				for _, flv := range tasFlavors {
					cqCache.AddOrUpdateResourceFlavor(log, flv)
				}
				for i := range cqs {
					if err := cqCache.AddClusterQueue(ctx, &cqs[i]); err != nil {
						b.Fatalf("Failed to add ClusterQueue %s to cqCache: %v", cqs[i].Name, err)
					}
				}
				for i := range nodes {
					cqCache.TASCache().SyncNode(&nodes[i])
				}
				for _, pod := range runningPods {
					cqCache.TrackPod(ctx, pod)
					cqCache.TASCache().UpdateTASPodUsage(pod, log)
				}
				for _, pod := range unmanagedPods {
					cqCache.TrackPod(ctx, pod)
				}
				for i := range workloads {
					// Admitted workloads go to scheduling cache directly
					if !cqCache.AddOrUpdateWorkload(ctx, log, &workloads[i]) {
						b.Fatalf("Failed to add workload %s to cqCache", workloads[i].Name)
					}
				}
			}

			var (
				sharedClient client.Client
				sharedCache  *schdcache.Cache
			)
			if tc.schedLibMode != schedLibBenchNone {
				simFactory, err := was.NewWASSimulatorFactory(klog.NewContext(ctx, logr.Discard()), nil)
				if err != nil {
					b.Fatalf("Failed to initialize WAS simulator factory: %v", err)
				}
				sharedClient = buildClient()
				sharedCache = schdcache.New(
					sharedClient,
					schdcache.WithDeviceTaintRules(numDevices > 0),
					schdcache.WithSimulatorFactory(simFactory),
				)
				populateCache(sharedCache)

				warmupSnap, err := sharedCache.Snapshot(ctx)
				if err != nil {
					b.Fatalf("Warmup Snapshot() unexpected error: %v", err)
				}
				wantShallow := tc.schedLibMode == schedLibBenchMixed
				if (warmupSnap.ShallowSimulator != nil) != wantShallow {
					b.Fatalf("Warmup Snapshot().ShallowSimulator != nil is %t, want %t", warmupSnap.ShallowSimulator != nil, wantShallow)
				}
				if warmupSnap.DeepSimulator == nil {
					b.Fatal("Warmup Snapshot().DeepSimulator is nil, want non-nil")
				}
				b.Logf("[BENCH-SETUP] workloads=%d managedPods=%d unmanagedPods=%d totalRealPods=%d",
					len(workloads), len(runningPods), len(unmanagedPods), len(runningPods)+len(unmanagedPods))
			}

			b.ReportAllocs()
			for b.Loop() {
				for _, reqWl := range requestedWls {
					b.StopTimer()
					cl := sharedClient
					cqCache := sharedCache
					if cqCache == nil {
						cl = buildClient()
						cqCache = schdcache.New(cl, schdcache.WithDeviceTaintRules(numDevices > 0))
						populateCache(cqCache)
					}
					recorder := &utiltesting.EventRecorder{}
					expStore := preemptexpectations.New()
					qManager := qcache.NewManagerForUnitTests(cl, cqCache, qcache.WithPreemptionExpectations(expStore))
					qManager.SetDRAReconcileChannel(make(chan event.TypedGenericEvent[*kueue.Workload], 1))

					for i := range cqs {
						if err := qManager.AddClusterQueue(ctx, &cqs[i]); err != nil {
							b.Fatalf("Failed to add ClusterQueue %s to qManager: %v", cqs[i].Name, err)
						}
					}
					for i := range lqs {
						if err := qManager.AddLocalQueue(ctx, &lqs[i]); err != nil {
							b.Fatalf("Failed to add LocalQueue %s to qManager: %v", lqs[i].Name, err)
						}
					}

					scheduler := New(qManager, cqCache, cl, recorder, WithPreemptionExpectations(expStore))
					var wg sync.WaitGroup
					scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
						func() { wg.Add(1) },
						func() { wg.Done() },
					))

					if err := qManager.AddOrUpdateWorkload(ctx, log, reqWl.DeepCopy(), requestedOpts...); err != nil {
						b.Fatalf("Failed to add requested workload %s to qManager: %v", reqWl.Name, err)
					}

					b.StartTimer()
					scheduler.schedule(ctx)
					b.StopTimer()

					wg.Wait()

					preemptees := sets.New[int]()
					admitted := false
					for _, ev := range recorder.RecordedEvents {
						if ev.Reason == "Preempted" {
							parts := strings.Split(ev.Key.String(), "-")
							idx, err := strconv.Atoi(parts[len(parts)-1])
							if err != nil {
								b.Fatalf("Failed to parse workload index from event key %q: %v", ev.Key.String(), err)
							}
							preemptees.Insert(idx)
						}
						if ev.Reason == "QuotaReserved" || ev.Reason == "Admitted" {
							admitted = true
						}
					}
					if wantPreemptees {
						if preemptees.Len() == 0 {
							b.Fatalf("Expected at least one preemptee for %s to be recorded, but found none", reqWl.Name)
						}
						if wantExactIdx > 0 && (preemptees.Len() != 1 || !preemptees.Has(wantExactIdx)) {
							b.Fatalf("Expected exact preemptee [%d] for %s, got %v", wantExactIdx, reqWl.Name, sets.List(preemptees))
						}
					} else if preemptees.Len() != 0 || admitted {
						b.Fatalf("Expected 0 preemptees and no admission for %s, got preemptees=%v admitted=%t", reqWl.Name, sets.List(preemptees), admitted)
					}
					b.Logf("[BENCH-DEBUG] %s preempted workloads: %v", reqWl.Name, sets.List(preemptees))
					b.StartTimer()
				}
			}
		})
	}
}
