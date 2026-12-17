// Copyright The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package snapshot

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/google/go-cmp/cmp"
	v1 "k8s.io/api/core/v1"
	schedulingv1alpha3 "k8s.io/api/scheduling/v1alpha3"
	schedulingv1beta1 "k8s.io/api/scheduling/v1beta1"
	"k8s.io/apimachinery/pkg/runtime"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	fwk "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/features"
	schedulerapi "k8s.io/kubernetes/pkg/scheduler/apis/config"
	frameworkruntime "k8s.io/kubernetes/pkg/scheduler/framework/runtime"
	st "k8s.io/kubernetes/pkg/scheduler/testing"
	ft "sigs.k8s.io/scheduler-library/pkg/framework/testing"
	testutils "sigs.k8s.io/scheduler-library/pkg/upstreamsync/testutils"
)

const (
	staticScorePluginName     = "StaticScore"
	fixedPlacementsPluginName = "FixedPlacements"
)

// staticScorePlugin gives every node a fixed score, so that rankings neither tie nor depend on
// what runs on a node, and counts the nodes it scores and the pods it signs. It signs every pod,
// which keeps the profile batchable.
type staticScorePlugin struct {
	scoreByNode map[string]int64
	nodesScored atomic.Int32
	podsSigned  atomic.Int32
}

var (
	_ fwk.ScorePlugin = &staticScorePlugin{}
	_ fwk.SignPlugin  = &staticScorePlugin{}
)

func (pl *staticScorePlugin) Name() string { return staticScorePluginName }

func (pl *staticScorePlugin) Score(_ context.Context, _ fwk.CycleState, _ *v1.Pod, nodeInfo fwk.NodeInfo) (int64, *fwk.Status) {
	pl.nodesScored.Add(1)
	return pl.scoreByNode[nodeInfo.Node().Name], nil
}

func (pl *staticScorePlugin) ScoreExtensions() fwk.ScoreExtensions { return nil }

// SignPod signs every pod, as a Score plugin that can't sign keeps its whole profile from batching.
func (pl *staticScorePlugin) SignPod(context.Context, *v1.Pod) ([]fwk.SignFragment, *fwk.Status) {
	pl.podsSigned.Add(1)
	return nil, nil
}

type fixedPlacementsPlugin struct {
	placementNodeNames [][]string
}

var _ fwk.PlacementGeneratePlugin = &fixedPlacementsPlugin{}

func (pl *fixedPlacementsPlugin) Name() string { return fixedPlacementsPluginName }

func (pl *fixedPlacementsPlugin) GeneratePlacements(_ context.Context, _ fwk.PodGroupCycleState, _ fwk.PodGroupInfo, parentPlacement *fwk.Placement) (*fwk.GeneratePlacementsResult, *fwk.Status) {
	result := &fwk.GeneratePlacementsResult{}
	for i, names := range pl.placementNodeNames {
		placement := &fwk.Placement{Name: fmt.Sprintf("placement-%d", i)}
		for _, nodeInfo := range parentPlacement.Nodes {
			if slices.Contains(names, nodeInfo.Node().Name) {
				placement.Nodes = append(placement.Nodes, nodeInfo)
			}
		}
		result.Placements = append(result.Placements, placement)
	}
	return result, nil
}

func batchingTestNode(name, cpu string) *v1.Node {
	return st.MakeNode().Name(name).Capacity(map[v1.ResourceName]string{
		v1.ResourceCPU:    cpu,
		v1.ResourceMemory: "64Gi",
		v1.ResourcePods:   "110",
	}).Obj()
}

