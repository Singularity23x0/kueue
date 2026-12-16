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
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
)

type fakeClusterState struct {
	pods      map[client.ObjectKey]*corev1.Pod
	syncCalls int
	delCalls  int
	syncErr   error
	deleteErr error
}

var _ simulator.ClusterState = (*fakeClusterState)(nil)

func newFakeClusterState() *fakeClusterState {
	return &fakeClusterState{
		pods: make(map[client.ObjectKey]*corev1.Pod),
	}
}

func (f *fakeClusterState) NewSimulator(context.Context, ...simulator.Option) (simulator.SchedulerSimulator, error) {
	return nil, nil
}

func (f *fakeClusterState) SyncPods(_ context.Context, pods ...*corev1.Pod) error {
	f.syncCalls++
	if f.syncErr != nil {
		return f.syncErr
	}
	for _, p := range pods {
		f.pods[client.ObjectKeyFromObject(p)] = p.DeepCopy()
	}
	return nil
}

func (f *fakeClusterState) DeletePods(_ context.Context, keys ...client.ObjectKey) error {
	f.delCalls++
	if f.deleteErr != nil {
		return f.deleteErr
	}
	for _, k := range keys {
		delete(f.pods, k)
	}
	return nil
}

func (f *fakeClusterState) SyncNodes(context.Context, ...*corev1.Node) error {
	return nil
}

func (f *fakeClusterState) DeleteNodes(context.Context, ...string) error {
	return nil
}

func TestCacheTrackPod(t *testing.T) {
	pod := testingpod.MakePod("pod-a", "default").
		UID("uid-a").
		NodeName("node-a").
		Annotation(kueue.WorkloadAnnotation, "wl-1").
		Request(corev1.ResourceCPU, "1").
		Obj()
	podUpdated := testingpod.MakePod("pod-a", "default").
		UID("uid-a").
		NodeName("node-b").
		Annotation(kueue.WorkloadAnnotation, "wl-1").
		Request(corev1.ResourceCPU, "2").
		Obj()
	podKey := client.ObjectKeyFromObject(pod)

	cases := map[string]struct {
		schedLibEnabled   bool
		withClusterState  bool
		seedPod           *corev1.Pod
		trackPod          *corev1.Pod
		syncErr           error
		wantErr           bool
		wantSyncPodsCalls int
		wantPodInTracker  *corev1.Pod
		wantPodInCS       *corev1.Pod
	}{
		"SchedulerLibraryIntegration enabled with ClusterState adds pod to both ClusterState and PodTracker": {
			schedLibEnabled:   true,
			withClusterState:  true,
			trackPod:          pod,
			wantSyncPodsCalls: 1,
			wantPodInTracker:  pod,
			wantPodInCS:       pod,
		},
		"SchedulerLibraryIntegration enabled with ClusterState updates existing pod in both ClusterState and PodTracker": {
			schedLibEnabled:   true,
			withClusterState:  true,
			seedPod:           pod,
			trackPod:          podUpdated,
			wantSyncPodsCalls: 1,
			wantPodInTracker:  podUpdated,
			wantPodInCS:       podUpdated,
		},
		"SchedulerLibraryIntegration disabled skips ClusterState and tracks in PodTracker": {
			schedLibEnabled:   false,
			withClusterState:  true,
			trackPod:          pod,
			wantSyncPodsCalls: 0,
			wantPodInTracker:  pod,
			wantPodInCS:       nil,
		},
		"SchedulerLibraryIntegration enabled with nil ClusterState tracks in PodTracker without error": {
			schedLibEnabled:  true,
			withClusterState: false,
			trackPod:         pod,
			wantPodInTracker: pod,
		},
		"SyncPods error on new pod prevents PodTracker mutation": {
			schedLibEnabled:   true,
			withClusterState:  true,
			trackPod:          pod,
			syncErr:           errors.New("sync failed"),
			wantErr:           true,
			wantSyncPodsCalls: 1,
			wantPodInTracker:  nil,
			wantPodInCS:       nil,
		},
		"SyncPods error on update preserves previous pod in PodTracker and ClusterState": {
			schedLibEnabled:   true,
			withClusterState:  true,
			seedPod:           pod,
			trackPod:          podUpdated,
			syncErr:           errors.New("sync failed"),
			wantErr:           true,
			wantSyncPodsCalls: 1,
			wantPodInTracker:  pod,
			wantPodInCS:       pod,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, tc.schedLibEnabled)
			ctx := t.Context()

			var fakeCS *fakeClusterState
			var opts []Option
			if tc.withClusterState {
				fakeCS = newFakeClusterState()
				opts = append(opts, WithClusterState(fakeCS))
			}
			cache := New(utiltesting.NewFakeClient(), opts...)

			if tc.seedPod != nil {
				if err := cache.TrackPod(ctx, tc.seedPod); err != nil {
					t.Fatalf("TrackPod(seed) unexpected error: %v", err)
				}
				if fakeCS != nil {
					fakeCS.syncCalls = 0
				}
			}
			if fakeCS != nil {
				fakeCS.syncErr = tc.syncErr
			}

			err := cache.TrackPod(ctx, tc.trackPod)
			if tc.wantErr && err == nil {
				t.Fatal("TrackPod() expected error, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("TrackPod() unexpected error: %v", err)
			}

			tracked := cache.podTracker.Pods()
			if tc.wantPodInTracker != nil {
				if diff := cmp.Diff([]*corev1.Pod{tc.wantPodInTracker}, tracked); diff != "" {
					t.Errorf("podTracker.Pods() mismatch (-want +got):\n%s", diff)
				}
			} else if len(tracked) != 0 {
				t.Errorf("podTracker.Pods() = %v, want empty", tracked)
			}

			if fakeCS != nil {
				if fakeCS.syncCalls != tc.wantSyncPodsCalls {
					t.Errorf("clusterState.SyncPods calls = %d, want %d", fakeCS.syncCalls, tc.wantSyncPodsCalls)
				}
				gotPod, exists := fakeCS.pods[podKey]
				if tc.wantPodInCS != nil {
					if !exists {
						t.Errorf("clusterState missing expected pod %s", podKey)
					} else if diff := cmp.Diff(tc.wantPodInCS, gotPod); diff != "" {
						t.Errorf("clusterState pod mismatch (-want +got):\n%s", diff)
					}
				} else if exists {
					t.Errorf("clusterState unexpectedly contains pod %s", podKey)
				}
			}
		})
	}
}