// TestScheduleWorkload_OpportunisticBatching runs every case with opportunistic batching off and
// on: batching may spare Score calls, but must not change any decision. In each case, a ranking
// reused across the boundary the case is named after would send a pod to a worse node.
func TestScheduleWorkload_OpportunisticBatching(t *testing.T) {
	type schedulingOutcome struct {
		Code                 fwk.Code
		WaitingForPreemption bool
		Victims              []string
		SelectedNodeByPod    map[string]string
	}
	type schedulingCall func(t *testing.T, cs *ClusterSnapshot) schedulingOutcome
	scheduleWorkload := func(opts ScheduleWorkloadOptions, pods ...*v1.Pod) schedulingCall {
		return func(t *testing.T, cs *ClusterSnapshot) schedulingOutcome {
			result := cs.ScheduleWorkload(t.Context(), pods, opts)
			got := schedulingOutcome{
				Code:                 result.Status.Code(),
				WaitingForPreemption: result.WaitingForPreemption,
				Victims:              victimNames(result.PreemptionVictims),
				SelectedNodeByPod:    make(map[string]string, len(result.PodResults)),
			}
			for _, res := range result.PodResults {
				got.SelectedNodeByPod[res.Pod.Name] = res.SelectedNodeName
			}
			return got
		}
	}
	schedulePods := func(nodeNames []string, pods ...*v1.Pod) schedulingCall {
		return func(t *testing.T, cs *ClusterSnapshot) schedulingOutcome {
			placement, err := cs.MakePlacement(nodeNames)
			if err != nil {
				t.Fatalf("MakePlacement failed: %v", err)
			}
			results, err := cs.SchedulePods(t.Context(), pods, placement, SchedulePodsOptions{})
			if err != nil {
				t.Fatalf("SchedulePods failed: %v", err)
			}
			got := schedulingOutcome{Code: fwk.Success, SelectedNodeByPod: make(map[string]string, len(results))}
			for _, res := range results {
				if !res.Status.IsSuccess() {
					got.Code = res.Status.Code()
				}
				got.SelectedNodeByPod[res.Pod.Name] = res.SelectedNodeName
			}
			return got
		}
	}
	dryRun := func() ScheduleWorkloadOptions { return NewScheduleWorkloadOptions(true) }

	sixNodes := []*v1.Node{
		batchingTestNode("node-0", "4"),
		batchingTestNode("node-1", "4"),
		batchingTestNode("node-2", "4"),
		batchingTestNode("node-3", "4"),
		batchingTestNode("node-4", "4"),
		batchingTestNode("node-5", "4"),
	}
	sixNodesOneLarge := slices.Clone(sixNodes)
	sixNodesOneLarge[5] = batchingTestNode("node-5", "16")
	increasingScores := map[string]int64{"node-0": 10, "node-1": 20, "node-2": 30, "node-3": 40, "node-4": 50, "node-5": 60}

	tests := []struct {
		name                       string
		nodes                      []*v1.Node
		scores                     map[string]int64
		placements                 [][]string
		gangMinCount               int32
		customPodGroups            func() ([]*schedulingv1beta1.PodGroup, []*schedulingv1alpha3.CompositePodGroup)
		setup                      func() (existingPods []*v1.Pod, calls []schedulingCall)
		want                       []schedulingOutcome
		wantNodesScoredByBatching  map[bool]int32
		wantNoScoringSaved         bool
		wantPodsSignedWithBatching int32
	}{
		{
			name:         "reuses the ranking within a call",
			nodes:        sixNodes,
			scores:       increasingScores,
			gangMinCount: 4,
			setup: func() ([]*v1.Pod, []schedulingCall) {
				return nil, []schedulingCall{scheduleWorkload(dryRun(),
					testutils.MakePod("p1", "gang", "3"),
					testutils.MakePod("p2", "gang", "3"),
					testutils.MakePod("p3", "gang", "3"),
					testutils.MakePod("p4", "gang", "3"),
				)}
			},
			want: []schedulingOutcome{{
				Code:              fwk.Success,
				SelectedNodeByPod: map[string]string{"p1": "node-5", "p2": "node-4", "p3": "node-3", "p4": "node-2"},
			}},
			wantNodesScoredByBatching: map[bool]int32{false: 6 + 5 + 4 + 3, true: 6},
		},
		{
			name:         "starts over in every call",
			nodes:        sixNodes,
			scores:       increasingScores,
			gangMinCount: 2,
			setup: func() ([]*v1.Pod, []schedulingCall) {
				return nil, []schedulingCall{
					scheduleWorkload(dryRun(), testutils.MakePod("p1", "gang", "3"), testutils.MakePod("p2", "gang", "3")),
					scheduleWorkload(dryRun(), testutils.MakePod("q1", "gang", "3"), testutils.MakePod("q2", "gang", "3")),
				}
			},
			want: []schedulingOutcome{
				{Code: fwk.Success, SelectedNodeByPod: map[string]string{"p1": "node-5", "p2": "node-4"}},
				{Code: fwk.Success, SelectedNodeByPod: map[string]string{"q1": "node-5", "q2": "node-4"}},
			},
			wantNodesScoredByBatching: map[bool]int32{false: 2 * (6 + 5), true: 2 * 6},
		},
		{
			name:         "starts over after SchedulePods",
			nodes:        sixNodes,
			scores:       increasingScores,
			gangMinCount: 2,
			setup: func() ([]*v1.Pod, []schedulingCall) {
				return nil, []schedulingCall{
					scheduleWorkload(dryRun(), testutils.MakePod("p1", "gang", "3"), testutils.MakePod("p2", "gang", "3")),
					schedulePods([]string{"node-3"}, testutils.MakePod("x", "", "3")),
					scheduleWorkload(dryRun(), testutils.MakePod("q1", "gang", "3"), testutils.MakePod("q2", "gang", "3")),
				}
			},
			want: []schedulingOutcome{
				{Code: fwk.Success, SelectedNodeByPod: map[string]string{"p1": "node-5", "p2": "node-4"}},
				{Code: fwk.Success, SelectedNodeByPod: map[string]string{"x": "node-3"}},
				{Code: fwk.Success, SelectedNodeByPod: map[string]string{"q1": "node-5", "q2": "node-4"}},
			},
			wantNodesScoredByBatching:  map[bool]int32{false: (6 + 5) + 0 + (5 + 4), true: 6 + 0 + 5},
			wantPodsSignedWithBatching: 2 + 1 + 2,
		},
		{
			name:         "starts over before the second pass",
			nodes:        sixNodesOneLarge,
			scores:       increasingScores,
			gangMinCount: 3,
			setup: func() ([]*v1.Pod, []schedulingCall) {
				opts := dryRun()
				opts.CommittedVictims = []PreemptionVictim{
					&testVictim{name: "committed", pods: []*v1.Pod{makeScheduledTestPod("committed", "node-5", "", "2")}},
				}
				return nil, []schedulingCall{scheduleWorkload(opts,
					testutils.MakePod("a1", "gang", "3"),
					testutils.MakePod("a2", "gang", "3"),
					testutils.MakePod("b", "gang", "6"),
				)}
			},
			want: []schedulingOutcome{{
				Code:                 fwk.Unschedulable,
				WaitingForPreemption: true,
				SelectedNodeByPod:    map[string]string{"a1": "node-5", "a2": "node-5", "b": "node-5"},
			}},
		},
		{
			name:  "starts over in every placement",
			nodes: sixNodesOneLarge,
			scores: map[string]int64{
				"node-0": 10, "node-1": 20, "node-2": 80, "node-3": 90, "node-4": 50, "node-5": 100,
			},
			placements: [][]string{
				{"node-0", "node-1", "node-2", "node-3"},
				{"node-2", "node-3", "node-4", "node-5"},
			},
			gangMinCount: 3,
			setup: func() ([]*v1.Pod, []schedulingCall) {
				return nil, []schedulingCall{scheduleWorkload(dryRun(),
					testutils.MakePod("a1", "gang", "1"),
					testutils.MakePod("a2", "gang", "1"),
					testutils.MakePod("b", "gang", "6"),
				)}
			},
			want: []schedulingOutcome{{
				Code:              fwk.Success,
				SelectedNodeByPod: map[string]string{"a1": "node-5", "a2": "node-5", "b": "node-5"},
			}},
			// Every pod is tried in both placements, but signed once.
			wantPodsSignedWithBatching: 3,
		},
		{
			name:   "starts over after undoing a failed child group",
			nodes:  sixNodes,
			scores: increasingScores,
			customPodGroups: func() ([]*schedulingv1beta1.PodGroup, []*schedulingv1alpha3.CompositePodGroup) {
				children := []*schedulingv1beta1.PodGroup{
					testutils.MakeGangPodGroup("a", "parent", 3),
					testutils.MakeBasicPodGroup("b", "parent"),
				}
				parent := testutils.MakeBasicCompositePodGroup("parent", "")
				return children, []*schedulingv1alpha3.CompositePodGroup{parent}
			},
			setup: func() ([]*v1.Pod, []schedulingCall) {
				// Children are tried in name order: a fails on a3 and is undone before b1 is tried.
				return nil, []schedulingCall{scheduleWorkload(dryRun(),
					testutils.MakePod("a1", "a", "3"),
					testutils.MakePod("a2", "a", "3"),
					testutils.MakePod("a3", "a", "6"),
					testutils.MakePod("b1", "b", "3"),
				)}
			},
			want: []schedulingOutcome{{
				Code:              fwk.Success,
				SelectedNodeByPod: map[string]string{"b1": "node-5"},
			}},
			wantNodesScoredByBatching: map[bool]int32{false: 6 + 5 + 0 + 6, true: 6 + 0 + 0 + 6},
		},
		{
			name: "doesn't reuse pass 1's ranking in the preemption search",
			nodes: []*v1.Node{
				batchingTestNode("node-0", "4"),
				batchingTestNode("node-1", "4"),
				batchingTestNode("node-2", "8"),
				batchingTestNode("node-3", "8"),
			},
			scores:       increasingScores,
			gangMinCount: 3,
			setup: func() ([]*v1.Pod, []schedulingCall) {
				v := makeScheduledTestPod("v", "node-3", "", "8")
				u := makeScheduledTestPod("u", "node-2", "", "8")
				opts := dryRun()
				opts.PotentialVictims = slices.Values([]PreemptionVictim{
					&testVictim{name: "v", pods: []*v1.Pod{v}},
					&testVictim{name: "u", pods: []*v1.Pod{u}},
				})
				return []*v1.Pod{v, u}, []schedulingCall{scheduleWorkload(opts,
					testutils.MakePod("a1", "gang", "2"),
					testutils.MakePod("a2", "gang", "2"),
					testutils.MakePod("b", "gang", "6"),
				)}
			},
			want: []schedulingOutcome{{
				Code:                 fwk.Unschedulable,
				WaitingForPreemption: true,
				Victims:              []string{"v", "u"},
				SelectedNodeByPod:    map[string]string{"a1": "node-3", "a2": "node-3", "b": "node-2"},
			}},
			// Only pass 1 batches: there, a2 rescores node-1 instead of scoring both small nodes.
			wantNodesScoredByBatching: map[bool]int32{false: 26, true: 25},
		},
		{
			name:         "doesn't batch the preemption search",
			nodes:        sixNodes[:4],
			scores:       increasingScores,
			gangMinCount: 2,
			setup: func() ([]*v1.Pod, []schedulingCall) {
				var running []*v1.Pod
				var victims []PreemptionVictim
				for i := range 4 {
					pod := makeScheduledTestPod(fmt.Sprintf("v%d", i), fmt.Sprintf("node-%d", i), "", "2")
					running = append(running, pod)
					victims = append(victims, &testVictim{name: pod.Name, pods: []*v1.Pod{pod}})
				}
				opts := dryRun()
				opts.PotentialVictims = slices.Values(victims)
				// The filter needs three victims gone, so none of them can be reprieved.
				opts.PreemptionFilter = newCPUPreemptionFilter(0, 6)
				return running, []schedulingCall{
					scheduleWorkload(opts, testutils.MakePod("w1", "gang", "3"), testutils.MakePod("w2", "gang", "3")),
				}
			},
			want: []schedulingOutcome{{
				Code:                 fwk.Unschedulable,
				WaitingForPreemption: true,
				Victims:              []string{"v0", "v1", "v2"},
				SelectedNodeByPod:    map[string]string{"w1": "node-2", "w2": "node-1"},
			}},
			wantNoScoringSaved: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			outcomes := make(map[bool][]schedulingOutcome)
			nodesScored := make(map[bool]int32)
			var podsSigned int32
			for _, batching := range []bool{false, true} {
				t.Run(fmt.Sprintf("batching=%t", batching), func(t *testing.T) {
					featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.OpportunisticBatching, batching)
					scorer := &staticScorePlugin{scoreByNode: tc.scores}
					registry := frameworkruntime.Registry{
						staticScorePluginName: func(context.Context, runtime.Object, fwk.Handle) (fwk.Plugin, error) {
							return scorer, nil
						},
					}
					if tc.placements != nil {
						registry[fixedPlacementsPluginName] = func(context.Context, runtime.Object, fwk.Handle) (fwk.Plugin, error) {
							return &fixedPlacementsPlugin{placementNodeNames: tc.placements}, nil
						}
					}
					existingPods, calls := tc.setup()
					podGroups := []*schedulingv1beta1.PodGroup{testutils.MakeGangPodGroup("gang", "", tc.gangMinCount)}
					var compositePodGroups []*schedulingv1alpha3.CompositePodGroup
					if tc.customPodGroups != nil {
						podGroups, compositePodGroups = tc.customPodGroups()
					}
					profiles, snap, err := ft.SetupSnapshotTestWithPodGroups(t.Context(), t, existingPods, tc.nodes,
						podGroups, compositePodGroups,
						ft.WithOutOfTreeRegistry(registry),
						ft.WithProfileModifier(func(prof *schedulerapi.KubeSchedulerProfile) {
							prof.Plugins.Score.Enabled = []schedulerapi.Plugin{{Name: staticScorePluginName, Weight: 1}}
							if tc.placements != nil {
								prof.Plugins.PlacementGenerate.Enabled = []schedulerapi.Plugin{{Name: fixedPlacementsPluginName}}
							}
						}),
					)
					if err != nil {
						t.Fatalf("SetupSnapshotTestWithPodGroups failed: %v", err)
					}

					cs := New(snap, profiles, 0)
					for _, makeCall := range calls {
						outcomes[batching] = append(outcomes[batching], makeCall(t, cs))
					}
					nodesScored[batching] = scorer.nodesScored.Load()
					if batching {
						podsSigned = scorer.podsSigned.Load()
					}
				})
			}

			if diff := cmp.Diff(tc.want, outcomes[false]); diff != "" {
				t.Errorf("Unexpected decisions without batching (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(outcomes[false], outcomes[true]); diff != "" {
				t.Errorf("Batching changed the decisions (-off +on):\n%s", diff)
			}
			if tc.wantNodesScoredByBatching != nil {
				if diff := cmp.Diff(tc.wantNodesScoredByBatching, nodesScored); diff != "" {
					t.Errorf("Unexpected number of nodes scored, by batching (-want +got):\n%s", diff)
				}
			}
			if tc.wantNoScoringSaved && nodesScored[true] != nodesScored[false] {
				t.Errorf("Nodes scored = %d with batching, want %d as without it", nodesScored[true], nodesScored[false])
			}
			if tc.wantPodsSignedWithBatching != 0 && podsSigned != tc.wantPodsSignedWithBatching {
				t.Errorf("Pods signed with batching = %d, want %d", podsSigned, tc.wantPodsSignedWithBatching)
			}
		})
	}
}

func TestCurrentBatchCycle(t *testing.T) {
	nodes := []*v1.Node{batchingTestNode("node-0", "4"), batchingTestNode("node-1", "4")}
	profiles, snap, err := ft.SetupSnapshotTestWithPodGroups(t.Context(), t, nil, nodes, nil, nil)
	if err != nil {
		t.Fatalf("SetupSnapshotTestWithPodGroups failed: %v", err)
	}
	cs := New(snap, profiles, 0)
	placement, err := cs.MakePlacement([]string{"node-0"})
	if err != nil {
		t.Fatalf("MakePlacement failed: %v", err)
	}
	assumePlacement := func(p *fwk.Placement) {
		if err := snap.AssumePlacement(p); err != nil {
			t.Fatalf("AssumePlacement failed: %v", err)
		}
	}

	first := cs.currentBatchCycle()
	steps := []struct {
		name   string
		change func()
		want   int64
	}{
		{name: "nothing changed", change: func() {}, want: first},
		{name: "new cycle", change: cs.newBatchCycle, want: first + 2},
		{name: "placement assumed", change: func() { assumePlacement(placement) }, want: first + 4},
		{name: "same placement", change: func() {}, want: first + 4},
		{name: "another placement over the same nodes", change: func() {
			other, err := cs.MakePlacement([]string{"node-0"})
			if err != nil {
				t.Fatalf("MakePlacement failed: %v", err)
			}
			assumePlacement(other)
		}, want: first + 6},
		{name: "placement forgotten", change: snap.ForgetPlacement, want: first + 8},
	}
	for _, step := range steps {
		step.change()
		if got := cs.currentBatchCycle(); got != step.want {
			t.Fatalf("After %s: currentBatchCycle() = %d, want %d", step.name, got, step.want)
		}
	}
}