func TestCacheUntrackPod(t *testing.T) {
	pod := testingpod.MakePod("pod-a", "default").
		UID("uid-a").
		NodeName("node-a").
		Annotation(kueue.WorkloadAnnotation, "wl-1").
		Obj()
	podKey := client.ObjectKeyFromObject(pod)

	cases := map[string]struct {
		schedLibEnabled     bool
		withClusterState    bool
		seedPod             bool
		deleteErr           error
		wantErr             bool
		wantRemovedNode     string
		wantDeletePodsCalls int
		wantInPodTracker    bool
		wantInCS            bool
	}{
		"SchedulerLibraryIntegration enabled with ClusterState removes from both ClusterState and PodTracker": {
			schedLibEnabled:     true,
			withClusterState:    true,
			seedPod:             true,
			wantRemovedNode:     "node-a",
			wantDeletePodsCalls: 1,
			wantInPodTracker:    false,
			wantInCS:            false,
		},
		"SchedulerLibraryIntegration disabled skips ClusterState and untracks from PodTracker": {
			schedLibEnabled:     false,
			withClusterState:    true,
			seedPod:             true,
			wantRemovedNode:     "node-a",
			wantDeletePodsCalls: 0,
			wantInPodTracker:    false,
			wantInCS:            false,
		},
		"SchedulerLibraryIntegration enabled with nil ClusterState untracks from PodTracker without error": {
			schedLibEnabled:  true,
			withClusterState: false,
			seedPod:          true,
			wantRemovedNode:  "node-a",
			wantInPodTracker: false,
		},
		"DeletePods error preserves pod in PodTracker and ClusterState": {
			schedLibEnabled:     true,
			withClusterState:    true,
			seedPod:             true,
			deleteErr:           errors.New("delete failed"),
			wantErr:             true,
			wantRemovedNode:     "",
			wantDeletePodsCalls: 1,
			wantInPodTracker:    true,
			wantInCS:            true,
		},
		"untrack missing key invokes DeletePods when SchedulerLibraryIntegration enabled": {
			schedLibEnabled:     true,
			withClusterState:    true,
			seedPod:             false,
			wantRemovedNode:     "",
			wantDeletePodsCalls: 1,
			wantInPodTracker:    false,
			wantInCS:            false,
		},
		"untrack missing key skips DeletePods when SchedulerLibraryIntegration disabled": {
			schedLibEnabled:     false,
			withClusterState:    true,
			seedPod:             false,
			wantRemovedNode:     "",
			wantDeletePodsCalls: 0,
			wantInPodTracker:    false,
			wantInCS:            false,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, tc.schedLibEnabled)
			ctx := t.Context()

			var fakeCS *fakeClusterState
			var opts []Option
			if tc.withClusterState {
				fakeCS = newFakeClusterState()
				opts = append(opts, WithClusterState(fakeCS))
			}
			cache := New(utiltesting.NewFakeClient(), opts...)

			if tc.seedPod {
				if err := cache.TrackPod(ctx, pod); err != nil {
					t.Fatalf("TrackPod(seed) unexpected error: %v", err)
				}
			}
			if fakeCS != nil {
				fakeCS.deleteErr = tc.deleteErr
			}

			removedNode, err := cache.UntrackPod(ctx, podKey)
			if tc.wantErr && err == nil {
				t.Fatal("UntrackPod() expected error, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("UntrackPod() unexpected error: %v", err)
			}
			if removedNode != tc.wantRemovedNode {
				t.Errorf("UntrackPod() removedNode = %q, want %q", removedNode, tc.wantRemovedNode)
			}

			tracked := cache.podTracker.Pods()
			if tc.wantInPodTracker {
				if diff := cmp.Diff([]*corev1.Pod{pod}, tracked); diff != "" {
					t.Errorf("podTracker.Pods() mismatch (-want +got):\n%s", diff)
				}
			} else if len(tracked) != 0 {
				t.Errorf("podTracker.Pods() = %v, want empty", tracked)
			}

			if fakeCS != nil {
				if fakeCS.delCalls != tc.wantDeletePodsCalls {
					t.Errorf("clusterState.DeletePods calls = %d, want %d", fakeCS.delCalls, tc.wantDeletePodsCalls)
				}
				_, exists := fakeCS.pods[podKey]
				if exists != tc.wantInCS {
					t.Errorf("clusterState has pod = %t, want %t", exists, tc.wantInCS)
				}
			}
		})
	}
}