func TestSchedulePodsBatchCycle(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.OpportunisticBatching, true)
	nodes := []*v1.Node{
		batchingTestNode("node-0", "4"),
		batchingTestNode("node-1", "4"),
		batchingTestNode("node-2", "4"),
	}
	profiles, snap, err := ft.SetupSnapshotTestWithPodGroups(t.Context(), t, nil, nodes, nil, nil)
	if err != nil {
		t.Fatalf("SetupSnapshotTestWithPodGroups failed: %v", err)
	}
	cs := New(snap, profiles, 0)
	// Not every node: a placement holding every node reads as no placement.
	placement, err := cs.MakePlacement([]string{"node-0", "node-1"})
	if err != nil {
		t.Fatalf("MakePlacement failed: %v", err)
	}
	pods := []*v1.Pod{
		testutils.MakePod("p1", "", "1"),
		testutils.MakePod("p2", "", "1"),
		testutils.MakePod("p3", "", "1"),
	}

	before := cs.batchCycle
	opts := SchedulePodsOptions{CommonSchedulingOptions: CommonSchedulingOptions{DryRun: true}}
	if _, err := cs.SchedulePods(t.Context(), pods, placement, opts); err != nil {
		t.Fatalf("SchedulePods failed: %v", err)
	}
	// 2 for the new call, 2 for the placement it assumes, then 1 per pod.
	if got, want := cs.batchCycle, before+2+2+int64(len(pods)); got != want {
		t.Errorf("batchCycle after SchedulePods = %d, want %d", got, want)
	}
}
