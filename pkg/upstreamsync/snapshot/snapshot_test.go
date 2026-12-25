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
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	v1 "k8s.io/api/core/v1"
	schedulingv1beta1 "k8s.io/api/scheduling/v1beta1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	fwk "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/features"
	schedulerapi "k8s.io/kubernetes/pkg/scheduler/apis/config"
	"k8s.io/kubernetes/pkg/scheduler/backend/cache"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/defaultbinder"
	plfeature "k8s.io/kubernetes/pkg/scheduler/framework/plugins/feature"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/noderesources"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/queuesort"
	frameworkruntime "k8s.io/kubernetes/pkg/scheduler/framework/runtime"
	"k8s.io/kubernetes/pkg/scheduler/profile"
	st "k8s.io/kubernetes/pkg/scheduler/testing"
	tf "k8s.io/kubernetes/pkg/scheduler/testing/framework"
	"k8s.io/utils/ptr"
	slframework "sigs.k8s.io/scheduler-library/pkg/framework"
	ft "sigs.k8s.io/scheduler-library/pkg/framework/testing"
	"sigs.k8s.io/scheduler-library/pkg/upstreamsync"
	testutils "sigs.k8s.io/scheduler-library/pkg/upstreamsync/testutils"
)

type stepContext struct {
	ctx     context.Context
	cs      *ClusterSnapshot
	snap    *cache.Snapshot
	pods    map[string]*v1.Pod
	handles map[string]*Unpreemption
}

type stepFn func(t *testing.T, sc *stepContext)

func preempt(handleKey string, podNames ...string) stepFn {
	return func(t *testing.T, sc *stepContext) {
		t.Helper()
		var pods []*v1.Pod
		for _, name := range podNames {
			p, ok := sc.pods[name]
			if !ok {
				t.Fatalf("preempt: pod %q not found in stepContext", name)
			}
			pods = append(pods, p)
		}
		handle, err := sc.cs.PreemptPods(sc.ctx, pods)
		if err != nil {
			t.Fatalf("PreemptPods(%v) unexpected error: %v", podNames, err)
		}
		sc.handles[handleKey] = handle
	}
}

func preemptErr(wantErr string, podNames ...string) stepFn {
	return func(t *testing.T, sc *stepContext) {
		t.Helper()
		var pods []*v1.Pod
		for _, name := range podNames {
			p, ok := sc.pods[name]
			if !ok {
				t.Fatalf("preemptErr: pod %q not found in stepContext", name)
			}
			pods = append(pods, p)
		}
		_, err := sc.cs.PreemptPods(sc.ctx, pods)
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Fatalf("PreemptPods(%v) expected error containing %q, got: %v", podNames, wantErr, err)
		}
	}
}

func unpreempt(handleKey string) stepFn {
	return func(t *testing.T, sc *stepContext) {
		t.Helper()
		handle := sc.handles[handleKey]
		_, err := sc.cs.Unpreempt(handle)
		if err != nil {
			t.Fatalf("Unpreempt(%q) unexpected error: %v", handleKey, err)
		}
	}
}

func unpreemptErr(handleKey string, wantErr string) stepFn {
	return func(t *testing.T, sc *stepContext) {
		t.Helper()
		var handle *Unpreemption
		if handleKey != "nil" {
			handle = sc.handles[handleKey]
		}
		_, err := sc.cs.Unpreempt(handle)
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Fatalf("Unpreempt(%q) expected error containing %q, got: %v", handleKey, wantErr, err)
		}
	}
}

func schedule(podNames []string, candidateNodes []string, opts SchedulePodsOptions) stepFn {
	return func(t *testing.T, sc *stepContext) {
		t.Helper()
		var pods []*v1.Pod
		for _, name := range podNames {
			p, ok := sc.pods[name]
			if !ok {
				t.Fatalf("schedule: pod %q not found in stepContext", name)
			}
			pods = append(pods, p)
		}
		placement, err := sc.cs.MakePlacement(candidateNodes)
		if err != nil {
			t.Fatalf("schedule: MakePlacement failed: %v", err)
		}
		_, err = sc.cs.SchedulePods(sc.ctx, pods, placement, opts)
		if err != nil {
			t.Fatalf("SchedulePods(%v) unexpected error: %v", podNames, err)
		}
	}
}

func scheduleWorkload(podNames []string, opts ScheduleWorkloadOptions, wantSuccess bool) stepFn {
	return func(t *testing.T, sc *stepContext) {
		t.Helper()
		var pods []*v1.Pod
		for _, name := range podNames {
			p, ok := sc.pods[name]
			if !ok {
				t.Fatalf("scheduleWorkload: pod %q not found in stepContext", name)
			}
			pods = append(pods, p)
		}
		result := sc.cs.ScheduleWorkload(sc.ctx, pods, opts)
		if wantSuccess {
			if !result.Status.IsSuccess() {
				t.Fatalf("ScheduleWorkload(%v) unexpected workload failure status: %v", podNames, result.Status)
			}
			for i, podRes := range result.PodResults {
				if !podRes.Status.IsSuccess() {
					t.Fatalf("ScheduleWorkload(%v) podResult[%d] unexpected failure status: %v", podNames, i, podRes.Status)
				}
			}
		} else if len(result.PodResults) > 0 && result.Status.IsSuccess() {
			t.Fatalf("ScheduleWorkload(%v) expected failure status, but workload succeeded: %+v", podNames, result)
		}
	}
}

func canSchedule(podName string, candidateNodes []string) stepFn {
	return func(t *testing.T, sc *stepContext) {
		t.Helper()
		p, ok := sc.pods[podName]
		if !ok {
			t.Fatalf("canSchedule: pod %q not found in stepContext", podName)
		}
		placement, err := sc.cs.MakePlacement(candidateNodes)
		if err != nil {
			t.Fatalf("canSchedule: MakePlacement failed: %v", err)
		}
		_, err = sc.cs.CanSchedulePod(sc.ctx, p, placement)
		if err != nil {
			t.Fatalf("CanSchedulePod(%q) unexpected error: %v", podName, err)
		}
	}
}

func verifySnapshot(expected map[string]sets.Set[string]) stepFn {
	return func(t *testing.T, sc *stepContext) {
		t.Helper()
		ft.VerifySnapshot(t, sc.snap, expected)
	}
}

func inTransaction(result TransactionResult, steps ...stepFn) stepFn {
	return func(t *testing.T, sc *stepContext) {
		t.Helper()
		err := sc.cs.Transaction(sc.ctx, func() (TransactionResult, error) {
			for _, step := range steps {
				step(t, sc)
			}
			return result, nil
		})
		if err != nil {
			t.Fatalf("Transaction failed unexpectedly: %v", err)
		}
	}
}

func inTransactionReturnErr(wantErr string, steps ...stepFn) stepFn {
	return func(t *testing.T, sc *stepContext) {
		t.Helper()
		err := sc.cs.Transaction(sc.ctx, func() (TransactionResult, error) {
			for _, step := range steps {
				step(t, sc)
			}
			return Commit, fmt.Errorf("%s", wantErr)
		})
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Fatalf("Transaction expected error containing %q, got: %v", wantErr, err)
		}
	}
}

func expectNestedTxErr() stepFn {
	return func(t *testing.T, sc *stepContext) {
		t.Helper()
		err := sc.cs.Transaction(sc.ctx, func() (TransactionResult, error) {
			return Commit, nil
		})
		wantErr := "a transaction is already in progress"
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Fatalf("Nested transaction expected error containing %q, got: %v", wantErr, err)
		}
	}
}

func resetMutations() stepFn {
	return func(t *testing.T, sc *stepContext) {
		t.Helper()
		if err := sc.cs.ResetMutations(); err != nil {
			t.Fatalf("ResetMutations failed: %v", err)
		}
	}
}

func resetMutationsErr(wantErr string) stepFn {
	return func(t *testing.T, sc *stepContext) {
		t.Helper()
		err := sc.cs.ResetMutations()
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Fatalf("ResetMutations expected error containing %q, got: %v", wantErr, err)
		}
	}
}

func TestSnapshot_ActionSequences(t *testing.T) {
	ctx := context.Background()
	nodes := []*v1.Node{
		st.MakeNode().Name("node1").Capacity(map[v1.ResourceName]string{
			v1.ResourceCPU:    "10",
			v1.ResourceMemory: "10Gi",
			v1.ResourcePods:   "110",
		}).Obj(),
		st.MakeNode().Name("singlePodNode").Capacity(map[v1.ResourceName]string{
			v1.ResourcePods: "1",
		}).Obj(),
	}

	pod := st.MakePod().Name("pod").Namespace("default").UID("uid-pod").Obj()
	pod1 := st.MakePod().Name("pod1").Namespace("default").UID("uid-pod1").Obj()
	pod2 := st.MakePod().Name("pod2").Namespace("default").UID("uid-pod2").Obj()
	pod3 := st.MakePod().Name("pod3").Namespace("default").UID("uid-pod3").Obj()
	podNoNode := st.MakePod().Name("podNoNode").Namespace("default").UID("uid-nonode").Obj()

	allPods := []*v1.Pod{pod1, pod2, pod3, pod, podNoNode}

	tests := []struct {
		name         string
		assignedPods map[string][]string
		steps        []stepFn
	}{
		{
			name:         "Preempt outside transaction and unpreempt",
			assignedPods: map[string][]string{"node1": {"pod1"}},
			steps: []stepFn{
				preempt("u1", "pod1"),
				verifySnapshot(map[string]sets.Set[string]{"node1": sets.New[string]()}),
				unpreempt("u1"),
				verifySnapshot(map[string]sets.Set[string]{"node1": sets.New("pod1")}),
			},
		},
		{
			name:         "Unpreempt inside committed transaction in non-LIFO order",
			assignedPods: map[string][]string{"node1": {"pod1", "pod2"}},
			steps: []stepFn{
				inTransaction(Commit,
					preempt("uA", "pod1"),
					preempt("uB", "pod2"),
					verifySnapshot(map[string]sets.Set[string]{"node1": sets.New[string]()}),
					unpreempt("uA"),
					verifySnapshot(map[string]sets.Set[string]{"node1": sets.New("pod1")}),
					unpreempt("uB"),
					verifySnapshot(map[string]sets.Set[string]{"node1": sets.New("pod1", "pod2")}),
				),
				verifySnapshot(map[string]sets.Set[string]{"node1": sets.New("pod1", "pod2")}),
			},
		},
		{
			name:         "Mixed preempt and schedule inside reverted transaction rolls back in reverse order",
			assignedPods: map[string][]string{"node1": {"pod1"}},
			steps: []stepFn{
				inTransaction(Revert,
					preempt("u1", "pod1"),
					verifySnapshot(map[string]sets.Set[string]{"node1": sets.New[string]()}),
					schedule([]string{"pod"}, []string{"node1"}, SchedulePodsOptions{}),
					verifySnapshot(map[string]sets.Set[string]{"node1": sets.New("pod")}),
				),
				verifySnapshot(map[string]sets.Set[string]{"node1": sets.New("pod1")}),
			},
		},
		{
			name:         "Non-LIFO unpreemptions inside reverted transaction restore pre-transaction state",
			assignedPods: map[string][]string{"node1": {"pod1", "pod2", "pod3"}},
			steps: []stepFn{
				inTransaction(Revert,
					preempt("u1", "pod1"),
					preempt("u2", "pod2"),
					preempt("u3", "pod3"),
					verifySnapshot(map[string]sets.Set[string]{"node1": sets.New[string]()}),
					// Out-of-order unpreemptions
					unpreempt("u2"),
					verifySnapshot(map[string]sets.Set[string]{"node1": sets.New("pod2")}),
					unpreempt("u1"),
					verifySnapshot(map[string]sets.Set[string]{"node1": sets.New("pod1", "pod2")}),
				),
				verifySnapshot(map[string]sets.Set[string]{"node1": sets.New("pod1", "pod2", "pod3")}),
			},
		},
		{
			name:         "PreemptPods fails midway when pod has no node name, restoring prior pods in same call",
			assignedPods: map[string][]string{"node1": {"pod1"}},
			steps: []stepFn{
				preemptErr("has no node name", "pod1", "podNoNode"),
				verifySnapshot(map[string]sets.Set[string]{"node1": sets.New("pod1")}),
			},
		},
		{
			name:         "Handle invalidated by committed transaction",
			assignedPods: map[string][]string{"node1": {"pod1"}},
			steps: []stepFn{
				preempt("u1", "pod1"),
				inTransaction(Commit, schedule([]string{"pod"}, []string{"node1"}, SchedulePodsOptions{})),
				unpreemptErr("u1", "preemption handle is invalid: snapshot has been permanently mutated since preemption"),
			},
		},
		{
			name:         "Handle not invalidated by reverted transaction",
			assignedPods: map[string][]string{"node1": {"pod1"}},
			steps: []stepFn{
				preempt("u1", "pod1"),
				inTransaction(Revert, schedule([]string{"pod"}, []string{"node1"}, SchedulePodsOptions{})),
				unpreempt("u1"),
			},
		},
		{
			name:         "Handle invalidated by permanent SchedulePods mutation",
			assignedPods: map[string][]string{"node1": {"pod1"}},
			steps: []stepFn{
				preempt("u1", "pod1"),
				schedule([]string{"pod"}, []string{"node1"}, SchedulePodsOptions{}),
				unpreemptErr("u1", "preemption handle is invalid: snapshot has been permanently mutated since preemption"),
			},
		},
		{
			name:         "Handle not invalidated by dry-run SchedulePods or read-only CanSchedulePod",
			assignedPods: map[string][]string{"node1": {"pod1"}},
			steps: []stepFn{
				preempt("u1", "pod1"),
				canSchedule("pod", []string{"node1"}),
				schedule([]string{"pod"}, []string{"node1"}, NewSchedulePodsOptions(true, false)),
				unpreempt("u1"),
				verifySnapshot(map[string]sets.Set[string]{"node1": sets.New("pod1")}),
			},
		},
		{
			name:         "Dry-run rescheduling between preempt and unpreempt restores the original node",
			assignedPods: map[string][]string{"node1": {"pod1"}, "singlePodNode": {}},
			steps: []stepFn{
				preempt("u1", "pod1"),
				schedule([]string{"pod1"}, []string{"singlePodNode"}, NewSchedulePodsOptions(true, false)),
				unpreempt("u1"),
				verifySnapshot(map[string]sets.Set[string]{
					"node1":         sets.New("pod1"),
					"singlePodNode": sets.New[string]()}),
			},
		},
		{
			name:         "Preemption handle created in transaction fails to unpreempt in another transaction",
			assignedPods: map[string][]string{"node1": {"pod1"}},
			steps: []stepFn{
				inTransaction(Commit, preempt("u1", "pod1")),
				inTransaction(Commit, unpreemptErr("u1", "preemption handle is invalid")),
			},
		},
		{
			name:         "Preemption handle created in committed transaction fails to unpreempt outside of transaction",
			assignedPods: map[string][]string{"node1": {"pod1"}},
			steps: []stepFn{
				inTransaction(Commit, preempt("u1", "pod1")),
				unpreemptErr("u1", "preemption handle is invalid"),
			},
		},
		{
			name:         "Preemption handle created in reverted transaction fails to unpreempt outside of transaction",
			assignedPods: map[string][]string{"node1": {"pod1"}},
			steps: []stepFn{
				inTransaction(Revert, preempt("u1", "pod1")),
				unpreemptErr("u1", "preemption handle is invalid"),
			},
		},
		{
			name:         "Preemption handle created in reverted transaction fails to unpreempt in another transaction",
			assignedPods: map[string][]string{"node1": {"pod1"}},
			steps: []stepFn{
				inTransaction(Revert, preempt("u1", "pod1")),
				inTransaction(Commit, unpreemptErr("u1", "preemption handle is invalid")),
			},
		},
		{
			name:         "Preemption handle created in reverted transaction fails to unpreempt after a permanent mutation",
			assignedPods: map[string][]string{"node1": {"pod1"}},
			steps: []stepFn{
				inTransaction(Revert, preempt("u1", "pod1")),
				schedule([]string{"pod"}, []string{"node1"}, SchedulePodsOptions{}),
				unpreemptErr("u1", "preemption handle is invalid"),
			},
		},
		{
			name:         "Preemption handle created outside of transaction fails to unpreempt in transaction",
			assignedPods: map[string][]string{"node1": {"pod1"}},
			steps: []stepFn{
				preempt("u1", "pod1"),
				inTransaction(Commit, unpreemptErr("u1", "preemption handle is invalid")),
			},
		},
		{
			name:         "Calling Unpreempt second time on the same handle returns error",
			assignedPods: map[string][]string{"node1": {"pod1"}},
			steps: []stepFn{
				preempt("u1", "pod1"),
				unpreempt("u1"),
				unpreemptErr("u1", "already unpreempted"),
			},
		},
		{
			name:         "Unpreempt nil handle returns error",
			assignedPods: map[string][]string{"node1": {"pod1"}},
			steps: []stepFn{
				unpreemptErr("nil", "preemption handle is nil"),
			},
		},
		{
			name:         "Transaction returning error automatically rolls back changes",
			assignedPods: map[string][]string{"node1": {"pod1"}},
			steps: []stepFn{
				inTransactionReturnErr("simulated transaction error",
					preempt("u1", "pod1"),
					verifySnapshot(map[string]sets.Set[string]{"node1": sets.New[string]()}),
				),
				verifySnapshot(map[string]sets.Set[string]{"node1": sets.New("pod1")}),
			},
		},
		{
			name:         "Nested transaction returns error",
			assignedPods: map[string][]string{"node1": {"pod1"}},
			steps: []stepFn{
				inTransaction(Commit,
					expectNestedTxErr(),
				),
			},
		},
		{
			name: "SchedulePods observes mutations",
			assignedPods: map[string][]string{
				"singlePodNode": {},
				"node1":         {}},
			steps: []stepFn{
				inTransaction(Revert,
					schedule([]string{"pod"}, []string{"singlePodNode"}, SchedulePodsOptions{}),
					schedule([]string{"pod1"}, []string{"singlePodNode"}, SchedulePodsOptions{}),
					verifySnapshot(map[string]sets.Set[string]{
						"singlePodNode": sets.New("pod"),
						"node1":         sets.New[string]()}),
					schedule([]string{"pod1"}, []string{"node1"}, SchedulePodsOptions{}),
					verifySnapshot(map[string]sets.Set[string]{
						"singlePodNode": sets.New("pod"),
						"node1":         sets.New("pod1")}),
				),
				schedule([]string{"pod1"}, []string{"singlePodNode"}, SchedulePodsOptions{}),
				verifySnapshot(map[string]sets.Set[string]{
					"singlePodNode": sets.New("pod1"),
					"node1":         sets.New[string]()}),
			},
		},
		{
			name:         "ResetMutations reverts scheduled pods and preemptions",
			assignedPods: map[string][]string{"node1": {"pod1"}},
			steps: []stepFn{
				preempt("u1", "pod1"),
				schedule([]string{"pod2"}, []string{"node1"}, SchedulePodsOptions{}),
				verifySnapshot(map[string]sets.Set[string]{"node1": sets.New("pod2")}),
				resetMutations(),
				verifySnapshot(map[string]sets.Set[string]{"node1": sets.New("pod1")}),
			},
		},
		{
			name:         "ResetMutations invalidates preemption handles",
			assignedPods: map[string][]string{"node1": {"pod1"}},
			steps: []stepFn{
				preempt("u1", "pod1"),
				resetMutations(),
				unpreemptErr("u1", "preemption handle is invalid: snapshot has been permanently mutated since preemption"),
				verifySnapshot(map[string]sets.Set[string]{"node1": sets.New("pod1")}),
			},
		},
		{
			name:         "ResetMutations on empty mutations is no-op",
			assignedPods: map[string][]string{"node1": {"pod1"}},
			steps: []stepFn{
				resetMutations(),
				verifySnapshot(map[string]sets.Set[string]{"node1": sets.New("pod1")}),
			},
		},
		{
			name:         "ResetMutations inside transaction returns error",
			assignedPods: map[string][]string{"node1": {"pod1"}},
			steps: []stepFn{
				inTransaction(Commit,
					resetMutationsErr("transaction is in progress, cannot reset mutations"),
				),
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			podMap := make(map[string]*v1.Pod)
			for _, p := range allPods {
				podMap[p.Name] = p.DeepCopy()
			}
			nodeMap := make(map[string]*v1.Node)
			for _, n := range nodes {
				nodeMap[n.Name] = n
			}
			var assignedPods []*v1.Pod
			var nodesForTest []*v1.Node
			for nodeName, podNames := range tc.assignedPods {
				for _, podName := range podNames {
					p, ok := podMap[podName]
					if !ok {
						t.Fatalf("assigned pod %q not found in predefined pods", podName)
					}
					p.Spec.NodeName = nodeName
					assignedPods = append(assignedPods, p)
				}
				nodesForTest = append(nodesForTest, nodeMap[nodeName])
			}

			cs, snap, _ := setupSnapshotTest(ctx, t, nodesForTest, assignedPods)
			sc := &stepContext{
				ctx:     ctx,
				cs:      cs,
				snap:    snap,
				pods:    podMap,
				handles: make(map[string]*Unpreemption),
			}
			for _, step := range tc.steps {
				step(t, sc)
			}
		})
	}
}

func TestMakePlacement(t *testing.T) {
	node1 := st.MakeNode().Name("node1").Obj()
	node2 := st.MakeNode().Name("node2").Obj()

	cs, _, _ := setupSnapshotTest(context.Background(), t, []*v1.Node{node1, node2}, nil)

	placement, err := cs.MakePlacement([]string{"node1", "node2"})
	if err != nil {
		t.Fatalf("unexpected error from MakePlacement: %v", err)
	}
	if placement == nil || len(placement.Nodes) != 2 {
		t.Fatalf("expected placement with 2 nodes, got %v", placement)
	}

	_, err = cs.MakePlacement([]string{"node1", "non-existent-node"})
	if err == nil {
		t.Fatalf("expected error when node not found in snapshot, got nil")
	}
}

func TestCanSchedulePod(t *testing.T) {
	tests := []struct {
		name           string
		candidateNodes []string
		schedulerName  string
		podRequestCPU  string
		expectNodes    []string
		expectErr      bool
		expectRejected map[string]string
		// expectPluginState is true when the plugins ran and so recorded their decisions
		// in the returned cycle state.
		expectPluginState bool
		// expectNilState is true when no cycle state is returned: on an error or for a
		// placement with no nodes.
		expectNilState bool
		// expectNilDiagnosis is true when no diagnosis is returned: for a placement with no
		// nodes, or on an error from before the search for feasible nodes.
		expectNilDiagnosis bool
	}{
		{
			name:              "Success - all nodes eligible",
			candidateNodes:    []string{"node1", "node2"},
			expectNodes:       []string{"node1", "node2"},
			expectErr:         false,
			expectPluginState: true,
		},
		{
			name:               "Error - unknown scheduler name",
			candidateNodes:     []string{"node1"},
			schedulerName:      "unknown-scheduler",
			expectErr:          true,
			expectNilState:     true,
			expectNilDiagnosis: true,
		},
		{
			// The diagnosis is returned together with the error.
			name:           "Error - filtering fails",
			candidateNodes: []string{"node1"},
			schedulerName:  ft.FilterErrorSchedulerName,
			expectErr:      true,
			expectNilState: true,
		},
		{
			name:               "Success - empty candidate list returns empty result",
			candidateNodes:     []string{},
			expectNodes:        nil,
			expectErr:          false,
			expectNilState:     true,
			expectNilDiagnosis: true,
		},
		{
			// The cycle state is still returned, but no plugin wrote to it.
			name:           "Success - no plugins to run",
			candidateNodes: []string{"node1", "node2"},
			schedulerName:  ft.NoFilterPluginsSchedulerName,
			expectNodes:    []string{"node1", "node2"},
		},
		{
			name:           "Rejected - insufficient cpu",
			candidateNodes: []string{"node1"},
			podRequestCPU:  "1",
			expectNodes:    []string{},
			expectErr:      false,
			expectRejected: map[string]string{
				"node1": "Insufficient cpu",
			},
			expectPluginState: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()

			snapshotNodes := make([]*v1.Node, len(tc.candidateNodes))
			for i, name := range tc.candidateNodes {
				snapshotNodes[i] = st.MakeNode().Name(name).Capacity(map[v1.ResourceName]string{
					v1.ResourceCPU:    "0",
					v1.ResourceMemory: "0",
					v1.ResourcePods:   "110",
				}).Obj()
			}

			cs, _, _ := setupSnapshotTest(ctx, t, snapshotNodes, nil)

			podBuilder := st.MakePod().Name("pod1").Namespace("default").UID("uid-pod1").SchedulerName(tc.schedulerName)
			if tc.podRequestCPU != "" {
				podBuilder = podBuilder.Req(map[v1.ResourceName]string{
					v1.ResourceCPU: tc.podRequestCPU,
				})
			}
			pod := podBuilder.Obj()

			placement, err := cs.MakePlacement(tc.candidateNodes)
			if err != nil && !tc.expectErr {
				t.Fatalf("MakePlacement() error = %v", err)
			}

			result, err := cs.CanSchedulePod(ctx, pod, placement)
			if (err != nil) != tc.expectErr {
				t.Fatalf("CanSchedulePod() error = %v, expectErr %v", err, tc.expectErr)
			}
			nodes, diagnosis := result.FeasibleNodeNames, result.Diagnosis

			// NodeResourcesFit writes its PreFilter state under this key, so reading it back
			// shows the returned state is the one the plugins filtered with rather than a fresh one.
			gotPluginState := false
			if result.CycleState != nil {
				if _, readErr := result.CycleState.Read(fwk.StateKey("PreFilter" + noderesources.Name)); readErr == nil {
					gotPluginState = true
				}
			}
			if gotPluginState != tc.expectPluginState {
				t.Errorf("CanSchedulePod() returned cycle state modified by plugins = %v, want %v", gotPluginState, tc.expectPluginState)
			}
			if gotNilState := result.CycleState == nil; gotNilState != tc.expectNilState {
				t.Errorf("CanSchedulePod() returned nil cycle state = %v, want %v", gotNilState, tc.expectNilState)
			}
			if gotNilDiagnosis := diagnosis == nil; gotNilDiagnosis != tc.expectNilDiagnosis {
				t.Errorf("CanSchedulePod() returned nil diagnosis = %v, want %v", gotNilDiagnosis, tc.expectNilDiagnosis)
			}

			if !tc.expectErr {
				if diff := cmp.Diff(tc.expectNodes, nodes, cmpopts.EquateEmpty(), cmpopts.SortSlices(func(x, y string) bool { return x < y })); diff != "" {
					t.Errorf("Unexpected nodes (-want +got):\n%s", diff)
				}

				if len(tc.expectRejected) > 0 {
					if diagnosis == nil {
						t.Errorf("Expected diagnosis, got nil")
					} else {
						for nodeName, expectedMsg := range tc.expectRejected {
							status := diagnosis.NodeToStatus.Get(nodeName)
							if status == nil {
								t.Errorf("Expected status for node %s, got nil", nodeName)
							} else if !strings.Contains(status.Message(), expectedMsg) {
								t.Errorf("Expected status message %q to contain %q for node %s", status.Message(), expectedMsg, nodeName)
							}
						}
					}
				}
			}
		})
	}
}

var scheduleResultCmpOpts = []cmp.Option{
	cmpopts.EquateEmpty(),
	cmp.Comparer(func(x, y *fwk.Status) bool {
		return x.Code() == y.Code()
	}),
	cmpopts.IgnoreFields(SchedulingResult{}, "CycleState"),
}

// podNameCmpOpt compares pods generated from a template by namespace and name, ignoring the random
// UID that createPodFromTemplate appends to the name. The suffix is stripped from both sides,
// as go-cmp requires the comparer to be symmetric; only the generated pod actually carries one.
var podNameCmpOpt = cmp.Comparer(func(x, y *v1.Pod) bool {
	if x == nil || y == nil {
		return x == y
	}
	return x.Namespace == y.Namespace && trimGeneratedUID(x) == trimGeneratedUID(y)
})

// trimGeneratedUID drops the trailing "-<uid>" that createPodFromTemplate appends to the pod name,
// leaving the deterministic "<template-name>-<index>" part. Pods carrying no UID - the expected
// ones - keep their name as is.
func trimGeneratedUID(p *v1.Pod) string {
	if p.UID == "" {
		return p.Name
	}
	return strings.TrimSuffix(p.Name, "-"+string(p.UID))
}

func TestSchedulePods(t *testing.T) {
	node1 := st.MakeNode().Name("node1").Capacity(map[v1.ResourceName]string{v1.ResourcePods: "2"}).Obj()
	node1Capacity1 := st.MakeNode().Name("node1").Capacity(map[v1.ResourceName]string{v1.ResourcePods: "1"}).Obj()
	node1Unschedulable := st.MakeNode().Name("node1").Capacity(map[v1.ResourceName]string{v1.ResourcePods: "0"}).Obj()
	node2Unschedulable := st.MakeNode().Name("node2").Capacity(map[v1.ResourceName]string{v1.ResourcePods: "0"}).Obj()

	pod1 := st.MakePod().Name("pod1").Namespace("default").UID("uid-pod1").Obj()
	pod1WithErr := st.MakePod().Name("pod1").Namespace("default").UID("uid-pod1").SchedulerName("non-existent-scheduler").Obj()
	pod2 := st.MakePod().Name("pod2").Namespace("default").UID("uid-pod2").Obj()
	pod2WithErr := st.MakePod().Name("pod2").Namespace("default").UID("uid-pod2").SchedulerName("non-existent-scheduler").Obj()
	pod3 := st.MakePod().Name("pod3").Namespace("default").UID("uid-pod3").Obj()
	pod4 := st.MakePod().Name("pod4").Namespace("default").UID("uid-pod4").Obj()

	// onNode is how a scheduled pod comes back: a copy carrying the node the attempt selected.
	onNode := func(p *v1.Pod, nodeName string) *v1.Pod {
		p = p.DeepCopy()
		p.Spec.NodeName = nodeName
		return p
	}

	tests := []struct {
		name                string
		nodes               []*v1.Node
		pods                []*v1.Pod
		candidateNodes      []string
		opts                SchedulePodsOptions
		expectResults       []SchedulingResult
		expectSnapshotState map[string]sets.Set[string]
		expectErr           bool
	}{
		{
			name:           "Success - schedule one pod",
			nodes:          []*v1.Node{node1},
			pods:           []*v1.Pod{pod1},
			candidateNodes: []string{"node1"},
			opts:           SchedulePodsOptions{},
			expectResults: []SchedulingResult{
				{
					Pod:              onNode(pod1, "node1"),
					SelectedNodeName: "node1",
					Status:           fwk.NewStatus(fwk.Success),
				},
			},
			expectSnapshotState: map[string]sets.Set[string]{"node1": sets.New("pod1")},
		},
		{
			name:           "DryRun - does not persist",
			nodes:          []*v1.Node{node1},
			pods:           []*v1.Pod{pod1},
			candidateNodes: []string{"node1"},
			opts:           NewSchedulePodsOptions(true, false),
			expectResults: []SchedulingResult{
				{
					// The dry run is reported like any other attempt; only the snapshot is restored.
					Pod:              onNode(pod1, "node1"),
					SelectedNodeName: "node1",
					Status:           fwk.NewStatus(fwk.Success),
				},
			},
			expectSnapshotState: map[string]sets.Set[string]{"node1": nil},
		},
		{
			name:                "StopOnFailure - fails on first pod",
			nodes:               []*v1.Node{node1},
			pods:                []*v1.Pod{pod1WithErr},
			candidateNodes:      []string{"node1"},
			opts:                NewSchedulePodsOptions(false, true),
			expectResults:       nil,
			expectSnapshotState: map[string]sets.Set[string]{"node1": nil},
			expectErr:           true,
		},
		{
			name:           "Fails due to node unschedulable",
			nodes:          []*v1.Node{node1Unschedulable},
			pods:           []*v1.Pod{pod1},
			candidateNodes: []string{"node1"},
			opts:           NewSchedulePodsOptions(false, true),
			expectResults: []SchedulingResult{
				{
					Pod:              pod1,
					SelectedNodeName: "",
					Status:           fwk.NewStatus(fwk.Unschedulable),
				},
			},
			expectSnapshotState: map[string]sets.Set[string]{"node1": nil},
		},
		{
			name:           "Schedule over capacity without stopping on failure",
			nodes:          []*v1.Node{node1},
			pods:           []*v1.Pod{pod1, pod2, pod3, pod4},
			candidateNodes: []string{"node1"},
			opts:           NewSchedulePodsOptions(false, false),
			expectResults: []SchedulingResult{
				{
					Pod:              onNode(pod1, "node1"),
					Status:           fwk.NewStatus(fwk.Success),
					SelectedNodeName: "node1",
				},
				{
					Pod:              onNode(pod2, "node1"),
					Status:           fwk.NewStatus(fwk.Success),
					SelectedNodeName: "node1",
				},
				{
					Pod:    pod3,
					Status: fwk.NewStatus(fwk.Unschedulable),
				},
				{
					Pod:    pod4,
					Status: fwk.NewStatus(fwk.Unschedulable),
				},
			},
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": sets.New("pod1", "pod2"),
			},
		},
		{
			name:           "Schedule over capacity with stopping on failure",
			nodes:          []*v1.Node{node1},
			pods:           []*v1.Pod{pod1, pod2, pod3, pod4},
			candidateNodes: []string{"node1"},
			opts:           NewSchedulePodsOptions(false, true),
			expectResults: []SchedulingResult{
				{
					Pod:              onNode(pod1, "node1"),
					Status:           fwk.NewStatus(fwk.Success),
					SelectedNodeName: "node1",
				},
				{
					Pod:              onNode(pod2, "node1"),
					Status:           fwk.NewStatus(fwk.Success),
					SelectedNodeName: "node1",
				},
				{
					Pod:    pod3,
					Status: fwk.NewStatus(fwk.Unschedulable),
				},
			},
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": sets.New("pod1", "pod2"),
			},
		},
		{
			name:           "StopOnFailure - succeeds on first, fails on second due to node unschedulable",
			nodes:          []*v1.Node{node1Capacity1, node2Unschedulable},
			pods:           []*v1.Pod{pod1, pod2},
			candidateNodes: []string{"node1", "node2"},
			opts:           NewSchedulePodsOptions(false, true),
			expectResults: []SchedulingResult{
				{
					Pod:              onNode(pod1, "node1"),
					SelectedNodeName: "node1",
					Status:           fwk.NewStatus(fwk.Success),
				},
				{
					Pod:              pod2,
					SelectedNodeName: "",
					Status:           fwk.NewStatus(fwk.Unschedulable),
				},
			},
			expectSnapshotState: map[string]sets.Set[string]{"node1": sets.New("pod1"), "node2": nil},
		},
		{
			name:           "StopOnFailure - stops on first failure even if more pods could be scheduled",
			nodes:          []*v1.Node{node1Capacity1, node2Unschedulable},
			pods:           []*v1.Pod{pod1, pod2, pod3},
			candidateNodes: []string{"node1", "node2"},
			opts:           NewSchedulePodsOptions(false, true),
			expectResults: []SchedulingResult{
				{
					Pod:              onNode(pod1, "node1"),
					SelectedNodeName: "node1",
					Status:           fwk.NewStatus(fwk.Success),
				},
				{
					Pod:              pod2,
					SelectedNodeName: "",
					Status:           fwk.NewStatus(fwk.Unschedulable),
				},
			},
			expectSnapshotState: map[string]sets.Set[string]{"node1": sets.New("pod1"), "node2": nil},
		},
		{
			name:           "Error outside transaction - rolls back previous successful pods",
			nodes:          []*v1.Node{node1},
			pods:           []*v1.Pod{pod1, pod2WithErr},
			candidateNodes: []string{"node1"},
			opts:           SchedulePodsOptions{},
			expectResults: []SchedulingResult{
				{
					Pod:              onNode(pod1, "node1"),
					SelectedNodeName: "node1",
					Status:           fwk.NewStatus(fwk.Success),
				},
			},
			expectSnapshotState: map[string]sets.Set[string]{"node1": nil},
			expectErr:           true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()

			cs, snap, _ := setupSnapshotTest(ctx, t, tc.nodes, nil)

			placement, err := cs.MakePlacement(tc.candidateNodes)
			if err != nil && !tc.expectErr {
				t.Fatalf("MakePlacement() error = %v, expectErr %v", err, tc.expectErr)
			}

			// The fixtures are shared by the cases, so each one works on its own copies.
			pods := make([]*v1.Pod, 0, len(tc.pods))
			for _, p := range tc.pods {
				pods = append(pods, p.DeepCopy())
			}

			results, err := cs.SchedulePods(ctx, pods, placement, tc.opts)
			if (err != nil) != tc.expectErr {
				t.Fatalf("SchedulePods() error = %v, expectErr %v", err, tc.expectErr)
			}

			if diff := cmp.Diff(tc.expectResults, results, scheduleResultCmpOpts...); diff != "" {
				t.Errorf("Unexpected scheduling results (-want +got):\n%s", diff)
			}

			// The pods belong to the caller, so the simulation must not write to them.
			if diff := cmp.Diff(tc.pods, pods); diff != "" {
				t.Errorf("SchedulePods mutated the pods it was given (-before +after):\n%s", diff)
			}

			// Successful results report the selected node on the Pod they return.
			for _, res := range results {
				if !res.Status.IsSuccess() {
					continue
				}
				if res.Pod.Spec.NodeName != res.SelectedNodeName {
					t.Errorf("expected pod %s to have NodeName %q, got %q", res.Pod.Name, res.SelectedNodeName, res.Pod.Spec.NodeName)
				}
				if res.CycleState == nil {
					t.Errorf("expected CycleState to be populated for scheduled pod %s", res.Pod.Name)
				}
			}

			ft.VerifySnapshot(t, snap, tc.expectSnapshotState)
		})
	}
}

// The pod handed to SchedulePods is not the one the snapshot ends up holding: the result carries
// the copy that was placed, and that copy is what PreemptPods takes to remove it again.
func TestSchedulePodsResultFeedsPreemptPods(t *testing.T) {
	ctx := context.Background()
	node := st.MakeNode().Name("node1").Capacity(map[v1.ResourceName]string{v1.ResourcePods: "1"}).Obj()
	pod := st.MakePod().Name("pod1").Namespace("default").UID("uid-pod1").Obj()

	cs, snap, _ := setupSnapshotTest(ctx, t, []*v1.Node{node}, nil)
	placement, err := cs.MakePlacement([]string{"node1"})
	if err != nil {
		t.Fatalf("MakePlacement() error = %v", err)
	}

	results, err := cs.SchedulePods(ctx, []*v1.Pod{pod}, placement, SchedulePodsOptions{})
	if err != nil {
		t.Fatalf("SchedulePods() error = %v", err)
	}
	ft.VerifySnapshot(t, snap, map[string]sets.Set[string]{"node1": sets.New("pod1")})

	if _, err := cs.PreemptPods(ctx, []*v1.Pod{results[0].Pod}); err != nil {
		t.Fatalf("PreemptPods(results[0].Pod) error = %v", err)
	}
	ft.VerifySnapshot(t, snap, map[string]sets.Set[string]{"node1": sets.New[string]()})
}

func TestSchedulePodsByTemplate(t *testing.T) {
	node1 := st.MakeNode().Name("node1").Capacity(map[v1.ResourceName]string{v1.ResourcePods: "3"}).Obj()

	defaultTemplate := &v1.PodTemplateSpec{Spec: v1.PodSpec{}}
	customNSTemplate := &v1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Namespace: "custom-ns"},
		Spec:       v1.PodSpec{},
	}

	// createPodFromTemplate names the pods it generates "<template-name>-<index>-<uuid>", and the
	// UUID is random. The expected pods below therefore carry only the deterministic part of the
	// name, and podNameCmpOpt strips the UUID suffix from the generated one before comparing.
	// Keeping the index in the expectation makes the comparison exact.
	generatedPod := func(index int) *v1.Pod {
		return &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("templated-pod-%d", index), Namespace: "default"}}
	}
	generatedNSPod := func(index int) *v1.Pod {
		return &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("templated-pod-%d", index), Namespace: "custom-ns"}}
	}

	tests := []struct {
		name                string
		template            *v1.PodTemplateSpec
		nodes               []*v1.Node
		candidateNodes      []string
		maxPods             int
		opts                SchedulePodsByTemplateOptions
		expectResults       []SchedulingResult
		expectSnapshotState map[string]int
		expectErr           bool
	}{
		{
			name:           "Success - schedule maxPods",
			template:       defaultTemplate,
			nodes:          []*v1.Node{node1},
			candidateNodes: []string{"node1"},
			maxPods:        2,
			opts:           SchedulePodsByTemplateOptions{},
			expectResults: []SchedulingResult{
				{
					Pod:              generatedPod(0),
					SelectedNodeName: "node1",
					Status:           fwk.NewStatus(fwk.Success),
				},
				{
					Pod:              generatedPod(1),
					SelectedNodeName: "node1",
					Status:           fwk.NewStatus(fwk.Success),
				},
			},
			expectSnapshotState: map[string]int{"node1": 2},
			expectErr:           false,
		},
		{
			name:           "Max pods over candidate capacity",
			template:       defaultTemplate,
			nodes:          []*v1.Node{node1},
			candidateNodes: []string{"node1"},
			maxPods:        5,
			opts:           SchedulePodsByTemplateOptions{},
			expectResults: []SchedulingResult{
				{
					Pod:              generatedPod(0),
					SelectedNodeName: "node1",
					Status:           fwk.NewStatus(fwk.Success),
				},
				{
					Pod:              generatedPod(1),
					SelectedNodeName: "node1",
					Status:           fwk.NewStatus(fwk.Success),
				},
				{
					Pod:              generatedPod(2),
					SelectedNodeName: "node1",
					Status:           fwk.NewStatus(fwk.Success),
				},
				{
					Pod:    generatedPod(3),
					Status: fwk.NewStatus(fwk.Unschedulable),
				},
			},
			expectSnapshotState: map[string]int{"node1": 3},
			expectErr:           false,
		},
		{
			name:                "Zero maxPods returns nil",
			template:            defaultTemplate,
			nodes:               []*v1.Node{node1},
			candidateNodes:      []string{"node1"},
			maxPods:             0,
			opts:                SchedulePodsByTemplateOptions{},
			expectResults:       nil,
			expectSnapshotState: map[string]int{"node1": 0},
			expectErr:           false,
		},
		{
			name:                "Empty candidateNodes returns nil",
			template:            defaultTemplate,
			nodes:               nil,
			candidateNodes:      []string{},
			maxPods:             2,
			opts:                SchedulePodsByTemplateOptions{},
			expectResults:       nil,
			expectSnapshotState: map[string]int{},
			expectErr:           false,
		},
		{
			name:           "DryRun - does not persist",
			template:       defaultTemplate,
			nodes:          []*v1.Node{node1},
			candidateNodes: []string{"node1"},
			maxPods:        2,
			opts:           NewSchedulePodsByTemplateOptions(true),
			expectResults: []SchedulingResult{
				{
					Pod:              generatedPod(0),
					SelectedNodeName: "node1",
					Status:           fwk.NewStatus(fwk.Success),
				},
				{
					Pod:              generatedPod(1),
					SelectedNodeName: "node1",
					Status:           fwk.NewStatus(fwk.Success),
				},
			},
			expectSnapshotState: map[string]int{"node1": 0},
			expectErr:           false,
		},
		{
			name:           "Custom Namespace",
			template:       customNSTemplate,
			nodes:          []*v1.Node{node1},
			candidateNodes: []string{"node1"},
			maxPods:        1,
			opts:           SchedulePodsByTemplateOptions{},
			expectResults: []SchedulingResult{
				{
					Pod:              generatedNSPod(0),
					SelectedNodeName: "node1",
					Status:           fwk.NewStatus(fwk.Success),
				},
			},
			expectSnapshotState: map[string]int{"node1": 1},
			expectErr:           false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()

			cs, snap, _ := setupSnapshotTest(ctx, t, tc.nodes, nil)

			placement, err := cs.MakePlacement(tc.candidateNodes)
			if err != nil && !tc.expectErr {
				t.Fatalf("MakePlacement() error = %v, expectErr %v", err, tc.expectErr)
			}

			results, err := cs.SchedulePodsByTemplate(ctx, tc.template, placement, tc.maxPods, tc.opts)
			if (err != nil) != tc.expectErr {
				t.Fatalf("SchedulePodsByTemplate() error = %v, expectErr %v", err, tc.expectErr)
			}

			var opts []cmp.Option
			opts = append(opts, scheduleResultCmpOpts...)
			opts = append(opts, podNameCmpOpt)

			if diff := cmp.Diff(tc.expectResults, results, opts...); diff != "" {
				t.Errorf("Unexpected scheduling results (-want +got):\n%s", diff)
			}

			ft.VerifySnapshotPodCounts(t, snap, tc.expectSnapshotState)
		})
	}
}

func TestResetMutations_NodeGenerationRestored(t *testing.T) {
	ctx := context.Background()

	node1 := st.MakeNode().Name("node1").Capacity(map[v1.ResourceName]string{
		v1.ResourceCPU:    "10",
		v1.ResourceMemory: "10Gi",
		v1.ResourcePods:   "110",
	}).Obj()
	node2 := st.MakeNode().Name("node2").Capacity(map[v1.ResourceName]string{
		v1.ResourceCPU:    "10",
		v1.ResourceMemory: "10Gi",
		v1.ResourcePods:   "110",
	}).Obj()

	pod1 := st.MakePod().Name("pod1").Namespace("default").UID("uid-pod1").Node("node1").Obj()
	pod2 := st.MakePod().Name("pod2").Namespace("default").UID("uid-pod2").Node("node2").Obj()
	pod3 := st.MakePod().Name("pod3").Namespace("default").UID("uid-pod3").Obj()

	cs, snap, _ := setupSnapshotTest(ctx, t, []*v1.Node{node1, node2}, []*v1.Pod{pod1, pod2})

	getGenerations := func() map[string]int64 {
		t.Helper()
		generations := make(map[string]int64)
		nodes, err := snap.NodeInfos().List()
		if err != nil {
			t.Fatalf("NodeInfos().List() failed: %v", err)
		}
		for _, node := range nodes {
			generations[node.Node().Name] = node.GetGeneration()
		}
		return generations
	}

	// Record initial generations for all nodes
	initialGenerations := getGenerations()

	// Update node1 by removing pod1 from it
	_, err := cs.PreemptPods(ctx, []*v1.Pod{pod1})
	if err != nil {
		t.Fatalf("PreemptPods failed: %v", err)
	}

	placement, err := cs.MakePlacement([]string{"node2"})
	if err != nil {
		t.Fatalf("MakePlacement failed: %v", err)
	}

	// Update node2 by scheduling pod3 to it
	_, err = cs.SchedulePods(ctx, []*v1.Pod{pod3}, placement, SchedulePodsOptions{})
	if err != nil {
		t.Fatalf("SchedulePods failed: %v", err)
	}

	if err := cs.ResetMutations(); err != nil {
		t.Fatalf("ResetMutations failed: %v", err)
	}

	// Compare generations after reset with initial generations
	if diff := cmp.Diff(initialGenerations, getGenerations()); diff != "" {
		t.Errorf("Generations don't match (-want +got):\n%s", diff)
	}
}

func verifyPodGroupState(t *testing.T, snap *cache.Snapshot, namespace, name string, wantUnscheduled []string, wantScheduled map[string]string) {
	t.Helper()
	pgs, err := snap.PodGroupStates().Get(namespace, name)
	if err != nil {
		t.Fatalf("PodGroupStates().Get(%q, %q) failed: %v", namespace, name, err)
	}
	if diff := cmp.Diff(sets.New(wantUnscheduled...), sets.KeySet(pgs.UnscheduledPods()), cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("pod group %s/%s UnscheduledPods() mismatch (-want +got):\n%s", namespace, name, diff)
	}
	scheduled := make(map[string]string)
	for _, pod := range pgs.ScheduledPods() {
		scheduled[pod.Name] = pod.Spec.NodeName
	}
	if diff := cmp.Diff(wantScheduled, scheduled, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("pod group %s/%s ScheduledPods() nodes mismatch (-want +got):\n%s", namespace, name, diff)
	}
	if got, want := pgs.ScheduledPodsCount(), len(wantScheduled); got != want {
		t.Errorf("pod group %s/%s ScheduledPodsCount() = %d, want %d", namespace, name, got, want)
	}
	if got, want := pgs.AllPodsCount(), len(wantUnscheduled)+len(wantScheduled); got != want {
		t.Errorf("pod group %s/%s AllPodsCount() = %d, want %d", namespace, name, got, want)
	}
}

func TestScheduleWorkload(t *testing.T) {
	ctx := context.Background()

	node4CPU := st.MakeNode().Name("node1").Capacity(map[v1.ResourceName]string{
		v1.ResourceCPU:    "4",
		v1.ResourceMemory: "4Gi",
		v1.ResourcePods:   "10",
	}).Obj()
	node8CPU := st.MakeNode().Name("node1").Capacity(map[v1.ResourceName]string{
		v1.ResourceCPU:    "8",
		v1.ResourceMemory: "8Gi",
		v1.ResourcePods:   "10",
	}).Obj()

	gangPG := testutils.MakeGangPodGroup("gang-pg", "", 2)
	disjointPG := testutils.MakeGangPodGroup("disjoint-pg", "", 1)

	rootCPG := testutils.MakeGangCompositePodGroup("root-cpg", "", 2)
	leafPG1 := testutils.MakeGangPodGroup("leaf-1", "root-cpg", 1)
	leafPG2 := testutils.MakeGangPodGroup("leaf-2", "root-cpg", 1)

	pod1 := testutils.MakePod("pod1", "gang-pg", "2")
	pod2 := testutils.MakePod("pod2", "gang-pg", "2")
	pod3 := testutils.MakePod("pod3", "gang-pg", "2")

	heavyPod1 := testutils.MakePod("hp1", "gang-pg", "3")
	heavyPod2 := testutils.MakePod("hp2", "gang-pg", "3")
	heavyPod3 := testutils.MakePod("hp3", "gang-pg", "1")

	leafPG3 := testutils.MakeGangPodGroup("leaf-3", "root-cpg", 1)

	leafPod1 := testutils.MakePod("lp1", "leaf-1", "2")
	leafPod2 := testutils.MakePod("lp2", "leaf-2", "2")
	leafPod3a := testutils.MakePod("lp3a", "leaf-3", "2")
	leafPod3b := testutils.MakePod("lp3b", "leaf-3", "2")
	heavyLeafPod1 := testutils.MakePod("hlp1", "leaf-1", "3")
	heavyLeafPod2 := testutils.MakePod("hlp2", "leaf-2", "3")
	heavyLeafPod3 := testutils.MakePod("hlp3", "leaf-3", "3")

	disjointPod := testutils.MakePod("dp", "disjoint-pg", "1")
	noPGPod := testutils.MakePod("no-pg", "", "")
	missingPGPod := testutils.MakePod("missing-pg", "missing-pg-name", "")

	assignedGangPod := makeScheduledTestPod("assigned-pod", "node1", "gang-pg", "2")
	pendingGangPod := testutils.MakePod("pending-pod", "gang-pg", "2")

	tests := []struct {
		name                string
		nodes               []*v1.Node
		existingPods        []*v1.Pod
		unscheduledPods     []*v1.Pod
		podGroups           []*schedulingv1beta1.PodGroup
		compositePodGroups  []*schedulingv1beta1.CompositePodGroup
		pods                []*v1.Pod
		opts                ScheduleWorkloadOptions
		expectResults       []SchedulingResult
		expectSnapshotState map[string]sets.Set[string]
		expectErr           bool
		expectErrMsg        string
	}{
		{
			name:               "Success - schedule flat pod group",
			nodes:              []*v1.Node{node8CPU},
			podGroups:          []*schedulingv1beta1.PodGroup{gangPG},
			compositePodGroups: nil,
			pods:               []*v1.Pod{pod1, pod2},
			opts:               NewScheduleWorkloadOptions(false),
			expectResults: []SchedulingResult{
				{Pod: pod1, SelectedNodeName: "node1", Status: fwk.NewStatus(fwk.Success)},
				{Pod: pod2, SelectedNodeName: "node1", Status: fwk.NewStatus(fwk.Success)},
			},
			expectSnapshotState: map[string]sets.Set[string]{"node1": sets.New("pod1", "pod2")},
		},
		{
			name:               "Success - schedule min count with some remaining unscheduled pods",
			nodes:              []*v1.Node{node4CPU},
			podGroups:          []*schedulingv1beta1.PodGroup{gangPG},
			compositePodGroups: nil,
			pods:               []*v1.Pod{pod1, pod2, pod3},
			opts:               NewScheduleWorkloadOptions(false),
			expectResults: []SchedulingResult{
				{Pod: pod1, SelectedNodeName: "node1", Status: fwk.NewStatus(fwk.Success)},
				{Pod: pod2, SelectedNodeName: "node1", Status: fwk.NewStatus(fwk.Success)},
			},
			expectSnapshotState: map[string]sets.Set[string]{"node1": sets.New("pod1", "pod2")},
		},
		{
			name:               "Success - schedule composite pod group",
			nodes:              []*v1.Node{node8CPU},
			podGroups:          []*schedulingv1beta1.PodGroup{leafPG1, leafPG2},
			compositePodGroups: []*schedulingv1beta1.CompositePodGroup{rootCPG},
			pods:               []*v1.Pod{leafPod1, leafPod2},
			opts:               NewScheduleWorkloadOptions(false),
			expectResults: []SchedulingResult{
				{Pod: leafPod1, SelectedNodeName: "node1", Status: fwk.NewStatus(fwk.Success)},
				{Pod: leafPod2, SelectedNodeName: "node1", Status: fwk.NewStatus(fwk.Success)},
			},
			expectSnapshotState: map[string]sets.Set[string]{"node1": sets.New("lp1", "lp2")},
		},
		{
			// leaf-1 and leaf-2 (3 CPU each) satisfy root-cpg's minGroupCount of 2; leaf-3 (minCount 2)
			// fits only its first 2-CPU pod in the remaining 2 CPU, so leaf-3 must be excluded and rolled back.
			name:               "Success - schedule composite pod group with minGroupCount subset fit",
			nodes:              []*v1.Node{node8CPU},
			podGroups:          []*schedulingv1beta1.PodGroup{leafPG1, leafPG2, testutils.MakeGangPodGroup(leafPG3.Name, rootCPG.Name, 2)},
			compositePodGroups: []*schedulingv1beta1.CompositePodGroup{rootCPG},
			pods:               []*v1.Pod{heavyLeafPod1, heavyLeafPod2, leafPod3a, leafPod3b},
			opts:               NewScheduleWorkloadOptions(false),
			expectResults: []SchedulingResult{
				{Pod: heavyLeafPod1, SelectedNodeName: "node1", Status: fwk.NewStatus(fwk.Success)},
				{Pod: heavyLeafPod2, SelectedNodeName: "node1", Status: fwk.NewStatus(fwk.Success)},
			},
			expectSnapshotState: map[string]sets.Set[string]{"node1": sets.New("hlp1", "hlp2")},
		},
		{
			name:               "DryRun - returns results without persisting to snapshot",
			nodes:              []*v1.Node{node8CPU},
			podGroups:          []*schedulingv1beta1.PodGroup{gangPG},
			compositePodGroups: nil,
			pods:               []*v1.Pod{pod1, pod2},
			opts:               NewScheduleWorkloadOptions(true),
			expectResults: []SchedulingResult{
				{Pod: pod1, SelectedNodeName: "node1", Status: fwk.NewStatus(fwk.Success)},
				{Pod: pod2, SelectedNodeName: "node1", Status: fwk.NewStatus(fwk.Success)},
			},
			expectSnapshotState: map[string]sets.Set[string]{"node1": nil},
		},
		{
			name:               "Failure - gang unschedulable rolls back snapshot reservations",
			nodes:              []*v1.Node{node4CPU},
			podGroups:          []*schedulingv1beta1.PodGroup{testutils.MakeGangPodGroup(gangPG.Name, "", 3)},
			compositePodGroups: nil,
			pods:               []*v1.Pod{heavyPod1, heavyPod2, heavyPod3},
			opts:               NewScheduleWorkloadOptions(false),
			expectResults: []SchedulingResult{
				{Pod: heavyPod1, SelectedNodeName: "", Status: fwk.NewStatus(fwk.Unschedulable, "0/1 placements are available, first placement status: scheduling policy's minimum threshold (3) cannot be satisfied: 1 scheduled, 1 unschedulable, 1 not-evaluated")},
				{Pod: heavyPod2, SelectedNodeName: "", Status: fwk.NewStatus(fwk.Unschedulable, "0/1 nodes are available: 1 Insufficient cpu.")},
				{Pod: heavyPod3, SelectedNodeName: "", Status: fwk.NewStatus(fwk.Unschedulable, "0/1 placements are available, first placement status: scheduling policy's minimum threshold (3) cannot be satisfied: 1 scheduled, 1 unschedulable, 1 not-evaluated")},
			},
			expectSnapshotState: map[string]sets.Set[string]{"node1": nil},
		},
		{
			name:               "Failure - composite pod group unschedulable rolls back snapshot reservations",
			nodes:              []*v1.Node{node4CPU},
			podGroups:          []*schedulingv1beta1.PodGroup{leafPG1, leafPG2, leafPG3},
			compositePodGroups: []*schedulingv1beta1.CompositePodGroup{testutils.MakeGangCompositePodGroup(rootCPG.Name, "", 3)},
			pods:               []*v1.Pod{heavyLeafPod1, heavyLeafPod2, heavyLeafPod3},
			opts:               NewScheduleWorkloadOptions(false),
			expectResults: []SchedulingResult{
				{Pod: heavyLeafPod1, SelectedNodeName: "", Status: fwk.NewStatus(fwk.Unschedulable, `ancestor composite pod group "root-cpg" is unschedulable`)},
				{Pod: heavyLeafPod2, SelectedNodeName: "", Status: fwk.NewStatus(fwk.Unschedulable, "0/1 nodes are available: 1 Insufficient cpu.")},
				{Pod: heavyLeafPod3, SelectedNodeName: "", Status: fwk.NewStatus(fwk.Unschedulable, `ancestor composite pod group "root-cpg" is unschedulable`)},
			},
			expectSnapshotState: map[string]sets.Set[string]{"node1": nil},
		},
		{
			name:                "Empty pod list returns nil",
			nodes:               []*v1.Node{node8CPU},
			podGroups:           []*schedulingv1beta1.PodGroup{gangPG},
			compositePodGroups:  nil,
			pods:                nil,
			opts:                NewScheduleWorkloadOptions(false),
			expectResults:       nil,
			expectSnapshotState: map[string]sets.Set[string]{"node1": nil},
		},
		{
			name:                "Validation error - pod not member of any PodGroup",
			nodes:               []*v1.Node{node8CPU},
			podGroups:           []*schedulingv1beta1.PodGroup{gangPG},
			compositePodGroups:  nil,
			pods:                []*v1.Pod{noPGPod},
			opts:                NewScheduleWorkloadOptions(false),
			expectResults:       nil,
			expectSnapshotState: map[string]sets.Set[string]{"node1": nil},
			expectErr:           true,
		},
		{
			name:                "Validation error - pod group not found in snapshot",
			nodes:               []*v1.Node{node8CPU},
			podGroups:           []*schedulingv1beta1.PodGroup{gangPG},
			compositePodGroups:  nil,
			pods:                []*v1.Pod{missingPGPod},
			opts:                NewScheduleWorkloadOptions(false),
			expectResults:       nil,
			expectSnapshotState: map[string]sets.Set[string]{"node1": nil},
			expectErr:           true,
		},
		{
			name:                "Validation error - pods belong to disjoint hierarchies",
			nodes:               []*v1.Node{node8CPU},
			podGroups:           []*schedulingv1beta1.PodGroup{gangPG, disjointPG},
			compositePodGroups:  nil,
			pods:                []*v1.Pod{pod1, disjointPod},
			opts:                NewScheduleWorkloadOptions(false),
			expectResults:       nil,
			expectSnapshotState: map[string]sets.Set[string]{"node1": nil},
			expectErr:           true,
		},
		{
			name:         "Success - assigned pod group member stays scheduled next to the scheduled input pods",
			nodes:        []*v1.Node{node4CPU},
			existingPods: []*v1.Pod{assignedGangPod},
			podGroups:    []*schedulingv1beta1.PodGroup{gangPG},
			pods:         []*v1.Pod{pod1},
			opts:         NewScheduleWorkloadOptions(false),
			expectResults: []SchedulingResult{
				{Pod: pod1, SelectedNodeName: "node1", Status: fwk.NewStatus(fwk.Success)},
			},
			expectSnapshotState: map[string]sets.Set[string]{"node1": sets.New("assigned-pod", "pod1")},
		},
		{
			name:         "DryRun - assigned pod group member stays scheduled while input pods are rolled back",
			nodes:        []*v1.Node{node4CPU},
			existingPods: []*v1.Pod{assignedGangPod},
			podGroups:    []*schedulingv1beta1.PodGroup{gangPG},
			pods:         []*v1.Pod{pod1},
			opts:         NewScheduleWorkloadOptions(true),
			expectResults: []SchedulingResult{
				{Pod: pod1, SelectedNodeName: "node1", Status: fwk.NewStatus(fwk.Success)},
			},
			expectSnapshotState: map[string]sets.Set[string]{"node1": sets.New("assigned-pod")},
		},
		{
			name:                "Error - input pod already tracked in its pod group state leaves the snapshot unchanged",
			nodes:               []*v1.Node{node4CPU},
			existingPods:        []*v1.Pod{assignedGangPod},
			podGroups:           []*schedulingv1beta1.PodGroup{gangPG},
			pods:                []*v1.Pod{pod1, assignedGangPod},
			opts:                NewScheduleWorkloadOptions(false),
			expectResults:       nil,
			expectSnapshotState: map[string]sets.Set[string]{"node1": sets.New("assigned-pod")},
			expectErr:           true,
			expectErrMsg:        "pod default/assigned-pod already exists in pod group state",
		},
		{
			name:            "Success - unscheduled pod group member stays unscheduled while the input pod that doesn't fit is removed",
			nodes:           []*v1.Node{node4CPU},
			podGroups:       []*schedulingv1beta1.PodGroup{gangPG},
			unscheduledPods: []*v1.Pod{pendingGangPod},
			pods:            []*v1.Pod{pod1, pod2, pod3},
			opts:            NewScheduleWorkloadOptions(false),
			expectResults: []SchedulingResult{
				{Pod: pod1, SelectedNodeName: "node1", Status: fwk.NewStatus(fwk.Success)},
				{Pod: pod2, SelectedNodeName: "node1", Status: fwk.NewStatus(fwk.Success)},
			},
			expectSnapshotState: map[string]sets.Set[string]{"node1": sets.New("pod1", "pod2")},
		},
		{
			name:            "DryRun - unscheduled pod group member stays unscheduled while input pods are rolled back",
			nodes:           []*v1.Node{node4CPU},
			podGroups:       []*schedulingv1beta1.PodGroup{gangPG},
			unscheduledPods: []*v1.Pod{pendingGangPod},
			pods:            []*v1.Pod{pod1, pod2},
			opts:            NewScheduleWorkloadOptions(true),
			expectResults: []SchedulingResult{
				{Pod: pod1, SelectedNodeName: "node1", Status: fwk.NewStatus(fwk.Success)},
				{Pod: pod2, SelectedNodeName: "node1", Status: fwk.NewStatus(fwk.Success)},
			},
			expectSnapshotState: map[string]sets.Set[string]{"node1": nil},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			profileMap, snap, err := ft.SetupSnapshotTestWithPodGroups(
				ctx,
				t,
				tt.existingPods,
				tt.nodes,
				tt.podGroups,
				tt.compositePodGroups,
			)
			if err != nil {
				t.Fatalf("SetupSnapshotTestWithPodGroups failed: %v", err)
			}
			cs := New(snap, profileMap, 0)
			for _, pod := range tt.unscheduledPods {
				if err := snap.AddPodGroupMember(pod.DeepCopy()); err != nil {
					t.Fatalf("AddPodGroupMember(%s) failed: %v", pod.Name, err)
				}
			}

			var pods []*v1.Pod
			if tt.pods != nil {
				pods = make([]*v1.Pod, len(tt.pods))
				for i, p := range tt.pods {
					pods[i] = p.DeepCopy()
				}
			}

			result := cs.ScheduleWorkload(ctx, pods, tt.opts)
			if result.Status.IsError() != tt.expectErr {
				t.Fatalf("ScheduleWorkload() error = %v, expectErr %v", result.Status.AsError(), tt.expectErr)
			}
			if tt.expectErrMsg != "" && !strings.Contains(result.Status.Message(), tt.expectErrMsg) {
				t.Errorf("ScheduleWorkload() message: %q, want: %q", result.Status.Message(), tt.expectErrMsg)
			}

			if tt.expectErr {
				if len(result.PodResults) != 0 {
					t.Errorf("expected empty PodResults on error, got %v", result.PodResults)
				}
			} else {
				if len(result.PodResults) != len(tt.expectResults) {
					t.Fatalf("ScheduleWorkload() got %d results, want %d", len(result.PodResults), len(tt.expectResults))
				}
				resultsByPod := make(map[string]SchedulingResult, len(result.PodResults))
				for _, r := range result.PodResults {
					if _, exists := resultsByPod[r.Pod.Name]; exists {
						t.Fatalf("duplicate result for pod %q in PodResults", r.Pod.Name)
					}
					resultsByPod[r.Pod.Name] = r
				}
				for _, want := range tt.expectResults {
					got, ok := resultsByPod[want.Pod.Name]
					if !ok {
						t.Errorf("missing result for pod %q", want.Pod.Name)
						continue
					}
					if got.SelectedNodeName != want.SelectedNodeName {
						t.Errorf("pod %q SelectedNodeName = %q, want %q", want.Pod.Name, got.SelectedNodeName, want.SelectedNodeName)
					}
					if got.Status.Code() != want.Status.Code() {
						t.Errorf("pod %q Status.Code() = %v, want %v", want.Pod.Name, got.Status.Code(), want.Status.Code())
					}
					if wantMsg := want.Status.Message(); wantMsg != "" && got.Status.Message() != wantMsg {
						t.Errorf("pod %q Status.Message() = %q, want %q", want.Pod.Name, got.Status.Message(), wantMsg)
					}
					wantSpecNodeName := want.SelectedNodeName
					if tt.opts.DryRun {
						wantSpecNodeName = ""
					}
					if got.Pod.Spec.NodeName != wantSpecNodeName {
						t.Errorf("pod %q Pod.Spec.NodeName = %q, want %q", want.Pod.Name, got.Pod.Spec.NodeName, wantSpecNodeName)
					}
				}
			}

			ft.VerifySnapshot(t, snap, tt.expectSnapshotState)

			wantScheduled := make(map[string]map[string]string)
			addScheduled := func(pod *v1.Pod, nodeName string) {
				pgName := *pod.Spec.SchedulingGroup.PodGroupName
				if wantScheduled[pgName] == nil {
					wantScheduled[pgName] = make(map[string]string)
				}
				wantScheduled[pgName][pod.Name] = nodeName
			}
			for _, pod := range tt.existingPods {
				if pod.Spec.SchedulingGroup != nil {
					addScheduled(pod, pod.Spec.NodeName)
				}
			}
			if !tt.opts.DryRun {
				for _, want := range tt.expectResults {
					if want.SelectedNodeName != "" {
						addScheduled(want.Pod, want.SelectedNodeName)
					}
				}
			}
			wantUnscheduled := make(map[string][]string)
			for _, pod := range tt.unscheduledPods {
				pgName := *pod.Spec.SchedulingGroup.PodGroupName
				wantUnscheduled[pgName] = append(wantUnscheduled[pgName], pod.Name)
			}
			for _, pg := range tt.podGroups {
				verifyPodGroupState(t, snap, pg.Namespace, pg.Name, wantUnscheduled[pg.Name], wantScheduled[pg.Name])
			}
		})
	}
}

func TestSnapshot_ActionSequences_ScheduleWorkload(t *testing.T) {
	ctx := context.Background()

	node1 := st.MakeNode().Name("node1").Capacity(map[v1.ResourceName]string{
		v1.ResourceCPU:    "4",
		v1.ResourceMemory: "4Gi",
		v1.ResourcePods:   "10",
	}).Obj()

	pg1 := testutils.MakeGangPodGroup("gang-pg1", "", 2)
	pg2 := testutils.MakeGangPodGroup("gang-pg2", "", 2)

	pod1 := testutils.MakePod("pod1", "gang-pg1", "2")
	pod2 := testutils.MakePod("pod2", "gang-pg1", "2")
	pod3 := testutils.MakePod("pod3", "gang-pg2", "2")
	pod4 := testutils.MakePod("pod4", "gang-pg2", "2")

	extraPod := testutils.MakePod("extra-pod", "", "1")

	allPods := []*v1.Pod{pod1, pod2, pod3, pod4, extraPod}

	tests := []struct {
		name  string
		steps []stepFn
	}{
		{
			name: "ScheduleWorkload observes mutations",
			steps: []stepFn{
				schedule([]string{"extra-pod"}, []string{"node1"}, SchedulePodsOptions{}),
				verifySnapshot(map[string]sets.Set[string]{"node1": sets.New("extra-pod")}),
				scheduleWorkload([]string{"pod1", "pod2"}, NewScheduleWorkloadOptions(false) /* expect failure */, false),
				verifySnapshot(map[string]sets.Set[string]{"node1": sets.New("extra-pod")}),
				resetMutations(),
				verifySnapshot(map[string]sets.Set[string]{"node1": sets.New[string]()}),
				scheduleWorkload([]string{"pod1", "pod2"}, NewScheduleWorkloadOptions(false) /* expect success */, true),
				verifySnapshot(map[string]sets.Set[string]{"node1": sets.New("pod1", "pod2")}),
			},
		},
		{
			name: "Transactional ScheduleWorkload reservations are undone on revert",
			steps: []stepFn{
				inTransaction(Revert,
					scheduleWorkload([]string{"pod1", "pod2"}, NewScheduleWorkloadOptions(false) /* expect success */, true),
					verifySnapshot(map[string]sets.Set[string]{"node1": sets.New("pod1", "pod2")}),
					func(t *testing.T, sc *stepContext) {
						verifyPodGroupState(t, sc.snap, pg1.Namespace, pg1.Name, nil, map[string]string{"pod1": "node1", "pod2": "node1"})
					},
				),
				verifySnapshot(map[string]sets.Set[string]{"node1": sets.New[string]()}),
				func(t *testing.T, sc *stepContext) {
					verifyPodGroupState(t, sc.snap, pg1.Namespace, pg1.Name, nil, nil)
				},
			},
		},
		{
			name: "ScheduleWorkload reservations on snapshot are persisted across calls",
			steps: []stepFn{
				scheduleWorkload([]string{"pod1", "pod2"}, NewScheduleWorkloadOptions(false) /* expect success */, true),
				verifySnapshot(map[string]sets.Set[string]{"node1": sets.New("pod1", "pod2")}),
				scheduleWorkload([]string{"pod3", "pod4"}, NewScheduleWorkloadOptions(false) /* expect failure */, false),
				verifySnapshot(map[string]sets.Set[string]{"node1": sets.New("pod1", "pod2")}),
			},
		},
		{
			name: "AddPodGroups and RemovePodGroups integrate with Transaction, ResetMutations, and ScheduleWorkload",
			steps: []stepFn{
				func(t *testing.T, sc *stepContext) {
					pg3 := testutils.MakeGangPodGroup("gang-pg3", "", 1)
					allPGs := []*schedulingv1beta1.PodGroup{pg1, pg2, pg3}
					pod5 := testutils.MakePod("pod5", "gang-pg3", "1")
					sc.pods["pod5"] = pod5

					// Removing pg1 inside a reverted transaction makes pg1 workload fail, then restores pg1 on revert.
					inTransaction(Revert,
						func(t *testing.T, sc *stepContext) {
							if err := sc.cs.RemovePodGroup(ctx, pg1); err != nil {
								t.Fatalf("RemovePodGroup failed: %v", err)
							}
							verifySnapshotPodGroups(t, sc.snap, allPGs, nil, []*schedulingv1beta1.PodGroup{pg2}, nil)
						},
						scheduleWorkload([]string{"pod1", "pod2"}, NewScheduleWorkloadOptions(false), false),
					)(t, sc)
					verifySnapshotPodGroups(t, sc.snap, allPGs, nil, []*schedulingv1beta1.PodGroup{pg1, pg2}, nil)

					// Adding pg3 allows scheduling pod5, and ResetMutations reverts both pod5 and pg3.
					if err := sc.cs.AddPodGroup(ctx, pg3); err != nil {
						t.Fatalf("AddPodGroup failed: %v", err)
					}
					verifySnapshotPodGroups(t, sc.snap, allPGs, nil, []*schedulingv1beta1.PodGroup{pg1, pg2, pg3}, nil)
					scheduleWorkload([]string{"pod5"}, NewScheduleWorkloadOptions(false), true)(t, sc)
					verifySnapshot(map[string]sets.Set[string]{"node1": sets.New("pod5")})(t, sc)

					resetMutations()(t, sc)
					verifySnapshot(map[string]sets.Set[string]{"node1": sets.New[string]()})(t, sc)
					verifySnapshotPodGroups(t, sc.snap, allPGs, nil, []*schedulingv1beta1.PodGroup{pg1, pg2}, nil)
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			podMap := make(map[string]*v1.Pod)
			for _, p := range allPods {
				podMap[p.Name] = p.DeepCopy()
			}

			profileMap, snap, err := ft.SetupSnapshotTestWithPodGroups(
				ctx,
				t,
				nil,
				[]*v1.Node{node1},
				[]*schedulingv1beta1.PodGroup{pg1, pg2},
				nil,
			)
			if err != nil {
				t.Fatalf("SetupSnapshotTestWithPodGroups failed: %v", err)
			}
			cs := New(snap, profileMap, 0)
			sc := &stepContext{
				ctx:     ctx,
				cs:      cs,
				snap:    snap,
				pods:    podMap,
				handles: make(map[string]*Unpreemption),
			}
			for _, step := range tc.steps {
				step(t, sc)
			}
		})
	}
}

// verifySnapshotPodGroups verifies the pod group and composite pod group state of cache.Snapshot
// across the candidate groups in knownPodGroups/knownCompositePodGroups (plus want*).
func verifySnapshotPodGroups(
	t *testing.T,
	snap *cache.Snapshot,
	knownPodGroups []*schedulingv1beta1.PodGroup,
	knownCompositePodGroups []*schedulingv1beta1.CompositePodGroup,
	wantPodGroups []*schedulingv1beta1.PodGroup,
	wantCompositePodGroups []*schedulingv1beta1.CompositePodGroup,
) {
	t.Helper()

	candidatePGs := make(map[fwk.EntityKey]types.NamespacedName, len(knownPodGroups)+len(wantPodGroups))
	for _, pg := range knownPodGroups {
		candidatePGs[fwk.PodGroupKey(pg.Namespace, pg.Name)] = types.NamespacedName{Namespace: pg.Namespace, Name: pg.Name}
	}
	candidateCPGs := make(map[fwk.EntityKey]types.NamespacedName, len(knownCompositePodGroups)+len(wantCompositePodGroups))
	for _, cpg := range knownCompositePodGroups {
		candidateCPGs[fwk.CompositePodGroupKey(cpg.Namespace, cpg.Name)] = types.NamespacedName{Namespace: cpg.Namespace, Name: cpg.Name}
	}

	wantPGMap := make(map[fwk.EntityKey]*schedulingv1beta1.PodGroup, len(wantPodGroups))
	wantChildren := make(map[fwk.EntityKey]sets.Set[fwk.EntityKey])
	for _, pg := range wantPodGroups {
		key := fwk.PodGroupKey(pg.Namespace, pg.Name)
		candidatePGs[key] = types.NamespacedName{Namespace: pg.Namespace, Name: pg.Name}
		wantPGMap[key] = pg
		gotPG, err := snap.PodGroups().Get(pg.Namespace, pg.Name)
		if err != nil {
			t.Errorf("snap.PodGroups().Get(%s, %s) unexpected error: %v", pg.Namespace, pg.Name, err)
		} else if diff := cmp.Diff(pg, gotPG); diff != "" {
			t.Errorf("snap.PodGroups().Get(%s, %s) mismatch (-want +got):\n%s", pg.Namespace, pg.Name, diff)
		}
		if pg.Spec.ParentCompositePodGroupName != nil && *pg.Spec.ParentCompositePodGroupName != "" {
			parentKey := fwk.CompositePodGroupKey(pg.Namespace, *pg.Spec.ParentCompositePodGroupName)
			candidateCPGs[parentKey] = types.NamespacedName{Namespace: pg.Namespace, Name: *pg.Spec.ParentCompositePodGroupName}
			if wantChildren[parentKey] == nil {
				wantChildren[parentKey] = sets.New[fwk.EntityKey]()
			}
			wantChildren[parentKey].Insert(key)
		}
	}
	for key, nn := range candidatePGs {
		if _, ok := wantPGMap[key]; !ok {
			if _, err := snap.PodGroups().Get(nn.Namespace, nn.Name); err == nil {
				t.Errorf("snap.PodGroups().Get(%s, %s) succeeded, want not found error", nn.Namespace, nn.Name)
			}
		}
	}

	wantCPGMap := make(map[fwk.EntityKey]*schedulingv1beta1.CompositePodGroup, len(wantCompositePodGroups))
	for _, cpg := range wantCompositePodGroups {
		key := fwk.CompositePodGroupKey(cpg.Namespace, cpg.Name)
		candidateCPGs[key] = types.NamespacedName{Namespace: cpg.Namespace, Name: cpg.Name}
		wantCPGMap[key] = cpg
		if wantChildren[key] == nil {
			wantChildren[key] = sets.New[fwk.EntityKey]()
		}
		gotCPG, err := snap.CompositePodGroups().Get(cpg.Namespace, cpg.Name)
		if err != nil {
			t.Errorf("snap.CompositePodGroups().Get(%s, %s) unexpected error: %v", cpg.Namespace, cpg.Name, err)
		} else if diff := cmp.Diff(cpg, gotCPG); diff != "" {
			t.Errorf("snap.CompositePodGroups().Get(%s, %s) mismatch (-want +got):\n%s", cpg.Namespace, cpg.Name, diff)
		}
		if cpg.Spec.ParentCompositePodGroupName != nil && *cpg.Spec.ParentCompositePodGroupName != "" {
			parentKey := fwk.CompositePodGroupKey(cpg.Namespace, *cpg.Spec.ParentCompositePodGroupName)
			candidateCPGs[parentKey] = types.NamespacedName{Namespace: cpg.Namespace, Name: *cpg.Spec.ParentCompositePodGroupName}
			if wantChildren[parentKey] == nil {
				wantChildren[parentKey] = sets.New[fwk.EntityKey]()
			}
			wantChildren[parentKey].Insert(key)
		}
	}

	gotChildren := make(map[fwk.EntityKey]sets.Set[fwk.EntityKey])
	for key, nn := range candidateCPGs {
		_, wantCPG := wantCPGMap[key]
		if !wantCPG {
			if _, err := snap.CompositePodGroups().Get(nn.Namespace, nn.Name); err == nil {
				t.Errorf("snap.CompositePodGroups().Get(%s, %s) succeeded, want not found error", nn.Namespace, nn.Name)
			}
		}
		if wantCPG || len(wantChildren[key]) > 0 {
			state, err := snap.CompositePodGroupStates().Get(nn.Namespace, nn.Name)
			if err != nil {
				t.Errorf("snap.CompositePodGroupStates().Get(%s, %s) unexpected error: %v", nn.Namespace, nn.Name, err)
			} else {
				gotChildren[key] = sets.New(state.GetChildren()...)
			}
		} else if _, err := snap.CompositePodGroupStates().Get(nn.Namespace, nn.Name); err == nil {
			t.Errorf("snap.CompositePodGroupStates().Get(%s, %s) succeeded, want not found error", nn.Namespace, nn.Name)
		}
	}
	if diff := cmp.Diff(wantChildren, gotChildren, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("snapshot compositePodGroup children mismatch (-want +got):\n%s", diff)
	}
}

// TestSnapshot_AddPodGroups tests adding PodGroups and CompositePodGroups to ClusterSnapshot.
func TestSnapshot_AddPodGroups(t *testing.T) {
	featuregatetesting.SetFeatureGatesDuringTest(t, utilfeature.DefaultFeatureGate, featuregatetesting.FeatureOverrides{
		features.TopologyAwareWorkloadScheduling: true,
		features.GenericWorkload:                 true,
		features.CompositePodGroup:               true,
	})

	pg1 := testutils.MakeBasicPodGroup("pg1", "")
	pg2 := testutils.MakeBasicPodGroup("pg2", "")
	rootCPG := testutils.MakeBasicCompositePodGroup("root-cpg", "")
	cpg1 := testutils.MakeBasicCompositePodGroup("cpg1", "root-cpg")
	cpg2 := testutils.MakeBasicCompositePodGroup("cpg2", "root-cpg")
	leafPG1 := testutils.MakeBasicPodGroup("leaf-pg1", "cpg1")
	leafPG2 := testutils.MakeBasicPodGroup("leaf-pg2", "cpg1")
	podInPG1 := testutils.MakePod("pod1", "pg1", "1")

	tests := []struct {
		name                   string
		initPods               []*v1.Pod
		initPodGroups          []*schedulingv1beta1.PodGroup
		initCompositePodGroups []*schedulingv1beta1.CompositePodGroup
		addPodGroups           []*schedulingv1beta1.PodGroup
		addCompositePodGroups  []*schedulingv1beta1.CompositePodGroup
		wantPodGroups          []*schedulingv1beta1.PodGroup
		wantCompositePodGroups []*schedulingv1beta1.CompositePodGroup
		wantErr                bool
	}{
		{
			name:          "Add flat pod groups to empty snapshot",
			addPodGroups:  []*schedulingv1beta1.PodGroup{pg1, pg2},
			wantPodGroups: []*schedulingv1beta1.PodGroup{pg1, pg2},
		},
		{
			name:                   "Add hierarchical pod groups and composite pod groups",
			addPodGroups:           []*schedulingv1beta1.PodGroup{leafPG1, leafPG2},
			addCompositePodGroups:  []*schedulingv1beta1.CompositePodGroup{rootCPG, cpg1, cpg2},
			wantPodGroups:          []*schedulingv1beta1.PodGroup{leafPG1, leafPG2},
			wantCompositePodGroups: []*schedulingv1beta1.CompositePodGroup{rootCPG, cpg1, cpg2},
		},
		{
			name:                   "Add child pod group when parent composite pod group already exists",
			initCompositePodGroups: []*schedulingv1beta1.CompositePodGroup{rootCPG, cpg1},
			addPodGroups:           []*schedulingv1beta1.PodGroup{leafPG1},
			wantPodGroups:          []*schedulingv1beta1.PodGroup{leafPG1},
			wantCompositePodGroups: []*schedulingv1beta1.CompositePodGroup{rootCPG, cpg1},
		},
		{
			name:                   "Add parent composite pod group when child pod group already exists",
			initPodGroups:          []*schedulingv1beta1.PodGroup{leafPG1},
			addCompositePodGroups:  []*schedulingv1beta1.CompositePodGroup{cpg1},
			wantPodGroups:          []*schedulingv1beta1.PodGroup{leafPG1},
			wantCompositePodGroups: []*schedulingv1beta1.CompositePodGroup{cpg1},
		},
		{
			name:          "Add pod group when pods belonging to it already exist in snapshot",
			initPods:      []*v1.Pod{podInPG1},
			addPodGroups:  []*schedulingv1beta1.PodGroup{pg1},
			wantPodGroups: []*schedulingv1beta1.PodGroup{pg1},
		},
		{
			name:          "Fallback on error when adding already existing pod group",
			initPodGroups: []*schedulingv1beta1.PodGroup{pg2},
			addPodGroups:  []*schedulingv1beta1.PodGroup{pg1, pg2},
			wantPodGroups: []*schedulingv1beta1.PodGroup{pg2},
			wantErr:       true,
		},
		{
			name:          "Fallback on error when adding duplicate pod groups in same call",
			addPodGroups:  []*schedulingv1beta1.PodGroup{leafPG1, leafPG1},
			wantPodGroups: nil,
			wantErr:       true,
		},
		{
			name:                   "Fallback on error when adding already existing composite pod group rolls back added pod groups and composite pod groups",
			initCompositePodGroups: []*schedulingv1beta1.CompositePodGroup{cpg2},
			addPodGroups:           []*schedulingv1beta1.PodGroup{leafPG1, leafPG2},
			addCompositePodGroups:  []*schedulingv1beta1.CompositePodGroup{rootCPG, cpg1, cpg2},
			wantPodGroups:          nil,
			wantCompositePodGroups: []*schedulingv1beta1.CompositePodGroup{cpg2},
			wantErr:                true,
		},
		{
			name:                   "Fallback on error when adding duplicate composite pod groups in same call rolls back all additions",
			addPodGroups:           []*schedulingv1beta1.PodGroup{leafPG1},
			addCompositePodGroups:  []*schedulingv1beta1.CompositePodGroup{cpg1, cpg1},
			wantPodGroups:          nil,
			wantCompositePodGroups: nil,
			wantErr:                true,
		},
		{
			name:          "Fallback on error preserves pre-existing pods in podGroupState",
			initPods:      []*v1.Pod{podInPG1},
			initPodGroups: []*schedulingv1beta1.PodGroup{pg2},
			addPodGroups:  []*schedulingv1beta1.PodGroup{pg1, pg2},
			wantPodGroups: []*schedulingv1beta1.PodGroup{pg2},
			wantErr:       true,
		},
	}

	allPGs := []*schedulingv1beta1.PodGroup{pg1, pg2, leafPG1, leafPG2}
	allCPGs := []*schedulingv1beta1.CompositePodGroup{rootCPG, cpg1, cpg2}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			snap := cache.NewTestSnapshotWithPodGroups(tc.initPods, nil, tc.initPodGroups, tc.initCompositePodGroups)
			cs := New(snap, nil, 0)

			err := cs.Transaction(t.Context(), func() (TransactionResult, error) {
				for _, cpg := range tc.addCompositePodGroups {
					if err := cs.AddCompositePodGroup(t.Context(), cpg); err != nil {
						return Revert, err
					}
				}
				for _, pg := range tc.addPodGroups {
					if err := cs.AddPodGroup(t.Context(), pg); err != nil {
						return Revert, err
					}
				}
				return Commit, nil
			})
			if (err != nil) != tc.wantErr {
				t.Fatalf("Add operations error = %v, wantErr %v", err, tc.wantErr)
			}

			verifySnapshotPodGroups(t, snap, allPGs, allCPGs, tc.wantPodGroups, tc.wantCompositePodGroups)

			if len(tc.initPods) > 0 {
				pgState, err := snap.PodGroupStates().Get(podInPG1.Namespace, "pg1")
				if err != nil {
					t.Fatalf("expected pod group state for pg1 to exist, got error: %v", err)
				}
				if pgState.AllPodsCount() != len(tc.initPods) {
					t.Errorf("expected AllPodsCount() = %d, got %d", len(tc.initPods), pgState.AllPodsCount())
				}
			}
		})
	}
}

// TestSnapshot_RemovePodGroups tests removing PodGroups and CompositePodGroups from ClusterSnapshot.
func TestSnapshot_RemovePodGroups(t *testing.T) {
	featuregatetesting.SetFeatureGatesDuringTest(t, utilfeature.DefaultFeatureGate, featuregatetesting.FeatureOverrides{
		features.TopologyAwareWorkloadScheduling: true,
		features.GenericWorkload:                 true,
		features.CompositePodGroup:               true,
	})

	pg1 := testutils.MakeBasicPodGroup("pg1", "")
	pg2 := testutils.MakeBasicPodGroup("pg2", "")
	rootCPG := testutils.MakeBasicCompositePodGroup("root-cpg", "")
	cpg1 := testutils.MakeBasicCompositePodGroup("cpg1", "root-cpg")
	cpg2 := testutils.MakeBasicCompositePodGroup("cpg2", "root-cpg")
	leafPG1 := testutils.MakeBasicPodGroup("leaf-pg1", "cpg1")
	leafPG2 := testutils.MakeBasicPodGroup("leaf-pg2", "cpg1")
	podInPG1 := testutils.MakePod("pod1", "pg1", "1")

	tests := []struct {
		name                    string
		initPods                []*v1.Pod
		initPodGroups           []*schedulingv1beta1.PodGroup
		initCompositePodGroups  []*schedulingv1beta1.CompositePodGroup
		removePodGroups         []*schedulingv1beta1.PodGroup
		removeCompositePodGroup []*schedulingv1beta1.CompositePodGroup
		wantPodGroups           []*schedulingv1beta1.PodGroup
		wantCompositePodGroups  []*schedulingv1beta1.CompositePodGroup
		wantErr                 bool
	}{
		{
			name:            "Remove flat pod groups",
			initPodGroups:   []*schedulingv1beta1.PodGroup{pg1, pg2},
			removePodGroups: []*schedulingv1beta1.PodGroup{pg1, pg2},
			wantPodGroups:   nil,
		},
		{
			name:                    "Remove entire hierarchy of pod groups and composite pod groups",
			initPodGroups:           []*schedulingv1beta1.PodGroup{leafPG1, leafPG2},
			initCompositePodGroups:  []*schedulingv1beta1.CompositePodGroup{rootCPG, cpg1, cpg2},
			removePodGroups:         []*schedulingv1beta1.PodGroup{leafPG1, leafPG2},
			removeCompositePodGroup: []*schedulingv1beta1.CompositePodGroup{rootCPG, cpg1, cpg2},
			wantPodGroups:           nil,
			wantCompositePodGroups:  nil,
		},
		{
			name:                   "Remove child pod group unlinks it from parent composite pod group",
			initPodGroups:          []*schedulingv1beta1.PodGroup{leafPG1, leafPG2},
			initCompositePodGroups: []*schedulingv1beta1.CompositePodGroup{rootCPG, cpg1},
			removePodGroups:        []*schedulingv1beta1.PodGroup{leafPG1},
			wantPodGroups:          []*schedulingv1beta1.PodGroup{leafPG2},
			wantCompositePodGroups: []*schedulingv1beta1.CompositePodGroup{rootCPG, cpg1},
		},
		{
			name:                   "Remove child pod group using lightweight lookup object unlinks it from parent composite pod group",
			initPodGroups:          []*schedulingv1beta1.PodGroup{leafPG1, leafPG2},
			initCompositePodGroups: []*schedulingv1beta1.CompositePodGroup{rootCPG, cpg1},
			removePodGroups: []*schedulingv1beta1.PodGroup{
				{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: leafPG1.Namespace,
						Name:      leafPG1.Name,
					},
				},
			},
			wantPodGroups:          []*schedulingv1beta1.PodGroup{leafPG2},
			wantCompositePodGroups: []*schedulingv1beta1.CompositePodGroup{rootCPG, cpg1},
		},
		{
			name:                   "Fallback on error when removing with lightweight object restores full original pod group",
			initPodGroups:          []*schedulingv1beta1.PodGroup{leafPG1},
			initCompositePodGroups: []*schedulingv1beta1.CompositePodGroup{rootCPG, cpg1},
			removePodGroups: []*schedulingv1beta1.PodGroup{
				{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: leafPG1.Namespace,
						Name:      leafPG1.Name,
					},
				},
				pg2,
			},
			wantPodGroups:          []*schedulingv1beta1.PodGroup{leafPG1},
			wantCompositePodGroups: []*schedulingv1beta1.CompositePodGroup{rootCPG, cpg1},
			wantErr:                true,
		},
		{
			name:                   "Remove child composite pod group using lightweight lookup object unlinks it from parent composite pod group",
			initCompositePodGroups: []*schedulingv1beta1.CompositePodGroup{rootCPG, cpg1, cpg2},
			removeCompositePodGroup: []*schedulingv1beta1.CompositePodGroup{
				{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: cpg1.Namespace,
						Name:      cpg1.Name,
					},
				},
			},
			wantCompositePodGroups: []*schedulingv1beta1.CompositePodGroup{rootCPG, cpg2},
		},
		{
			name:                   "Fallback on error when removing with lightweight object restores full original composite pod group",
			initCompositePodGroups: []*schedulingv1beta1.CompositePodGroup{rootCPG, cpg1},
			removeCompositePodGroup: []*schedulingv1beta1.CompositePodGroup{
				{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: cpg1.Namespace,
						Name:      cpg1.Name,
					},
				},
				cpg2,
			},
			wantCompositePodGroups: []*schedulingv1beta1.CompositePodGroup{rootCPG, cpg1},
			wantErr:                true,
		},
		{
			name:                    "Remove parent composite pod group while child pod group remains",
			initPodGroups:           []*schedulingv1beta1.PodGroup{leafPG1},
			initCompositePodGroups:  []*schedulingv1beta1.CompositePodGroup{cpg1},
			removeCompositePodGroup: []*schedulingv1beta1.CompositePodGroup{cpg1},
			wantPodGroups:           []*schedulingv1beta1.PodGroup{leafPG1},
			wantCompositePodGroups:  nil,
		},
		{
			name:            "Remove pod group while its pods still exist in snapshot keeps podGroupState",
			initPods:        []*v1.Pod{podInPG1},
			initPodGroups:   []*schedulingv1beta1.PodGroup{pg1},
			removePodGroups: []*schedulingv1beta1.PodGroup{pg1},
			wantPodGroups:   nil,
		},
		{
			name:            "Fallback on error when removing non-existent pod group restores previously removed pod groups",
			initPodGroups:   []*schedulingv1beta1.PodGroup{pg1},
			removePodGroups: []*schedulingv1beta1.PodGroup{pg1, pg2},
			wantPodGroups:   []*schedulingv1beta1.PodGroup{pg1},
			wantErr:         true,
		},
		{
			name:            "Fallback on error when removing same pod group twice in one call",
			initPodGroups:   []*schedulingv1beta1.PodGroup{pg1},
			removePodGroups: []*schedulingv1beta1.PodGroup{pg1, pg1},
			wantPodGroups:   []*schedulingv1beta1.PodGroup{pg1},
			wantErr:         true,
		},
		{
			name:                    "Fallback on error when removing non-existent composite pod group restores removed pod groups and composite pod groups",
			initPodGroups:           []*schedulingv1beta1.PodGroup{leafPG1, leafPG2},
			initCompositePodGroups:  []*schedulingv1beta1.CompositePodGroup{rootCPG, cpg1},
			removePodGroups:         []*schedulingv1beta1.PodGroup{leafPG1, leafPG2},
			removeCompositePodGroup: []*schedulingv1beta1.CompositePodGroup{rootCPG, cpg1, cpg2},
			wantPodGroups:           []*schedulingv1beta1.PodGroup{leafPG1, leafPG2},
			wantCompositePodGroups:  []*schedulingv1beta1.CompositePodGroup{rootCPG, cpg1},
			wantErr:                 true,
		},
		{
			name:                    "Fallback on error when removing same composite pod group twice in one call",
			initPodGroups:           []*schedulingv1beta1.PodGroup{leafPG1},
			initCompositePodGroups:  []*schedulingv1beta1.CompositePodGroup{cpg1},
			removePodGroups:         []*schedulingv1beta1.PodGroup{leafPG1},
			removeCompositePodGroup: []*schedulingv1beta1.CompositePodGroup{cpg1, cpg1},
			wantPodGroups:           []*schedulingv1beta1.PodGroup{leafPG1},
			wantCompositePodGroups:  []*schedulingv1beta1.CompositePodGroup{cpg1},
			wantErr:                 true,
		},
	}

	allPGs := []*schedulingv1beta1.PodGroup{pg1, pg2, leafPG1, leafPG2}
	allCPGs := []*schedulingv1beta1.CompositePodGroup{rootCPG, cpg1, cpg2}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			snap := cache.NewTestSnapshotWithPodGroups(tc.initPods, nil, tc.initPodGroups, tc.initCompositePodGroups)
			cs := New(snap, nil, 0)

			err := cs.Transaction(t.Context(), func() (TransactionResult, error) {
				for _, pg := range tc.removePodGroups {
					if err := cs.RemovePodGroup(t.Context(), pg); err != nil {
						return Revert, err
					}
				}
				for _, cpg := range tc.removeCompositePodGroup {
					if err := cs.RemoveCompositePodGroup(t.Context(), cpg); err != nil {
						return Revert, err
					}
				}
				return Commit, nil
			})
			if (err != nil) != tc.wantErr {
				t.Fatalf("Remove operations error = %v, wantErr %v", err, tc.wantErr)
			}

			verifySnapshotPodGroups(t, snap, allPGs, allCPGs, tc.wantPodGroups, tc.wantCompositePodGroups)

			if len(tc.initPods) > 0 {
				pgState, err := snap.PodGroupStates().Get(podInPG1.Namespace, "pg1")
				if err != nil {
					t.Fatalf("expected pod group state for pg1 to exist, got error: %v", err)
				}
				if pgState.AllPodsCount() != len(tc.initPods) {
					t.Errorf("expected AllPodsCount() = %d, got %d", len(tc.initPods), pgState.AllPodsCount())
				}
			}
		})
	}
}

func TestSnapshot_PodGroupDeepCopyIsolation(t *testing.T) {
	featuregatetesting.SetFeatureGatesDuringTest(t, utilfeature.DefaultFeatureGate, featuregatetesting.FeatureOverrides{
		features.TopologyAwareWorkloadScheduling: true,
		features.GenericWorkload:                 true,
		features.CompositePodGroup:               true,
	})

	rootCPG := testutils.MakeBasicCompositePodGroup("root-cpg", "")
	childPG := testutils.MakeGangPodGroup("pg1", "root-cpg", 2)
	childCPG := testutils.MakeGangCompositePodGroup("cpg1", "root-cpg", 2)

	tests := []struct {
		name                   string
		initPodGroups          []*schedulingv1beta1.PodGroup
		initCompositePodGroups []*schedulingv1beta1.CompositePodGroup
		// op runs the snapshot operation and returns the caller-held group to mutate afterward.
		op                     func(ctx context.Context, cs *ClusterSnapshot, snap *cache.Snapshot) (*fwk.GenericPodGroup, error)
		wantPodGroups          []*schedulingv1beta1.PodGroup
		wantCompositePodGroups []*schedulingv1beta1.CompositePodGroup
	}{
		{
			name:                   "AddPodGroup",
			initCompositePodGroups: []*schedulingv1beta1.CompositePodGroup{rootCPG},
			op: func(ctx context.Context, cs *ClusterSnapshot, _ *cache.Snapshot) (*fwk.GenericPodGroup, error) {
				input := childPG.DeepCopy()
				return fwk.NewGenericPodGroup(input), cs.AddPodGroup(ctx, input)
			},
			wantPodGroups:          []*schedulingv1beta1.PodGroup{childPG},
			wantCompositePodGroups: []*schedulingv1beta1.CompositePodGroup{rootCPG},
		},
		{
			name:                   "RemovePodGroup",
			initPodGroups:          []*schedulingv1beta1.PodGroup{childPG},
			initCompositePodGroups: []*schedulingv1beta1.CompositePodGroup{rootCPG},
			op: func(ctx context.Context, cs *ClusterSnapshot, snap *cache.Snapshot) (*fwk.GenericPodGroup, error) {
				stored, err := snap.PodGroups().Get(childPG.Namespace, childPG.Name)
				if err != nil {
					return nil, err
				}
				return fwk.NewGenericPodGroup(stored), cs.RemovePodGroup(ctx, stored)
			},
			wantCompositePodGroups: []*schedulingv1beta1.CompositePodGroup{rootCPG},
		},
		{
			name:                   "AddCompositePodGroup",
			initCompositePodGroups: []*schedulingv1beta1.CompositePodGroup{rootCPG},
			op: func(ctx context.Context, cs *ClusterSnapshot, _ *cache.Snapshot) (*fwk.GenericPodGroup, error) {
				input := childCPG.DeepCopy()
				return fwk.NewGenericCompositePodGroup(input), cs.AddCompositePodGroup(ctx, input)
			},
			wantCompositePodGroups: []*schedulingv1beta1.CompositePodGroup{rootCPG, childCPG},
		},
		{
			name:                   "RemoveCompositePodGroup",
			initCompositePodGroups: []*schedulingv1beta1.CompositePodGroup{rootCPG, childCPG},
			op: func(ctx context.Context, cs *ClusterSnapshot, snap *cache.Snapshot) (*fwk.GenericPodGroup, error) {
				stored, err := snap.CompositePodGroups().Get(childCPG.Namespace, childCPG.Name)
				if err != nil {
					return nil, err
				}
				return fwk.NewGenericCompositePodGroup(stored), cs.RemoveCompositePodGroup(ctx, stored)
			},
			wantCompositePodGroups: []*schedulingv1beta1.CompositePodGroup{rootCPG},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Seed copies so mutating a stored pointer leaves the shared fixtures in tc.init* intact.
			initPGCopies := make([]*schedulingv1beta1.PodGroup, len(tc.initPodGroups))
			for i, p := range tc.initPodGroups {
				initPGCopies[i] = p.DeepCopy()
			}
			initCPGCopies := make([]*schedulingv1beta1.CompositePodGroup, len(tc.initCompositePodGroups))
			for i, c := range tc.initCompositePodGroups {
				initCPGCopies[i] = c.DeepCopy()
			}
			snap := cache.NewTestSnapshotWithPodGroups(nil, nil, initPGCopies, initCPGCopies)
			cs := New(snap, nil, 0)

			target, err := tc.op(t.Context(), cs, snap)
			if err != nil {
				t.Fatalf("operation unexpected error: %v", err)
			}
			switch {
			case target.PodGroup != nil && target.PodGroup.Spec.SchedulingPolicy.Gang != nil:
				target.PodGroup.Spec.SchedulingPolicy.Gang.MinCount++
			case target.CompositePodGroup != nil && target.CompositePodGroup.Spec.SchedulingPolicy.Gang != nil:
				target.CompositePodGroup.Spec.SchedulingPolicy.Gang.MinGroupCount++
			default:
				t.Fatalf("expected gang pod group or composite pod group, got %+v", target)
			}
			parent := target.GetParentCompositePodGroupName()
			if parent == nil || *parent == "" {
				t.Fatalf("expected non-empty parent composite pod group on %s", target.GetKey())
			}
			*parent += "-mutated"

			knownPGs := slices.Concat(tc.initPodGroups, tc.wantPodGroups)
			knownCPGs := slices.Concat(tc.initCompositePodGroups, tc.wantCompositePodGroups)
			verifySnapshotPodGroups(t, snap, knownPGs, knownCPGs, tc.wantPodGroups, tc.wantCompositePodGroups)

			if err := cs.ResetMutations(); err != nil {
				t.Fatalf("ResetMutations() unexpected error: %v", err)
			}
			verifySnapshotPodGroups(t, snap, knownPGs, knownCPGs, tc.initPodGroups, tc.initCompositePodGroups)
		})
	}
}

func TestSnapshot_PodGroupFeatureGatesDisabled(t *testing.T) {
	pg := testutils.MakeBasicPodGroup("pg1", "")
	cpg := testutils.MakeBasicCompositePodGroup("cpg1", "")

	t.Run("GenericWorkload disabled rejects AddPodGroup and RemovePodGroup", func(t *testing.T) {
		featuregatetesting.SetFeatureGatesDuringTest(t, utilfeature.DefaultFeatureGate, featuregatetesting.FeatureOverrides{
			features.GenericWorkload: false,
		})
		cs := New(cache.NewEmptySnapshot(), nil, 0)
		if err := cs.AddPodGroup(t.Context(), pg); err == nil || !strings.Contains(err.Error(), "generic workload feature gate is disabled") {
			t.Errorf("AddPodGroup() err = %v, want generic workload disabled error", err)
		}
		if err := cs.RemovePodGroup(t.Context(), pg); err == nil || !strings.Contains(err.Error(), "generic workload feature gate is disabled") {
			t.Errorf("RemovePodGroup() err = %v, want generic workload disabled error", err)
		}
		if cs.stateVersionForPreemption != 0 {
			t.Errorf("stateVersionForPreemption = %d, want 0", cs.stateVersionForPreemption)
		}
	})

	t.Run("CompositePodGroup disabled rejects AddCompositePodGroup and RemoveCompositePodGroup", func(t *testing.T) {
		featuregatetesting.SetFeatureGatesDuringTest(t, utilfeature.DefaultFeatureGate, featuregatetesting.FeatureOverrides{
			features.GenericWorkload:   true,
			features.CompositePodGroup: false,
		})
		cs := New(cache.NewEmptySnapshot(), nil, 0)
		if err := cs.AddCompositePodGroup(t.Context(), cpg); err == nil || !strings.Contains(err.Error(), "composite pod group feature gate is disabled") {
			t.Errorf("AddCompositePodGroup() err = %v, want composite pod group disabled error", err)
		}
		if err := cs.RemoveCompositePodGroup(t.Context(), cpg); err == nil || !strings.Contains(err.Error(), "composite pod group feature gate is disabled") {
			t.Errorf("RemoveCompositePodGroup() err = %v, want composite pod group disabled error", err)
		}
		if cs.stateVersionForPreemption != 0 {
			t.Errorf("stateVersionForPreemption = %d, want 0", cs.stateVersionForPreemption)
		}
	})
}

type testVictim struct {
	name     string
	pods     []*v1.Pod
	quotaCPU int64
}

func (v *testVictim) Pods() []*v1.Pod {
	return v.pods
}

func victimCPU(v PreemptionVictim) int64 {
	var total int64
	if tv, ok := v.(*testVictim); ok {
		total += tv.quotaCPU
	}
	for _, p := range v.Pods() {
		for _, c := range p.Spec.Containers {
			cpu := c.Resources.Requests[v1.ResourceCPU]
			total += cpu.Value()
		}
	}
	return total
}

type cpuPreemptionFilter struct {
	availableCPU   int64
	requiredCPU    int64
	activeVictims  map[PreemptionVictim]bool
	preemptCalls   int
	unpreemptCalls int
	mayFitCalls    int
}

func newCPUPreemptionFilter(availableCPU, requiredCPU int64) *cpuPreemptionFilter {
	return &cpuPreemptionFilter{
		availableCPU:  availableCPU,
		requiredCPU:   requiredCPU,
		activeVictims: make(map[PreemptionVictim]bool),
	}
}

func (f *cpuPreemptionFilter) PreemptVictim(v PreemptionVictim) {
	f.preemptCalls++
	f.activeVictims[v] = true
	f.availableCPU += victimCPU(v)
}

func (f *cpuPreemptionFilter) UnpreemptVictim(v PreemptionVictim) {
	f.unpreemptCalls++
	delete(f.activeVictims, v)
	f.availableCPU -= victimCPU(v)
}

func (f *cpuPreemptionFilter) MayFit() bool {
	f.mayFitCalls++
	return f.availableCPU >= f.requiredCPU
}

func makeScheduledTestPod(name, nodeName, podGroupName, cpu string) *v1.Pod {
	p := testutils.MakePod(name, podGroupName, cpu)
	p.Spec.NodeName = nodeName
	return p
}

func victimNames(victims []PreemptionVictim) []string {
	if len(victims) == 0 {
		return nil
	}
	names := make([]string, 0, len(victims))
	for _, v := range victims {
		if tv, ok := v.(*testVictim); ok {
			names = append(names, tv.name)
		} else {
			names = append(names, fmt.Sprintf("%T", v))
		}
	}
	return names
}

func TestScheduleWorkload_Preemption(t *testing.T) {
	ctx := context.Background()

	node6CPU := st.MakeNode().Name("node1").Capacity(map[v1.ResourceName]string{
		v1.ResourceCPU:    "6",
		v1.ResourceMemory: "8Gi",
		v1.ResourcePods:   "10",
	}).Obj()

	node6CPU2 := st.MakeNode().Name("node2").Capacity(map[v1.ResourceName]string{
		v1.ResourceCPU:    "6",
		v1.ResourceMemory: "8Gi",
		v1.ResourcePods:   "10",
	}).Obj()

	node8CPU := st.MakeNode().Name("node1").Capacity(map[v1.ResourceName]string{
		v1.ResourceCPU:    "8",
		v1.ResourceMemory: "8Gi",
		v1.ResourcePods:   "10",
	}).Obj()

	gangPG := testutils.MakeGangPodGroup("gang-pg", "", 2)

	v1Pod2CPU := makeScheduledTestPod("v1-pod", "node1", "", "2")
	v2Pod2CPU := makeScheduledTestPod("v2-pod", "node1", "", "2")
	v3Pod2CPU := makeScheduledTestPod("v3-pod", "node1", "", "2")

	vSmallPod := makeScheduledTestPod("v-small-pod", "node1", "", "1")
	vMedPod := makeScheduledTestPod("v-med-pod", "node1", "", "3")
	vHighPod := makeScheduledTestPod("v-high-pod", "node1", "", "1")

	vMultiPod1 := makeScheduledTestPod("v-multi-1", "node1", "", "2")
	vMultiPod2 := makeScheduledTestPod("v-multi-2", "node1", "", "2")
	vMultiSmallPod1 := makeScheduledTestPod("v-multi-s1", "node1", "", "1")
	vMultiSmallPod2 := makeScheduledTestPod("v-multi-s2", "node1", "", "1")
	vSinglePod := makeScheduledTestPod("v-single-1", "node1", "", "4")

	vCommittedPod := makeScheduledTestPod("v-committed", "node1", "", "2")

	vMed2CPUPod := makeScheduledTestPod("v-med2-pod", "node1", "", "2")
	vLarge3CPUPod := makeScheduledTestPod("v-large3-pod", "node1", "", "3")

	v0Pod := makeScheduledTestPod("v0-pod", "node1", "", "1")
	v1Pod1CPU := makeScheduledTestPod("v1-1cpu-pod", "node1", "", "1")
	v2Pod1CPU := makeScheduledTestPod("v2-1cpu-pod", "node1", "", "1")
	v3Pod1CPU := makeScheduledTestPod("v3-1cpu-pod", "node1", "", "1")
	v4Pod2CPU := makeScheduledTestPod("v4-2cpu-pod", "node1", "", "2")
	v5PodNode2 := makeScheduledTestPod("v5-pod", "node2", "", "2")
	v6PodNode2 := makeScheduledTestPod("v6-pod", "node2", "", "2")
	v7PodNode2 := makeScheduledTestPod("v7-pod", "node2", "", "2")

	tests := []struct {
		name                     string
		nodes                    []*v1.Node
		existingPods             []*v1.Pod
		workloadPods             []*v1.Pod
		buildOpts                func() (ScheduleWorkloadOptions, *cpuPreemptionFilter)
		wantStatusCode           fwk.Code
		wantScheduled            bool
		wantWaitingForPreemption bool
		wantVictimNames          []string
		expectSnapshotState      map[string]sets.Set[string]
		wantError                bool
		wantEmptyPodResults      bool
	}{
		{
			name:         "Workload fits without preemption when sufficient capacity is free",
			nodes:        []*v1.Node{node8CPU},
			existingPods: []*v1.Pod{v1Pod2CPU, v2Pod2CPU},
			workloadPods: []*v1.Pod{
				testutils.MakePod("w-pod1", "gang-pg", "2"),
				testutils.MakePod("w-pod2", "gang-pg", "2"),
			},
			buildOpts: func() (ScheduleWorkloadOptions, *cpuPreemptionFilter) {
				vic1 := &testVictim{name: "v1", pods: []*v1.Pod{v1Pod2CPU}}
				vic2 := &testVictim{name: "v2", pods: []*v1.Pod{v2Pod2CPU}}
				f := newCPUPreemptionFilter(4, 4)
				return ScheduleWorkloadOptions{
					WorkloadPreemptionOptions: WorkloadPreemptionOptions{
						PotentialVictims: slices.Values([]PreemptionVictim{vic1, vic2}),
						PreemptionFilter: f,
					},
				}, f
			},
			wantStatusCode:           fwk.Success,
			wantScheduled:            true,
			wantWaitingForPreemption: false,
			wantVictimNames:          nil,
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": sets.New("v1-pod", "v2-pod", "w-pod1", "w-pod2"),
			},
		},
		{
			name:         "PreemptionFilter with MayFit false initially triggers preemption and reprieval even when node capacity is free",
			nodes:        []*v1.Node{node8CPU},
			existingPods: []*v1.Pod{vSmallPod, vMedPod, vHighPod},
			workloadPods: []*v1.Pod{
				testutils.MakePod("w-pod1", "gang-pg", "1"),
				testutils.MakePod("w-pod2", "gang-pg", "1"),
			},
			buildOpts: func() (ScheduleWorkloadOptions, *cpuPreemptionFilter) {
				vSmall := &testVictim{name: "vSmall", pods: []*v1.Pod{vSmallPod}}
				vMed := &testVictim{name: "vMed", pods: []*v1.Pod{vMedPod}}
				vHigh := &testVictim{name: "vHigh", pods: []*v1.Pod{vHighPod}}
				f := newCPUPreemptionFilter(0, 3)
				return ScheduleWorkloadOptions{
					WorkloadPreemptionOptions: WorkloadPreemptionOptions{
						PotentialVictims: slices.Values([]PreemptionVictim{vSmall, vMed, vHigh}),
						PreemptionFilter: f,
					},
				}, f
			},
			wantStatusCode:           fwk.Unschedulable,
			wantScheduled:            true,
			wantWaitingForPreemption: true,
			wantVictimNames:          []string{"vMed"},
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": sets.New("v-small-pod", "v-med-pod", "v-high-pod"),
			},
		},
		{
			name:         "Workload fits after preempting subset of PotentialVictims and reprieves unneeded victim more preferred for preemption when a victim less preferred for preemption suffices",
			nodes:        []*v1.Node{node6CPU},
			existingPods: []*v1.Pod{vSmallPod, vMedPod, vHighPod},
			workloadPods: []*v1.Pod{
				testutils.MakePod("w-pod1", "gang-pg", "2"),
				testutils.MakePod("w-pod2", "gang-pg", "2"),
			},
			buildOpts: func() (ScheduleWorkloadOptions, *cpuPreemptionFilter) {
				vSmall := &testVictim{name: "vSmall", pods: []*v1.Pod{vSmallPod}}
				vMed := &testVictim{name: "vMed", pods: []*v1.Pod{vMedPod}}
				vHigh := &testVictim{name: "vHigh", pods: []*v1.Pod{vHighPod}}
				f := newCPUPreemptionFilter(0, 3)
				return ScheduleWorkloadOptions{
					WorkloadPreemptionOptions: WorkloadPreemptionOptions{
						PotentialVictims: slices.Values([]PreemptionVictim{vSmall, vMed, vHigh}),
						PreemptionFilter: f,
					},
				}, f
			},
			wantStatusCode:           fwk.Unschedulable,
			wantScheduled:            true,
			wantWaitingForPreemption: true,
			wantVictimNames:          []string{"vMed"},
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": sets.New("v-small-pod", "v-med-pod", "v-high-pod"),
			},
		},
		{
			name:         "nil PreemptionFilter locates minimal fitting prefix with exponential and binary search and reprieves unneeded victims",
			nodes:        []*v1.Node{node6CPU},
			existingPods: []*v1.Pod{vSmallPod, vMedPod, vHighPod},
			workloadPods: []*v1.Pod{
				testutils.MakePod("w-pod1", "gang-pg", "2"),
				testutils.MakePod("w-pod2", "gang-pg", "2"),
			},
			buildOpts: func() (ScheduleWorkloadOptions, *cpuPreemptionFilter) {
				vSmall := &testVictim{name: "vSmall", pods: []*v1.Pod{vSmallPod}}
				vMed := &testVictim{name: "vMed", pods: []*v1.Pod{vMedPod}}
				vHigh := &testVictim{name: "vHigh", pods: []*v1.Pod{vHighPod}}
				return ScheduleWorkloadOptions{
					WorkloadPreemptionOptions: WorkloadPreemptionOptions{
						PotentialVictims: slices.Values([]PreemptionVictim{vSmall, vMed, vHigh}),
						PreemptionFilter: nil,
					},
				}, nil
			},
			wantStatusCode:           fwk.Unschedulable,
			wantScheduled:            true,
			wantWaitingForPreemption: true,
			wantVictimNames:          []string{"vMed"},
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": sets.New("v-small-pod", "v-med-pod", "v-high-pod"),
			},
		},
		{
			name:         "ShouldAttemptReprieval passes MayFit while reprieveVictim rejects at node Filter level",
			nodes:        []*v1.Node{node6CPU},
			existingPods: []*v1.Pod{vSmallPod, vMed2CPUPod, vLarge3CPUPod},
			workloadPods: []*v1.Pod{
				testutils.MakePod("w-pod1", "gang-pg", "2"),
				testutils.MakePod("w-pod2", "gang-pg", "2"),
			},
			buildOpts: func() (ScheduleWorkloadOptions, *cpuPreemptionFilter) {
				vSmall := &testVictim{name: "vSmall", pods: []*v1.Pod{vSmallPod}}
				vMed := &testVictim{name: "vMed2", pods: []*v1.Pod{vMed2CPUPod}}
				vLarge := &testVictim{name: "vLarge3", pods: []*v1.Pod{vLarge3CPUPod}}
				// Filter requires 3 CPU, whereas node1 needs 4 CPU freed.
				// Try 1 pulls [vSmall(1), vMed2(2)] = 3 CPU -> MayFit=true, fails node fit.
				// Try 2 pulls [vSmall(1), vMed2(2), vLarge3(3)] = 6 CPU -> MayFit=true, succeeds node fit.
				// Reprieve pass probes vLarge3 (remaining 3 CPU >= 3 -> MayFit=true, rejected by node Filter),
				// then reprieves vMed2 (remaining 4 CPU >= 3 -> MayFit=true, accepted by node Filter),
				// then probes vSmall (remaining 3 CPU >= 3 -> MayFit=true, rejected by node Filter).
				f := newCPUPreemptionFilter(0, 3)
				return ScheduleWorkloadOptions{
					WorkloadPreemptionOptions: WorkloadPreemptionOptions{
						PotentialVictims: slices.Values([]PreemptionVictim{vSmall, vMed, vLarge}),
						PreemptionFilter: f,
					},
				}, f
			},
			wantStatusCode:           fwk.Unschedulable,
			wantScheduled:            true,
			wantWaitingForPreemption: true,
			wantVictimNames:          []string{"vLarge3", "vSmall"},
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": sets.New("v-small-pod", "v-med2-pod", "v-large3-pod"),
			},
		},
		{
			name:         "Multi-pod PreemptionVictim is preempted atomically",
			nodes:        []*v1.Node{node8CPU},
			existingPods: []*v1.Pod{vMultiPod1, vMultiPod2, vSinglePod},
			workloadPods: []*v1.Pod{
				testutils.MakePod("w-pod1", "gang-pg", "2"),
				testutils.MakePod("w-pod2", "gang-pg", "2"),
			},
			buildOpts: func() (ScheduleWorkloadOptions, *cpuPreemptionFilter) {
				vMulti := &testVictim{name: "vMulti", pods: []*v1.Pod{vMultiPod1, vMultiPod2}}
				vSingle := &testVictim{name: "vSingle", pods: []*v1.Pod{vSinglePod}}
				f := newCPUPreemptionFilter(0, 4)
				return ScheduleWorkloadOptions{
					WorkloadPreemptionOptions: WorkloadPreemptionOptions{
						PotentialVictims: slices.Values([]PreemptionVictim{vMulti, vSingle}),
						PreemptionFilter: f,
					},
				}, f
			},
			wantStatusCode:           fwk.Unschedulable,
			wantScheduled:            true,
			wantWaitingForPreemption: true,
			wantVictimNames:          []string{"vMulti"},
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": sets.New("v-multi-1", "v-multi-2", "v-single-1"),
			},
		},
		{
			name:         "Multi-pod PreemptionVictim is restored atomically when reprieved",
			nodes:        []*v1.Node{node6CPU},
			existingPods: []*v1.Pod{vMultiSmallPod1, vMultiSmallPod2, vSinglePod},
			workloadPods: []*v1.Pod{
				testutils.MakePod("w-pod1", "gang-pg", "2"),
				testutils.MakePod("w-pod2", "gang-pg", "2"),
			},
			buildOpts: func() (ScheduleWorkloadOptions, *cpuPreemptionFilter) {
				vMulti := &testVictim{name: "vMulti", pods: []*v1.Pod{vMultiSmallPod1, vMultiSmallPod2}}
				vSingle := &testVictim{name: "vSingle", pods: []*v1.Pod{vSinglePod}}
				f := newCPUPreemptionFilter(0, 4)
				return ScheduleWorkloadOptions{
					WorkloadPreemptionOptions: WorkloadPreemptionOptions{
						PotentialVictims: slices.Values([]PreemptionVictim{vMulti, vSingle}),
						PreemptionFilter: f,
					},
				}, f
			},
			wantStatusCode:           fwk.Unschedulable,
			wantScheduled:            true,
			wantWaitingForPreemption: true,
			wantVictimNames:          []string{"vSingle"},
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": sets.New("v-multi-s1", "v-multi-s2", "v-single-1"),
			},
		},
		{
			name:         "CommittedVictims suffice without touching PotentialVictims and set WaitingForPreemption",
			nodes:        []*v1.Node{node8CPU},
			existingPods: []*v1.Pod{v1Pod2CPU, v2Pod2CPU},
			workloadPods: []*v1.Pod{
				testutils.MakePod("w-pod1", "gang-pg", "2"),
				testutils.MakePod("w-pod2", "gang-pg", "2"),
			},
			buildOpts: func() (ScheduleWorkloadOptions, *cpuPreemptionFilter) {
				vCommitted := &testVictim{name: "vCommitted", pods: []*v1.Pod{vCommittedPod}}
				vic1 := &testVictim{name: "v1", pods: []*v1.Pod{v1Pod2CPU}}
				vic2 := &testVictim{name: "v2", pods: []*v1.Pod{v2Pod2CPU}}
				f := newCPUPreemptionFilter(2, 4)
				f.PreemptVictim(vCommitted)
				return ScheduleWorkloadOptions{
					WorkloadPreemptionOptions: WorkloadPreemptionOptions{
						CommittedVictims: []PreemptionVictim{vCommitted},
						PotentialVictims: slices.Values([]PreemptionVictim{vic1, vic2}),
						PreemptionFilter: f,
					},
				}, f
			},
			wantStatusCode:           fwk.Unschedulable,
			wantScheduled:            true,
			wantWaitingForPreemption: true,
			wantVictimNames:          nil,
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": sets.New("v1-pod", "v2-pod"),
			},
		},
		{
			name:         "CommittedVictims combined with PotentialVictims returns only newly preempted victims in PreemptionVictims",
			nodes:        []*v1.Node{node8CPU},
			existingPods: []*v1.Pod{v1Pod2CPU, v2Pod2CPU, v3Pod2CPU},
			workloadPods: []*v1.Pod{
				testutils.MakePod("w-pod1", "gang-pg", "2"),
				testutils.MakePod("w-pod2", "gang-pg", "2"),
			},
			buildOpts: func() (ScheduleWorkloadOptions, *cpuPreemptionFilter) {
				vCommitted := &testVictim{name: "vCommitted", pods: []*v1.Pod{vCommittedPod}}
				vic1 := &testVictim{name: "v1", pods: []*v1.Pod{v1Pod2CPU}}
				vic2 := &testVictim{name: "v2", pods: []*v1.Pod{v2Pod2CPU}}
				vic3 := &testVictim{name: "v3", pods: []*v1.Pod{v3Pod2CPU}}
				f := newCPUPreemptionFilter(0, 4)
				f.PreemptVictim(vCommitted)
				return ScheduleWorkloadOptions{
					WorkloadPreemptionOptions: WorkloadPreemptionOptions{
						CommittedVictims: []PreemptionVictim{vCommitted},
						PotentialVictims: slices.Values([]PreemptionVictim{vic1, vic2, vic3}),
						PreemptionFilter: f,
					},
				}, f
			},
			wantStatusCode:           fwk.Unschedulable,
			wantScheduled:            true,
			wantWaitingForPreemption: true,
			wantVictimNames:          []string{"v1"},
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": sets.New("v1-pod", "v2-pod", "v3-pod"),
			},
		},
		{
			name: "Workload avoids node with CommittedVictims when another node has free capacity",
			nodes: []*v1.Node{
				node6CPU,
				node6CPU2,
			},
			existingPods: nil,
			workloadPods: []*v1.Pod{
				testutils.MakePod("w-pod1", "gang-pg", "2"),
				testutils.MakePod("w-pod2", "gang-pg", "2"),
			},
			buildOpts: func() (ScheduleWorkloadOptions, *cpuPreemptionFilter) {
				vCommittedNode2 := &testVictim{name: "vCommittedNode2", pods: []*v1.Pod{v5PodNode2}}
				return ScheduleWorkloadOptions{
					WorkloadPreemptionOptions: WorkloadPreemptionOptions{
						CommittedVictims: []PreemptionVictim{vCommittedNode2},
					},
				}, nil
			},
			wantStatusCode:           fwk.Success,
			wantScheduled:            true,
			wantWaitingForPreemption: false,
			wantVictimNames:          nil,
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": sets.New("w-pod1", "w-pod2"),
				"node2": nil,
			},
		},
		{
			name: "Workload fits on node without CommittedVictims but waits for preemption when PreemptionFilter only passes thanks to CommittedVictims",
			nodes: []*v1.Node{
				node6CPU,
				st.MakeNode().Name("node2").Capacity(map[v1.ResourceName]string{
					v1.ResourceCPU:    "2",
					v1.ResourceMemory: "8Gi",
					v1.ResourcePods:   "10",
				}).Obj(),
			},
			existingPods: nil,
			workloadPods: []*v1.Pod{
				testutils.MakePod("w-pod1", "gang-pg", "3"),
				testutils.MakePod("w-pod2", "gang-pg", "3"),
			},
			buildOpts: func() (ScheduleWorkloadOptions, *cpuPreemptionFilter) {
				vCommittedNode2 := &testVictim{name: "vCommittedNode2", pods: []*v1.Pod{v5PodNode2}}
				// Available external quota is 2 CPU without vCommittedNode2 (insufficient for required 4 CPU),
				// and 4 CPU only after vCommittedNode2 (2 CPU) is preempted.
				f := newCPUPreemptionFilter(2, 4)
				f.PreemptVictim(vCommittedNode2)
				return ScheduleWorkloadOptions{
					WorkloadPreemptionOptions: WorkloadPreemptionOptions{
						CommittedVictims: []PreemptionVictim{vCommittedNode2},
						PreemptionFilter: f,
					},
				}, f
			},
			wantStatusCode:           fwk.Unschedulable,
			wantScheduled:            true,
			wantWaitingForPreemption: true,
			wantVictimNames:          nil,
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": nil,
				"node2": nil,
			},
		},
		{
			name: "Workload fits without waiting and preserves CommittedVictims in PreemptionFilter when PreemptionFilter passes without CommittedVictims",
			nodes: []*v1.Node{
				node6CPU,
				node6CPU2,
			},
			existingPods: nil,
			workloadPods: []*v1.Pod{
				testutils.MakePod("w-pod1", "gang-pg", "2"),
				testutils.MakePod("w-pod2", "gang-pg", "2"),
			},
			buildOpts: func() (ScheduleWorkloadOptions, *cpuPreemptionFilter) {
				vCommittedNode2 := &testVictim{name: "vCommittedNode2", pods: []*v1.Pod{v5PodNode2}}
				f := newCPUPreemptionFilter(4, 4)
				f.PreemptVictim(vCommittedNode2)
				return ScheduleWorkloadOptions{
					WorkloadPreemptionOptions: WorkloadPreemptionOptions{
						CommittedVictims: []PreemptionVictim{vCommittedNode2},
						PreemptionFilter: f,
					},
				}, f
			},
			wantStatusCode:           fwk.Success,
			wantScheduled:            true,
			wantWaitingForPreemption: false,
			wantVictimNames:          nil,
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": sets.New("w-pod1", "w-pod2"),
				"node2": nil,
			},
		},
		{
			name:         "Workload fails after exhausting all PotentialVictims and rolls back all snapshot mutations",
			nodes:        []*v1.Node{node6CPU},
			existingPods: []*v1.Pod{v1Pod2CPU, v2Pod2CPU},
			workloadPods: []*v1.Pod{
				testutils.MakePod("w-heavy1", "gang-pg", "4"),
				testutils.MakePod("w-heavy2", "gang-pg", "4"),
			},
			buildOpts: func() (ScheduleWorkloadOptions, *cpuPreemptionFilter) {
				vCommitted := &testVictim{name: "vCommitted", pods: []*v1.Pod{vCommittedPod}}
				vic1 := &testVictim{name: "v1", pods: []*v1.Pod{v1Pod2CPU}}
				vic2 := &testVictim{name: "v2", pods: []*v1.Pod{v2Pod2CPU}}
				f := newCPUPreemptionFilter(0, 4)
				f.PreemptVictim(vCommitted)
				return ScheduleWorkloadOptions{
					WorkloadPreemptionOptions: WorkloadPreemptionOptions{
						CommittedVictims: []PreemptionVictim{vCommitted},
						PotentialVictims: slices.Values([]PreemptionVictim{vic1, vic2}),
						PreemptionFilter: f,
					},
				}, f
			},
			wantStatusCode:           fwk.Unschedulable,
			wantScheduled:            false,
			wantWaitingForPreemption: false,
			wantVictimNames:          nil,
			wantEmptyPodResults:      true,
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": sets.New("v1-pod", "v2-pod"),
			},
		},
		{
			name:         "DryRun with preemption returns scheduled result and PreemptionVictims while reverting all snapshot mutations",
			nodes:        []*v1.Node{node6CPU},
			existingPods: []*v1.Pod{vSmallPod, vMedPod, vHighPod},
			workloadPods: []*v1.Pod{
				testutils.MakePod("w-pod1", "gang-pg", "2"),
				testutils.MakePod("w-pod2", "gang-pg", "2"),
			},
			buildOpts: func() (ScheduleWorkloadOptions, *cpuPreemptionFilter) {
				vSmall := &testVictim{name: "vSmall", pods: []*v1.Pod{vSmallPod}}
				vMed := &testVictim{name: "vMed", pods: []*v1.Pod{vMedPod}}
				vHigh := &testVictim{name: "vHigh", pods: []*v1.Pod{vHighPod}}
				f := newCPUPreemptionFilter(0, 3)
				return ScheduleWorkloadOptions{
					CommonSchedulingOptions: CommonSchedulingOptions{DryRun: true},
					WorkloadPreemptionOptions: WorkloadPreemptionOptions{
						PotentialVictims: slices.Values([]PreemptionVictim{vSmall, vMed, vHigh}),
						PreemptionFilter: f,
					},
				}, f
			},
			wantStatusCode:           fwk.Unschedulable,
			wantScheduled:            true,
			wantWaitingForPreemption: true,
			wantVictimNames:          []string{"vMed"},
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": sets.New("v-small-pod", "v-med-pod", "v-high-pod"),
			},
		},
		{
			name:         "Insufficient CommittedVictims with nil PotentialVictims returns Unschedulable without panicking",
			nodes:        []*v1.Node{node6CPU},
			existingPods: []*v1.Pod{v1Pod2CPU, v2Pod2CPU},
			workloadPods: []*v1.Pod{
				testutils.MakePod("w-heavy1", "gang-pg", "4"),
				testutils.MakePod("w-heavy2", "gang-pg", "4"),
			},
			buildOpts: func() (ScheduleWorkloadOptions, *cpuPreemptionFilter) {
				vCommitted := &testVictim{name: "vCommitted", pods: []*v1.Pod{vCommittedPod}}
				return ScheduleWorkloadOptions{
					WorkloadPreemptionOptions: WorkloadPreemptionOptions{
						CommittedVictims: []PreemptionVictim{vCommitted},
						PotentialVictims: nil,
					},
				}, nil
			},
			wantStatusCode:           fwk.Unschedulable,
			wantScheduled:            false,
			wantWaitingForPreemption: false,
			wantVictimNames:          nil,
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": sets.New("v1-pod", "v2-pod"),
			},
		},
		{
			name:         "CommittedVictims with nil entry returns error",
			nodes:        []*v1.Node{node8CPU},
			existingPods: []*v1.Pod{v1Pod2CPU, v2Pod2CPU, v3Pod2CPU},
			workloadPods: []*v1.Pod{
				testutils.MakePod("w-pod1", "gang-pg", "2"),
				testutils.MakePod("w-pod2", "gang-pg", "2"),
			},
			buildOpts: func() (ScheduleWorkloadOptions, *cpuPreemptionFilter) {
				vCommitted := &testVictim{name: "vCommitted", pods: []*v1.Pod{vCommittedPod}}
				vic1 := &testVictim{name: "v1", pods: []*v1.Pod{v1Pod2CPU}}
				vic2 := &testVictim{name: "v2", pods: []*v1.Pod{v2Pod2CPU}}
				committed := []PreemptionVictim{
					nil, vCommitted,
				}
				return ScheduleWorkloadOptions{
					WorkloadPreemptionOptions: WorkloadPreemptionOptions{
						CommittedVictims: committed,
						PotentialVictims: slices.Values([]PreemptionVictim{vic1, vic2}),
					},
				}, nil
			},
			wantStatusCode:           fwk.Error,
			wantScheduled:            false,
			wantWaitingForPreemption: false,
			wantVictimNames:          nil,
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": sets.New("v1-pod", "v2-pod", "v3-pod"),
			},
			wantError: true,
		},
		{
			name: "Exponential and binary search narrows prefix to 5 victims before reprieval and preserves victims less preferred for preemption on node2",
			nodes: []*v1.Node{
				node6CPU,
				node6CPU2,
			},
			existingPods: []*v1.Pod{
				v0Pod,
				v1Pod1CPU,
				v2Pod1CPU,
				v3Pod1CPU,
				v4Pod2CPU,
				v5PodNode2,
				v6PodNode2,
				v7PodNode2,
			},
			workloadPods: []*v1.Pod{
				testutils.MakePod("w-pod1", "gang-pg", "3"),
				testutils.MakePod("w-pod2", "gang-pg", "2"),
			},
			buildOpts: func() (ScheduleWorkloadOptions, *cpuPreemptionFilter) {
				victims := []PreemptionVictim{
					&testVictim{name: "v0", pods: []*v1.Pod{v0Pod}},
					&testVictim{name: "v1", pods: []*v1.Pod{v1Pod1CPU}},
					&testVictim{name: "v2", pods: []*v1.Pod{v2Pod1CPU}},
					&testVictim{name: "v3", pods: []*v1.Pod{v3Pod1CPU}},
					&testVictim{name: "v4", pods: []*v1.Pod{v4Pod2CPU}},
					&testVictim{name: "v5", pods: []*v1.Pod{v5PodNode2}},
					&testVictim{name: "v6", pods: []*v1.Pod{v6PodNode2}},
					&testVictim{name: "v7", pods: []*v1.Pod{v7PodNode2}},
				}
				f := newCPUPreemptionFilter(0, 1)
				return ScheduleWorkloadOptions{
					WorkloadPreemptionOptions: WorkloadPreemptionOptions{
						PotentialVictims: slices.Values(victims),
						PreemptionFilter: f,
					},
				}, f
			},
			wantStatusCode:           fwk.Unschedulable,
			wantScheduled:            true,
			wantWaitingForPreemption: true,
			wantVictimNames:          []string{"v0", "v1", "v2", "v4"},
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": sets.New("v0-pod", "v1-1cpu-pod", "v2-1cpu-pod", "v3-1cpu-pod", "v4-2cpu-pod"),
				"node2": sets.New("v5-pod", "v6-pod", "v7-pod"),
			},
		},
		{
			name:         "Zero-pod PotentialVictims satisfy PreemptionFilter and unneeded zero-pod victims are reprieved",
			nodes:        []*v1.Node{node6CPU},
			existingPods: nil,
			workloadPods: []*v1.Pod{
				testutils.MakePod("w-pod1", "gang-pg", "2"),
				testutils.MakePod("w-pod2", "gang-pg", "2"),
			},
			buildOpts: func() (ScheduleWorkloadOptions, *cpuPreemptionFilter) {
				vNilSmall := &testVictim{name: "vNilSmall", pods: nil, quotaCPU: 1}
				vEmptyMed := &testVictim{name: "vEmptyMed", pods: []*v1.Pod{}, quotaCPU: 3}
				vEmptyHigh := &testVictim{name: "vEmptyHigh", pods: []*v1.Pod{}, quotaCPU: 2}
				f := newCPUPreemptionFilter(1, 4)
				return ScheduleWorkloadOptions{
					WorkloadPreemptionOptions: WorkloadPreemptionOptions{
						PotentialVictims: slices.Values([]PreemptionVictim{vNilSmall, vEmptyMed, vEmptyHigh}),
						PreemptionFilter: f,
					},
				}, f
			},
			wantStatusCode:           fwk.Unschedulable,
			wantScheduled:            true,
			wantWaitingForPreemption: true,
			wantVictimNames:          []string{"vEmptyMed"},
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": nil,
			},
		},
		{
			name:         "Mixed pod-bearing and zero-pod PotentialVictims preempt both to satisfy node capacity and PreemptionFilter while sparing unneeded victims",
			nodes:        []*v1.Node{node6CPU},
			existingPods: []*v1.Pod{v1Pod2CPU, v2Pod2CPU},
			workloadPods: []*v1.Pod{
				testutils.MakePod("w-pod1", "gang-pg", "2"),
				testutils.MakePod("w-pod2", "gang-pg", "2"),
			},
			buildOpts: func() (ScheduleWorkloadOptions, *cpuPreemptionFilter) {
				vSmallPodless := &testVictim{name: "vSmallPodless", pods: nil, quotaCPU: 2}
				vic1 := &testVictim{name: "v1", pods: []*v1.Pod{v1Pod2CPU}}
				vMedPodless := &testVictim{name: "vMedPodless", pods: []*v1.Pod{}, quotaCPU: 3}
				vic2 := &testVictim{name: "v2", pods: []*v1.Pod{v2Pod2CPU}}
				f := newCPUPreemptionFilter(0, 5)
				return ScheduleWorkloadOptions{
					WorkloadPreemptionOptions: WorkloadPreemptionOptions{
						PotentialVictims: slices.Values([]PreemptionVictim{vSmallPodless, vic1, vMedPodless, vic2}),
						PreemptionFilter: f,
					},
				}, f
			},
			wantStatusCode:           fwk.Unschedulable,
			wantScheduled:            true,
			wantWaitingForPreemption: true,
			wantVictimNames:          []string{"v1", "vMedPodless"},
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": sets.New("v1-pod", "v2-pod"),
			},
		},
		{
			name:         "Zero-pod PotentialVictims with nil PreemptionFilter are reprieved while pod-bearing victim is kept",
			nodes:        []*v1.Node{node6CPU},
			existingPods: []*v1.Pod{vSmallPod, vMedPod},
			workloadPods: []*v1.Pod{
				testutils.MakePod("w-pod1", "gang-pg", "2"),
				testutils.MakePod("w-pod2", "gang-pg", "2"),
			},
			buildOpts: func() (ScheduleWorkloadOptions, *cpuPreemptionFilter) {
				vNilPods := &testVictim{name: "vNilPods", pods: nil, quotaCPU: 2}
				vMed := &testVictim{name: "vMed", pods: []*v1.Pod{vMedPod}}
				vEmptyPods := &testVictim{name: "vEmptyPods", pods: []*v1.Pod{}, quotaCPU: 2}
				return ScheduleWorkloadOptions{
					WorkloadPreemptionOptions: WorkloadPreemptionOptions{
						PotentialVictims: slices.Values([]PreemptionVictim{vNilPods, vMed, vEmptyPods}),
						PreemptionFilter: nil,
					},
				}, nil
			},
			wantStatusCode:           fwk.Unschedulable,
			wantScheduled:            true,
			wantWaitingForPreemption: true,
			wantVictimNames:          []string{"vMed"},
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": sets.New("v-small-pod", "v-med-pod"),
			},
		},
		{
			name:         "Zero-pod CommittedVictims suffice in Pass 2 without touching PotentialVictims when PreemptionFilter requires their quota",
			nodes:        []*v1.Node{node6CPU},
			existingPods: []*v1.Pod{v1Pod2CPU},
			workloadPods: []*v1.Pod{
				testutils.MakePod("w-pod1", "gang-pg", "2"),
				testutils.MakePod("w-pod2", "gang-pg", "2"),
			},
			buildOpts: func() (ScheduleWorkloadOptions, *cpuPreemptionFilter) {
				vCommittedNil := &testVictim{name: "vCommittedNil", pods: nil, quotaCPU: 1}
				vCommittedEmpty := &testVictim{name: "vCommittedEmpty", pods: []*v1.Pod{}, quotaCPU: 2}
				f := newCPUPreemptionFilter(1, 4)
				f.PreemptVictim(vCommittedNil)
				f.PreemptVictim(vCommittedEmpty)
				return ScheduleWorkloadOptions{
					WorkloadPreemptionOptions: WorkloadPreemptionOptions{
						CommittedVictims: []PreemptionVictim{vCommittedNil, vCommittedEmpty},
						PotentialVictims: func(yield func(PreemptionVictim) bool) {
							panic("PotentialVictims should not be pulled when CommittedVictims suffice")
						},
						PreemptionFilter: f,
					},
				}, f
			},
			wantStatusCode:           fwk.Unschedulable,
			wantScheduled:            true,
			wantWaitingForPreemption: true,
			wantVictimNames:          nil,
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": sets.New("v1-pod"),
			},
		},
		{
			name:         "Zero-pod CommittedVictims allow Pass 1 Success on single node when PreemptionFilter passes without them",
			nodes:        []*v1.Node{node6CPU},
			existingPods: nil,
			workloadPods: []*v1.Pod{
				testutils.MakePod("w-pod1", "gang-pg", "2"),
				testutils.MakePod("w-pod2", "gang-pg", "2"),
			},
			buildOpts: func() (ScheduleWorkloadOptions, *cpuPreemptionFilter) {
				vCommittedPodless := &testVictim{name: "vCommittedPodless", pods: nil, quotaCPU: 2}
				f := newCPUPreemptionFilter(4, 4)
				f.PreemptVictim(vCommittedPodless)
				return ScheduleWorkloadOptions{
					WorkloadPreemptionOptions: WorkloadPreemptionOptions{
						CommittedVictims: []PreemptionVictim{vCommittedPodless},
						PreemptionFilter: f,
					},
				}, f
			},
			wantStatusCode:           fwk.Success,
			wantScheduled:            true,
			wantWaitingForPreemption: false,
			wantVictimNames:          nil,
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": sets.New("w-pod1", "w-pod2"),
			},
		},
		{
			name:         "Zero-pod CommittedVictims combined with PotentialVictims returns only newly preempted victims in PreemptionVictims",
			nodes:        []*v1.Node{node6CPU},
			existingPods: []*v1.Pod{v1Pod2CPU, v2Pod2CPU},
			workloadPods: []*v1.Pod{
				testutils.MakePod("w-pod1", "gang-pg", "2"),
				testutils.MakePod("w-pod2", "gang-pg", "2"),
			},
			buildOpts: func() (ScheduleWorkloadOptions, *cpuPreemptionFilter) {
				vCommittedPodless := &testVictim{name: "vCommittedPodless", pods: []*v1.Pod{}, quotaCPU: 2}
				vic1 := &testVictim{name: "v1", pods: []*v1.Pod{v1Pod2CPU}}
				vic2 := &testVictim{name: "v2", pods: []*v1.Pod{v2Pod2CPU}}
				f := newCPUPreemptionFilter(0, 4)
				f.PreemptVictim(vCommittedPodless)
				return ScheduleWorkloadOptions{
					WorkloadPreemptionOptions: WorkloadPreemptionOptions{
						CommittedVictims: []PreemptionVictim{vCommittedPodless},
						PotentialVictims: slices.Values([]PreemptionVictim{vic1, vic2}),
						PreemptionFilter: f,
					},
				}, f
			},
			wantStatusCode:           fwk.Unschedulable,
			wantScheduled:            true,
			wantWaitingForPreemption: true,
			wantVictimNames:          []string{"v1"},
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": sets.New("v1-pod", "v2-pod"),
			},
		},
		{
			name:         "Zero-pod CommittedVictims and zero-pod PotentialVictims fail when node lacks capacity and propagate Pass 2 failure results",
			nodes:        []*v1.Node{node6CPU},
			existingPods: []*v1.Pod{v1Pod2CPU, v2Pod2CPU},
			workloadPods: []*v1.Pod{
				testutils.MakePod("w-pod1", "gang-pg", "2"),
				testutils.MakePod("w-pod2", "gang-pg", "2"),
			},
			buildOpts: func() (ScheduleWorkloadOptions, *cpuPreemptionFilter) {
				vCommittedPodless := &testVictim{name: "vCommittedPodless", pods: nil, quotaCPU: 2}
				vPotentialPodless := &testVictim{name: "vPotentialPodless", pods: []*v1.Pod{}, quotaCPU: 2}
				f := newCPUPreemptionFilter(2, 4)
				f.PreemptVictim(vCommittedPodless)
				return ScheduleWorkloadOptions{
					WorkloadPreemptionOptions: WorkloadPreemptionOptions{
						CommittedVictims: []PreemptionVictim{vCommittedPodless},
						PotentialVictims: slices.Values([]PreemptionVictim{vPotentialPodless}),
						PreemptionFilter: f,
					},
				}, f
			},
			wantStatusCode:           fwk.Unschedulable,
			wantScheduled:            false,
			wantWaitingForPreemption: false,
			wantVictimNames:          nil,
			expectSnapshotState: map[string]sets.Set[string]{
				"node1": sets.New("v1-pod", "v2-pod"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			profileMap, snap, err := ft.SetupSnapshotTestWithPodGroups(
				ctx,
				t,
				tt.existingPods,
				tt.nodes,
				[]*schedulingv1beta1.PodGroup{gangPG},
				nil,
			)
			if err != nil {
				t.Fatalf("SetupSnapshotTestWithPodGroups failed: %v", err)
			}
			cs := New(snap, profileMap, 0)

			opts, filter := tt.buildOpts()
			result := cs.ScheduleWorkload(ctx, tt.workloadPods, opts)
			if result.Status.IsError() != tt.wantError {
				t.Fatalf("ScheduleWorkload() error = %v, wantErr %v", result.Status.AsError(), tt.wantError)
			}

			if result.Status.Code() != tt.wantStatusCode {
				t.Fatalf("ScheduleWorkload() Status.Code() = %v, want %v (status: %v)", result.Status.Code(), tt.wantStatusCode, result.Status)
			}

			if result.WaitingForPreemption != tt.wantWaitingForPreemption {
				t.Errorf("ScheduleWorkload() WaitingForPreemption = %v, want %v", result.WaitingForPreemption, tt.wantWaitingForPreemption)
			}

			gotVictims := victimNames(result.PreemptionVictims)
			if diff := cmp.Diff(tt.wantVictimNames, gotVictims, cmpopts.SortSlices(func(a, b string) bool { return a < b })); diff != "" {
				t.Errorf("PreemptionVictims mismatch (-want +got):\n%s", diff)
			}

			if tt.wantScheduled {
				if len(result.PodResults) != len(tt.workloadPods) {
					t.Fatalf("ScheduleWorkload() len(PodResults) = %d, want %d", len(result.PodResults), len(tt.workloadPods))
				}
				wantSpecNodeName := ""
				if result.Status.IsSuccess() && !opts.DryRun {
					wantSpecNodeName = "node1"
				}
				for _, pRes := range result.PodResults {
					if !pRes.Status.IsSuccess() {
						t.Errorf("pod %s expected success, got %v", pRes.Pod.Name, pRes.Status)
					}
					if pRes.SelectedNodeName != "node1" {
						t.Errorf("pod %s SelectedNodeName = %q, want \"node1\"", pRes.Pod.Name, pRes.SelectedNodeName)
					}
					if pRes.Pod.Spec.NodeName != wantSpecNodeName {
						t.Errorf("pod %s Spec.NodeName = %q, want %q", pRes.Pod.Name, pRes.Pod.Spec.NodeName, wantSpecNodeName)
					}
				}
				if filter != nil {
					wantActive := len(result.PreemptionVictims) + len(opts.CommittedVictims)
					if len(filter.activeVictims) != wantActive {
						t.Errorf("filter activeVictims count = %d, want %d", len(filter.activeVictims), wantActive)
					}
					for _, v := range opts.CommittedVictims {
						if !filter.activeVictims[v] {
							t.Errorf("expected committed victim %v to remain active in PreemptionFilter", victimNames([]PreemptionVictim{v}))
						}
					}
					for _, v := range result.PreemptionVictims {
						if !filter.activeVictims[v] {
							t.Errorf("expected preempted victim %v to be active in PreemptionFilter", victimNames([]PreemptionVictim{v}))
						}
					}
				}
			} else if tt.wantError || tt.wantEmptyPodResults {
				if len(result.PodResults) != 0 {
					t.Errorf("expected empty PodResults, got %v", result.PodResults)
				}
			} else {
				if len(result.PodResults) == 0 {
					t.Fatalf("expected non-empty PodResults on unschedulable workload")
				}
				for _, pRes := range result.PodResults {
					if pRes.Status.IsSuccess() {
						t.Errorf("pod %s expected failure status, got %v", pRes.Pod.Name, pRes.Status)
					}
					if pRes.Status.Message() == "" {
						t.Errorf("pod %s expected non-empty status message", pRes.Pod.Name)
					}
					if pRes.SelectedNodeName != "" {
						t.Errorf("pod %s expected empty SelectedNodeName on failure, got %q", pRes.Pod.Name, pRes.SelectedNodeName)
					}
					if pRes.Pod.Spec.NodeName != "" {
						t.Errorf("pod %s expected empty Spec.NodeName on failure, got %q", pRes.Pod.Name, pRes.Pod.Spec.NodeName)
					}
				}
			}

			ft.VerifySnapshot(t, snap, tt.expectSnapshotState)

			wantScheduled := make(map[string]string)
			if tt.wantStatusCode == fwk.Success && !opts.DryRun {
				for _, pod := range tt.workloadPods {
					wantScheduled[pod.Name] = "node1"
				}
			}
			verifyPodGroupState(t, snap, gangPG.Namespace, gangPG.Name, nil, wantScheduled)
		})
	}
}

// fakePlacementGeneratePlugin scripts PlacementGenerate per ScheduleWorkload pass (Pass 1..3 at index 0..2)
// and counts calls per pass; Success/nil passes parentPlacement through, else returns a clone of the status.
type fakePlacementGeneratePlugin struct {
	passStatuses [3]*fwk.Status
	isPass2      func() bool
	inPass3      bool
	calls        [3]int
}

var _ fwk.PlacementGeneratePlugin = &fakePlacementGeneratePlugin{}

func (p *fakePlacementGeneratePlugin) Name() string { return "FakePlacementGenerate" }

func (p *fakePlacementGeneratePlugin) GeneratePlacements(_ context.Context, _ fwk.PodGroupCycleState, _ fwk.PodGroupInfo, parentPlacement *fwk.Placement) (*fwk.GeneratePlacementsResult, *fwk.Status) {
	// Pass 3 sets inPass3 based on PotentialVictims iterator state; before Pass 3, isPass2 reports whether CommittedVictims are active in PreemptionFilter.
	passIdx := 0
	if p.inPass3 {
		passIdx = 2
	} else if p.isPass2 != nil && p.isPass2() {
		passIdx = 1
	}
	p.calls[passIdx]++
	// Fail loudly if a pass repeats.
	if p.calls[passIdx] > 1 {
		return nil, fwk.AsStatus(fmt.Errorf("unexpected repeated PlacementGenerate call in pass %d", passIdx+1))
	}
	scripted := p.passStatuses[passIdx]
	if !scripted.IsSuccess() {
		// Clone so the framework's WithPlugin mutation does not alter shared test table fixtures.
		return nil, scripted.Clone()
	}
	return &fwk.GeneratePlacementsResult{Placements: []*fwk.Placement{parentPlacement}}, nil
}

func TestScheduleWorkload_PreservesPassFailureResults(t *testing.T) {
	// node1 holds vPotentialPod (2 of 6 CPU), leaving 4 CPU free so the 2x2-CPU gang fits unless rejected.
	node6CPU := st.MakeNode().Name("node1").Capacity(map[v1.ResourceName]string{
		v1.ResourceCPU:    "6",
		v1.ResourceMemory: "8Gi",
		v1.ResourcePods:   "10",
	}).Obj()
	gangPG := testutils.MakeGangPodGroup("gang-pg", "", 2)
	vPotentialPod := makeScheduledTestPod("v-potential", "node1", "", "2")
	vPotential := &testVictim{name: "vPotential", pods: []*v1.Pod{vPotentialPod}}
	// vCommitted targets node1 but is excluded from existing pods since callers preempt it beforehand.
	vCommitted := &testVictim{name: "vCommitted", pods: []*v1.Pod{makeScheduledTestPod("v-committed", "node1", "", "2")}}

	// Shared statuses carry pass-specific messages so assertions pinpoint which pass produced the result.
	allowPlacement := fwk.NewStatus(fwk.Success)
	pass1Err := fwk.AsStatus(errors.New("pass 1 placement error"))
	pass1Unresolvable := fwk.NewStatus(fwk.UnschedulableAndUnresolvable, "pass 1 unresolvable rejection")
	pass1Unschedulable := fwk.NewStatus(fwk.Unschedulable, "pass 1 unschedulable rejection")
	pass2Err := fwk.AsStatus(errors.New("pass 2 placement error"))
	pass2Unresolvable := fwk.NewStatus(fwk.UnschedulableAndUnresolvable, "pass 2 unresolvable rejection")
	pass2Unschedulable := fwk.NewStatus(fwk.Unschedulable, "pass 2 unschedulable rejection")
	pass3Unschedulable := fwk.NewStatus(fwk.Unschedulable, "pass 3 unschedulable rejection")

	// Every case wires PotentialVictims so unexpected fallthrough into Pass 3 fails loudly instead of returning early.
	tests := []struct {
		name                         string
		includeCommittedVictims      bool
		skipPass1ViaPreemptionFilter bool
		// passStatuses scripts Pass 1..3; nil asserts that pass never calls PlacementGenerate.
		passStatuses [3]*fwk.Status
		wantStatus   *fwk.Status
	}{
		{
			name:                    "Pass 1 Error short-circuits before Pass 2 and Pass 3",
			includeCommittedVictims: true,
			passStatuses:            [3]*fwk.Status{pass1Err, nil, nil},
			wantStatus:              pass1Err,
		},
		// Non-error terminal rejection in Pass 1 populates PodResults while still skipping Pass 2 and Pass 3.
		{
			name:                    "Pass 1 UnschedulableAndUnresolvable short-circuits before Pass 2 and Pass 3 and propagates Pass 1 PodResults",
			includeCommittedVictims: true,
			passStatuses:            [3]*fwk.Status{pass1Unresolvable, nil, nil},
			wantStatus:              pass1Unresolvable,
		},
		{
			name: "Pass 1 Unschedulable without CommittedVictims skips Pass 2 and propagates Pass 1 results when Pass 3 fails",
			// Empty CommittedVictims skips Pass 2; Pass 3 failure falls back to Pass 1's status.
			passStatuses: [3]*fwk.Status{pass1Unschedulable, nil, pass3Unschedulable},
			wantStatus:   pass1Unschedulable,
		},
		{
			name:                    "Pass 2 Error preserves status without masking as WaitingForPreemption and short-circuits before Pass 3",
			includeCommittedVictims: true,
			// allowPlacement lets Pass 1 reject on CommittedVictimPlugin so ScheduleWorkload enters Pass 2.
			passStatuses: [3]*fwk.Status{allowPlacement, pass2Err, nil},
			wantStatus:   pass2Err,
		},
		{
			name:                    "Pass 2 UnschedulableAndUnresolvable overwrites Pass 1 result and short-circuits before Pass 3",
			includeCommittedVictims: true,
			passStatuses:            [3]*fwk.Status{allowPlacement, pass2Unresolvable, nil},
			wantStatus:              pass2Unresolvable,
		},
		// Three distinct Unschedulable statuses prove Pass 2 overwrites Pass 1 and survives Pass 3 failure.
		{
			name:                    "Pass 2 Unschedulable overwrites Pass 1 result and propagates Pass 2 results when Pass 3 fails",
			includeCommittedVictims: true,
			passStatuses:            [3]*fwk.Status{allowPlacement, pass2Unschedulable, pass3Unschedulable},
			wantStatus:              pass2Unschedulable,
		},
		{
			name:                    "Pass 2 Unschedulable overwrites empty Pass 1 result when Pass 1 was skipped by PreemptionFilter",
			includeCommittedVictims: true,
			// PreemptionFilter skips Pass 1 (leaving empty PodResults) so Pass 2 must overwrite both fields.
			skipPass1ViaPreemptionFilter: true,
			passStatuses:                 [3]*fwk.Status{nil, pass2Unschedulable, pass3Unschedulable},
			wantStatus:                   pass2Unschedulable,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			// 4 free CPU passes MayFit in Pass 1 even when vCommitted is unpreempted;
			// 2 free CPU < 4 required fails MayFit when Pass 1 unpreempts vCommitted, then passes in Pass 2 (2+2 >= 4).
			freeCPU := int64(4)
			if tt.skipPass1ViaPreemptionFilter {
				freeCPU = 2
			}
			f := newCPUPreemptionFilter(freeCPU, 4)
			placementPlugin := &fakePlacementGeneratePlugin{
				passStatuses: tt.passStatuses,
				isPass2:      func() bool { return f.activeVictims[vCommitted] },
			}
			opts := ScheduleWorkloadOptions{
				WorkloadPreemptionOptions: WorkloadPreemptionOptions{
					PreemptionFilter: f,
					PotentialVictims: func(yield func(PreemptionVictim) bool) {
						placementPlugin.inPass3 = true
						_ = yield(vPotential)
					},
				},
			}
			if tt.includeCommittedVictims {
				f.PreemptVictim(vCommitted)
				opts.CommittedVictims = []PreemptionVictim{vCommitted}
			}

			// Wire FakePlacementGenerate into the default profile alongside the built-in plugins.
			profileMap, snap, err := ft.SetupSnapshotTestWithPodGroups(
				ctx, t, []*v1.Pod{vPotentialPod}, []*v1.Node{node6CPU}, []*schedulingv1beta1.PodGroup{gangPG}, nil,
				ft.WithProfileModifier(func(prof *schedulerapi.KubeSchedulerProfile) {
					prof.Plugins.PlacementGenerate.Enabled = []schedulerapi.Plugin{{Name: placementPlugin.Name()}}
				}),
				ft.WithOutOfTreeRegistry(frameworkruntime.Registry{
					placementPlugin.Name(): func(_ context.Context, _ runtime.Object, _ fwk.Handle) (fwk.Plugin, error) {
						return placementPlugin, nil
					},
				}),
			)
			if err != nil {
				t.Fatalf("SetupSnapshotTestWithPodGroups failed: %v", err)
			}

			// Allocate fresh 2x2-CPU gang pods per subtest so Spec.NodeName mutation checks stay isolated.
			workloadPods := []*v1.Pod{
				testutils.MakePod("w-pod1", "gang-pg", "2"),
				testutils.MakePod("w-pod2", "gang-pg", "2"),
			}
			result := New(snap, profileMap, 0).ScheduleWorkload(ctx, workloadPods, opts)

			// Verify exact per-pass PlacementGenerate counts against the scripted test case.
			var wantCalls [3]int
			for i, s := range tt.passStatuses {
				if s != nil {
					wantCalls[i] = 1
				}
			}
			if placementPlugin.calls != wantCalls {
				t.Errorf("PlacementGenerate calls per pass = %v, want %v", placementPlugin.calls, wantCalls)
			}

			assertStatus := func(scope string, got *fwk.Status) {
				t.Helper()
				if got.Code() != tt.wantStatus.Code() || got.Message() != tt.wantStatus.Message() {
					t.Errorf("%s = (%v, %q), want (%v, %q)", scope, got.Code(), got.Message(), tt.wantStatus.Code(), tt.wantStatus.Message())
				}
			}

			// Failed workloads must propagate wantStatus and never report WaitingForPreemption or victims.
			assertStatus("ScheduleWorkload() Status", result.Status)
			if result.WaitingForPreemption || len(result.PreemptionVictims) != 0 {
				t.Errorf("ScheduleWorkload() preemption = (waiting=%v, victims=%v), want (false, empty)", result.WaitingForPreemption, result.PreemptionVictims)
			}

			// Every PodResults entry must carry the failing pass's status and leave node bindings empty.
			var gotPods []string
			for _, pRes := range result.PodResults {
				gotPods = append(gotPods, pRes.Pod.Name)
				assertStatus(fmt.Sprintf("pod %s Status", pRes.Pod.Name), pRes.Status)
				if pRes.SelectedNodeName != "" || pRes.Pod.Spec.NodeName != "" {
					t.Errorf("pod %s nodes = (selected=%q, spec=%q), want both empty", pRes.Pod.Name, pRes.SelectedNodeName, pRes.Pod.Spec.NodeName)
				}
			}
			// Error short-circuits before building PodResults; non-error rejections report every gang pod.
			slices.Sort(gotPods)
			var wantPods []string
			if !tt.wantStatus.IsError() {
				wantPods = []string{"w-pod1", "w-pod2"}
			}
			if diff := cmp.Diff(wantPods, gotPods); diff != "" {
				t.Errorf("ScheduleWorkload() PodResults pods mismatch (-want +got):\n%s", diff)
			}

			// Verify caller input pods stay unbound and snapshot mutations from Pass 3 rolled back.
			for _, pod := range workloadPods {
				if pod.Spec.NodeName != "" {
					t.Errorf("input pod %s Spec.NodeName = %q, want empty", pod.Name, pod.Spec.NodeName)
				}
			}
			ft.VerifySnapshot(t, snap, map[string]sets.Set[string]{"node1": sets.New("v-potential")})
		})
	}
}

const countingScorePluginName = "CountingScore"

// countingScorePlugin is a Score plugin that counts the nodes it is asked to score, so that
// TestNodesScored can check how many nodes a scheduling attempt evaluated without depending on
// which node wins.
type countingScorePlugin struct {
	scored atomic.Int32
}

var _ fwk.ScorePlugin = &countingScorePlugin{}

func (pl *countingScorePlugin) Name() string { return countingScorePluginName }

func (pl *countingScorePlugin) Score(context.Context, fwk.CycleState, *v1.Pod, fwk.NodeInfo) (int64, *fwk.Status) {
	pl.scored.Add(1)
	return 0, nil
}

func (pl *countingScorePlugin) ScoreExtensions() fwk.ScoreExtensions { return nil }

func (pl *countingScorePlugin) registry() frameworkruntime.Registry {
	return frameworkruntime.Registry{
		countingScorePluginName: func(context.Context, runtime.Object, fwk.Handle) (fwk.Plugin, error) {
			return pl, nil
		},
	}
}

// TestNodesScored checks which methods follow PercentageOfNodesToScore by counting the nodes a
// Score plugin sees. Unlike the selected node, the count depends neither on the node order nor on
// the parallel Filter.
func TestNodesScored(t *testing.T) {
	const numNodes = 300
	nodes := make([]*v1.Node, numNodes)
	nodeNames := make([]string, numNodes)
	for i := range numNodes {
		nodeNames[i] = fmt.Sprintf("node-%03d", i)
		nodes[i] = st.MakeNode().Name(nodeNames[i]).Capacity(map[v1.ResourceName]string{
			v1.ResourceCPU:    "10",
			v1.ResourceMemory: "10Gi",
			v1.ResourcePods:   "110",
		}).Obj()
	}
	podGroup := testutils.MakeGangPodGroup("gang-1", "", 1)
	template := &v1.PodTemplateSpec{Spec: v1.PodSpec{Containers: []v1.Container{{
		Name:      "container",
		Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")}},
	}}}}
	schedulePods := func(ctx context.Context, cs *ClusterSnapshot, placement *fwk.Placement) ([]SchedulingResult, error) {
		pod := st.MakePod().Name("pod-1").Namespace("default").UID("uid-pod-1").Req(map[v1.ResourceName]string{
			v1.ResourceCPU: "1",
		}).Obj()
		return cs.SchedulePods(ctx, []*v1.Pod{pod}, placement, SchedulePodsOptions{})
	}
	scheduleWorkload := func(ctx context.Context, cs *ClusterSnapshot, _ *fwk.Placement) ([]SchedulingResult, error) {
		result := cs.ScheduleWorkload(ctx, []*v1.Pod{testutils.MakePod("wl-pod-1", "gang-1", "1")}, NewScheduleWorkloadOptions(false))
		if !result.Status.IsSuccess() {
			return nil, result.Status.AsError()
		}
		return result.PodResults, nil
	}

	tests := []struct {
		name                     string
		percentageOfNodesToScore int32
		profilePercentage        *int32
		schedule                 func(ctx context.Context, cs *ClusterSnapshot, placement *fwk.Placement) ([]SchedulingResult, error)
		wantResults              int
		wantScored               int32
	}{
		{
			name:                     "SchedulePods is first fit",
			percentageOfNodesToScore: 100,
			schedule:                 schedulePods,
			wantResults:              1,
			wantScored:               0,
		},
		{
			name:                     "SchedulePods is first fit with a profile percentage",
			percentageOfNodesToScore: 100,
			profilePercentage:        ptr.To[int32](100),
			schedule:                 schedulePods,
			wantResults:              1,
			wantScored:               0,
		},
		{
			name:                     "SchedulePodsByTemplate is first fit",
			percentageOfNodesToScore: 100,
			schedule: func(ctx context.Context, cs *ClusterSnapshot, placement *fwk.Placement) ([]SchedulingResult, error) {
				return cs.SchedulePodsByTemplate(ctx, template, placement, 3, SchedulePodsByTemplateOptions{})
			},
			wantResults: 3,
			wantScored:  0,
		},
		{
			name:                     "ScheduleWorkload scores the configured percentage of nodes",
			percentageOfNodesToScore: 50,
			schedule:                 scheduleWorkload,
			wantResults:              1,
			wantScored:               150, // 50% of 300.
		},
		{
			name:                     "ScheduleWorkload scores at least minFeasibleNodesToFind nodes",
			percentageOfNodesToScore: 10,
			schedule:                 scheduleWorkload,
			wantResults:              1,
			wantScored:               100, // 10% of 300 is below minFeasibleNodesToFind.
		},
		{
			name:                     "ScheduleWorkload scores every node at 100%",
			percentageOfNodesToScore: 100,
			schedule:                 scheduleWorkload,
			wantResults:              1,
			wantScored:               numNodes,
		},
		{
			name:                     "ScheduleWorkload uses the adaptive percentage for 0",
			percentageOfNodesToScore: 0,
			schedule:                 scheduleWorkload,
			wantResults:              1,
			wantScored:               144, // 48% of 300.
		},
		{
			name:                     "ScheduleWorkload uses a lower profile percentage over the global one",
			percentageOfNodesToScore: 100,
			profilePercentage:        ptr.To[int32](10),
			schedule:                 scheduleWorkload,
			wantResults:              1,
			wantScored:               100,
		},
		{
			name:                     "ScheduleWorkload uses a higher profile percentage over the global one",
			percentageOfNodesToScore: 10,
			profilePercentage:        ptr.To[int32](100),
			schedule:                 scheduleWorkload,
			wantResults:              1,
			wantScored:               numNodes,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			counter := &countingScorePlugin{}
			profiles, snap, err := ft.SetupSnapshotTestWithPodGroups(ctx, t, nil, nodes, []*schedulingv1beta1.PodGroup{podGroup}, nil,
				ft.WithProfileModifier(func(prof *schedulerapi.KubeSchedulerProfile) {
					prof.PercentageOfNodesToScore = tt.profilePercentage
					prof.Plugins.Score.Enabled = []schedulerapi.Plugin{{Name: countingScorePluginName, Weight: 1}}
				}),
				ft.WithOutOfTreeRegistry(counter.registry()),
			)
			if err != nil {
				t.Fatalf("SetupSnapshotTestWithPodGroups failed: %v", err)
			}
			cs := New(snap, profiles, tt.percentageOfNodesToScore)
			placement, err := cs.MakePlacement(nodeNames)
			if err != nil {
				t.Fatalf("MakePlacement failed: %v", err)
			}

			results, err := tt.schedule(ctx, cs, placement)
			if err != nil {
				t.Fatalf("scheduling failed: %v", err)
			}
			if len(results) != tt.wantResults {
				t.Fatalf("got %d results, want %d", len(results), tt.wantResults)
			}
			for _, res := range results {
				if !res.Status.IsSuccess() {
					t.Fatalf("pod %s was not scheduled: %v", res.Pod.Name, res.Status)
				}
			}
			if got := counter.scored.Load(); got != tt.wantScored {
				t.Errorf("Score plugin saw %d nodes, want %d", got, tt.wantScored)
			}
		})
	}
}

// TestSchedulePods_FilterExtenderPercentageOfNodesToScore checks that SchedulePods forwards the
// snapshot's global percentageOfNodesToScore to the candidate batch evaluated by filter extenders,
// while still skipping scoring.
func TestSchedulePods_FilterExtenderPercentageOfNodesToScore(t *testing.T) {
	// tf.NewFramework, unlike NewFrameworkComponents, does not initialize the scheduler metrics.
	upstreamsync.InitMetricsOnce()
	const numNodes = 300
	nodes := make([]*v1.Node, numNodes)
	nodeNames := make([]string, numNodes)
	for i := range numNodes {
		nodeNames[i] = fmt.Sprintf("node-%03d", i)
		nodes[i] = st.MakeNode().Name(nodeNames[i]).Obj()
	}

	tests := []struct {
		name                     string
		percentageOfNodesToScore int32
		profilePercentage        *int32
		wantExtenderCandidates   int
	}{
		{
			name:                     "adaptive percentage for 0",
			percentageOfNodesToScore: 0,
			wantExtenderCandidates:   144, // 48% of 300.
		},
		{
			name:                     "global percentage",
			percentageOfNodesToScore: 50,
			wantExtenderCandidates:   150, // 50% of 300.
		},
		{
			name:                     "global percentage below minFeasibleNodesToFind",
			percentageOfNodesToScore: 10,
			wantExtenderCandidates:   100, // 10% of 300 is below minFeasibleNodesToFind.
		},
		{
			name:                     "global 100% evaluates every node",
			percentageOfNodesToScore: 100,
			wantExtenderCandidates:   numNodes,
		},
		{
			name:                     "profile percentage overrides global percentage",
			percentageOfNodesToScore: 10,
			profilePercentage:        ptr.To[int32](100),
			wantExtenderCandidates:   numNodes,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			snap := cache.NewSnapshot(nil, nodes)
			counter := &countingScorePlugin{}
			var extenderCandidates int
			extender := &tf.FakeExtender{
				ExtenderName: "CountingFilterExtender",
				Predicates: []tf.FitPredicate{
					func(_ *v1.Pod, _ fwk.NodeInfo) *fwk.Status {
						extenderCandidates++
						return fwk.NewStatus(fwk.Success)
					},
				},
			}
			registerPlugins := []tf.RegisterPluginFunc{
				tf.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
				tf.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
				tf.RegisterScorePlugin(counter.Name(), func(context.Context, runtime.Object, fwk.Handle) (fwk.Plugin, error) {
					return counter, nil
				}, 1),
				func(_ *frameworkruntime.Registry, prof *schedulerapi.KubeSchedulerProfile) {
					prof.PercentageOfNodesToScore = tt.profilePercentage
				},
			}
			fwkInst, err := tf.NewFramework(ctx, registerPlugins, v1.DefaultSchedulerName,
				frameworkruntime.WithSnapshotSharedLister(snap),
				frameworkruntime.WithExtenders([]fwk.Extender{extender}),
				frameworkruntime.WithParallelism(1),
			)
			if err != nil {
				t.Fatalf("tf.NewFramework failed: %v", err)
			}
			profiles := &upstreamsync.ProfileMap{
				Map: profile.Map{v1.DefaultSchedulerName: fwkInst},
			}
			slframework.ApplySimulationNeutralizers(profiles)

			cs := New(snap, profiles, tt.percentageOfNodesToScore)
			placement, err := cs.MakePlacement(nodeNames)
			if err != nil {
				t.Fatalf("MakePlacement failed: %v", err)
			}

			pod := st.MakePod().Name("pod-1").Namespace("default").UID("uid-pod-1").Obj()
			results, err := cs.SchedulePods(ctx, []*v1.Pod{pod}, placement, SchedulePodsOptions{})
			if err != nil {
				t.Fatalf("SchedulePods failed: %v", err)
			}
			if len(results) != 1 || !results[0].Status.IsSuccess() {
				t.Fatalf("SchedulePods results = %+v, want 1 successful result", results)
			}
			if extenderCandidates != tt.wantExtenderCandidates {
				t.Errorf("filter extender evaluated %d candidates, want %d", extenderCandidates, tt.wantExtenderCandidates)
			}
			if got := counter.scored.Load(); got != 0 {
				t.Errorf("Score plugin saw %d nodes, want 0", got)
			}
		})
	}
}

type fakePodGroupPostFilterPlugin struct {
	result *fwk.PodGroupPostFilterResult
}

var _ fwk.PodGroupPostFilterPlugin = (*fakePodGroupPostFilterPlugin)(nil)

func (p *fakePodGroupPostFilterPlugin) Name() string {
	return "FakePodGroupPostFilter"
}

func (p *fakePodGroupPostFilterPlugin) PodGroupPostFilter(
	_ context.Context,
	_ fwk.PodGroupCycleState,
	_ fwk.PodGroupInfo,
	_ fwk.PodGroupSchedulingFunc,
) (*fwk.PodGroupPostFilterResult, *fwk.Status) {
	return p.result, fwk.NewStatus(fwk.Success)
}

func TestScheduleWorkload_UsesPodGroupPostFilterResult(t *testing.T) {
	ctx := t.Context()

	node1 := st.MakeNode().Name("node1").Capacity(map[v1.ResourceName]string{
		v1.ResourceCPU:    "4",
		v1.ResourceMemory: "8Gi",
		v1.ResourcePods:   "10",
	}).Obj()

	v1Pod := makeScheduledTestPod("v1-pod", "node1", "", "4")
	v1Victim := &testVictim{name: "v1", pods: []*v1.Pod{v1Pod}}
	gangPG := testutils.MakeGangPodGroup("gang-pg", "", 1)

	plugin := &fakePodGroupPostFilterPlugin{}
	profileMap, snap, err := ft.SetupSnapshotTestWithPodGroups(
		ctx,
		t,
		[]*v1.Pod{v1Pod},
		[]*v1.Node{node1},
		[]*schedulingv1beta1.PodGroup{gangPG},
		nil,
		ft.WithProfileModifier(func(prof *schedulerapi.KubeSchedulerProfile) {
			prof.Plugins.PodGroupPostFilter.Enabled = []schedulerapi.Plugin{{Name: plugin.Name()}}
		}),
		ft.WithOutOfTreeRegistry(frameworkruntime.Registry{
			plugin.Name(): func(_ context.Context, _ runtime.Object, _ fwk.Handle) (fwk.Plugin, error) {
				return plugin, nil
			},
		}),
	)
	if err != nil {
		t.Fatalf("SetupSnapshotTestWithPodGroups failed: %v", err)
	}

	cs := New(snap, profileMap, 0)
	opts := ScheduleWorkloadOptions{
		WorkloadPreemptionOptions: WorkloadPreemptionOptions{
			PotentialVictims: slices.Values([]PreemptionVictim{v1Victim}),
		},
	}

	makeResult := func(nominatingInfos map[string]*fwk.NominatingInfo) *fwk.PodGroupPostFilterResult {
		if nominatingInfos == nil {
			return &fwk.PodGroupPostFilterResult{}
		}
		m := make(map[types.NamespacedName]*fwk.NominatingInfo, len(nominatingInfos))
		for name, ni := range nominatingInfos {
			m[types.NamespacedName{Namespace: metav1.NamespaceDefault, Name: name}] = ni
		}
		return &fwk.PodGroupPostFilterResult{NominatingInfos: m}
	}

	type expectedResult struct {
		statusCode           fwk.Code
		waitingForPreemption bool
		victimNames          []string
		selectedNodes        map[string]string
	}

	tests := []struct {
		name                   string
		podNames               []string
		existingNominatedNodes map[string]string
		postFilterResult       *fwk.PodGroupPostFilterResult
		wantResult             expectedResult
	}{
		{
			name:     "ModeOverride sets SelectedNodeName from NominatingInfo",
			podNames: []string{"w-pod"},
			postFilterResult: makeResult(map[string]*fwk.NominatingInfo{
				"w-pod": {NominatedNodeName: "node1", NominatingMode: fwk.ModeOverride},
			}),
			wantResult: expectedResult{
				statusCode:           fwk.Unschedulable,
				waitingForPreemption: true,
				victimNames:          []string{"v1"},
				selectedNodes:        map[string]string{"w-pod": "node1"},
			},
		},
		{
			name:                   "ModeOverride overrides existing pod NominatedNodeName",
			podNames:               []string{"w-pod"},
			existingNominatedNodes: map[string]string{"w-pod": "old-node"},
			postFilterResult: makeResult(map[string]*fwk.NominatingInfo{
				"w-pod": {NominatedNodeName: "node1", NominatingMode: fwk.ModeOverride},
			}),
			wantResult: expectedResult{
				statusCode:           fwk.Unschedulable,
				waitingForPreemption: true,
				victimNames:          []string{"v1"},
				selectedNodes:        map[string]string{"w-pod": "node1"},
			},
		},
		{
			name:                   "ModeNoop preserves existing pod NominatedNodeName",
			podNames:               []string{"w-pod"},
			existingNominatedNodes: map[string]string{"w-pod": "existing-node"},
			postFilterResult: makeResult(map[string]*fwk.NominatingInfo{
				"w-pod": {NominatingMode: fwk.ModeNoop},
			}),
			wantResult: expectedResult{
				statusCode:           fwk.Unschedulable,
				waitingForPreemption: true,
				victimNames:          []string{"v1"},
				selectedNodes:        map[string]string{"w-pod": "existing-node"},
			},
		},
		{
			name:                   "ModeOverride with empty NominatedNodeName excludes pod from PodResults",
			podNames:               []string{"w-pod-1", "w-pod-2"},
			existingNominatedNodes: map[string]string{"w-pod-1": "old-node"},
			postFilterResult: makeResult(map[string]*fwk.NominatingInfo{
				"w-pod-1": {NominatedNodeName: "", NominatingMode: fwk.ModeOverride},
				"w-pod-2": {NominatedNodeName: "node1", NominatingMode: fwk.ModeOverride},
			}),
			wantResult: expectedResult{
				statusCode:           fwk.Unschedulable,
				waitingForPreemption: true,
				victimNames:          []string{"v1"},
				selectedNodes:        map[string]string{"w-pod-2": "node1"},
			},
		},
		{
			name:     "ModeNoop with empty existing NominatedNodeName excludes pod from PodResults",
			podNames: []string{"w-pod-1", "w-pod-2"},
			postFilterResult: makeResult(map[string]*fwk.NominatingInfo{
				"w-pod-1": {NominatingMode: fwk.ModeNoop},
				"w-pod-2": {NominatedNodeName: "node1", NominatingMode: fwk.ModeOverride},
			}),
			wantResult: expectedResult{
				statusCode:           fwk.Unschedulable,
				waitingForPreemption: true,
				victimNames:          []string{"v1"},
				selectedNodes:        map[string]string{"w-pod-2": "node1"},
			},
		},
		{
			name:                   "Pod omitted from NominatingInfos is excluded from PodResults",
			podNames:               []string{"w-pod-1", "w-pod-2"},
			existingNominatedNodes: map[string]string{"w-pod-1": "old-node"},
			postFilterResult: makeResult(map[string]*fwk.NominatingInfo{
				"w-pod-2": {NominatedNodeName: "node1", NominatingMode: fwk.ModeOverride},
			}),
			wantResult: expectedResult{
				statusCode:           fwk.Unschedulable,
				waitingForPreemption: true,
				victimNames:          []string{"v1"},
				selectedNodes:        map[string]string{"w-pod-2": "node1"},
			},
		},
		{
			name:                   "Pod with nil NominatingInfo is excluded from PodResults",
			podNames:               []string{"w-pod-1", "w-pod-2"},
			existingNominatedNodes: map[string]string{"w-pod-1": "old-node"},
			postFilterResult: makeResult(map[string]*fwk.NominatingInfo{
				"w-pod-1": nil,
				"w-pod-2": {NominatedNodeName: "node1", NominatingMode: fwk.ModeOverride},
			}),
			wantResult: expectedResult{
				statusCode:           fwk.Unschedulable,
				waitingForPreemption: true,
				victimNames:          []string{"v1"},
				selectedNodes:        map[string]string{"w-pod-2": "node1"},
			},
		},
		{
			name:             "nil PodGroupPostFilterResult returns Error",
			podNames:         []string{"w-pod"},
			postFilterResult: nil,
			wantResult:       expectedResult{statusCode: fwk.Error},
		},
		{
			name:             "nil NominatingInfos returns Error",
			podNames:         []string{"w-pod"},
			postFilterResult: makeResult(nil),
			wantResult:       expectedResult{statusCode: fwk.Error},
		},
		{
			name:             "empty NominatingInfos returns Error",
			podNames:         []string{"w-pod"},
			postFilterResult: makeResult(map[string]*fwk.NominatingInfo{}),
			wantResult:       expectedResult{statusCode: fwk.Error},
		},
		{
			name:     "all NominatingInfos nil returns Error",
			podNames: []string{"w-pod-1", "w-pod-2"},
			postFilterResult: makeResult(map[string]*fwk.NominatingInfo{
				"w-pod-1": nil,
				"w-pod-2": nil,
			}),
			wantResult: expectedResult{statusCode: fwk.Error},
		},
		{
			name:                   "ModeOverride with empty NominatedNodeName for all pods returns Error",
			podNames:               []string{"w-pod"},
			existingNominatedNodes: map[string]string{"w-pod": "old-node"},
			postFilterResult: makeResult(map[string]*fwk.NominatingInfo{
				"w-pod": {NominatedNodeName: "", NominatingMode: fwk.ModeOverride},
			}),
			wantResult: expectedResult{statusCode: fwk.Error},
		},
		{
			name:     "ModeNoop with empty existing NominatedNodeName for all pods returns Error",
			podNames: []string{"w-pod"},
			postFilterResult: makeResult(map[string]*fwk.NominatingInfo{
				"w-pod": {NominatingMode: fwk.ModeNoop},
			}),
			wantResult: expectedResult{statusCode: fwk.Error},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pods := make([]*v1.Pod, 0, len(tt.podNames))
			podsByName := make(map[string]*v1.Pod, len(tt.podNames))
			for _, name := range tt.podNames {
				pod := testutils.MakePod(name, "gang-pg", "4")
				pod.Status.NominatedNodeName = tt.existingNominatedNodes[name]
				pods = append(pods, pod)
				podsByName[name] = pod
			}
			plugin.result = tt.postFilterResult

			result := cs.ScheduleWorkload(ctx, pods, opts)
			got := expectedResult{
				statusCode:           result.Status.Code(),
				waitingForPreemption: result.WaitingForPreemption,
				victimNames:          victimNames(result.PreemptionVictims),
			}
			if len(result.PodResults) > 0 {
				got.selectedNodes = make(map[string]string, len(result.PodResults))
				for _, pRes := range result.PodResults {
					if pRes.Pod != podsByName[pRes.Pod.Name] || pRes.Status != nil {
						t.Errorf("PodResult = %+v, want input pod pointer for %s with Status=nil", pRes, pRes.Pod.Name)
					}
					if _, dup := got.selectedNodes[pRes.Pod.Name]; dup {
						t.Errorf("duplicate PodResult for pod %s", pRes.Pod.Name)
					}
					got.selectedNodes[pRes.Pod.Name] = pRes.SelectedNodeName
				}
			}
			if diff := cmp.Diff(tt.wantResult, got, cmp.AllowUnexported(expectedResult{})); diff != "" {
				t.Errorf("ScheduleWorkload() result mismatch (-want +got) (status: %v):\n%s", result.Status, diff)
			}
		})
	}
}

func TestSchedulePods_DoesNotSetPodGroupCycleState(t *testing.T) {
	ctx := t.Context()

	node1 := st.MakeNode().Name("node1").Capacity(map[v1.ResourceName]string{
		v1.ResourceCPU:    "4",
		v1.ResourceMemory: "8Gi",
		v1.ResourcePods:   "10",
	}).Obj()
	node2 := st.MakeNode().Name("node2").Capacity(map[v1.ResourceName]string{
		v1.ResourceCPU:    "4",
		v1.ResourceMemory: "8Gi",
		v1.ResourcePods:   "10",
	}).Obj()

	profileMap, snap, err := ft.SetupSnapshotTest(ctx, nil, []*v1.Node{node1, node2})
	if err != nil {
		t.Fatalf("SetupSnapshotTest failed: %v", err)
	}

	cs := New(snap, profileMap, 0)
	placement, err := cs.MakePlacement([]string{"node1", "node2"})
	if err != nil {
		t.Fatalf("MakePlacement failed: %v", err)
	}

	pod := testutils.MakePod("single-pod", "", "1")
	results, err := cs.SchedulePods(ctx, []*v1.Pod{pod}, placement, SchedulePodsOptions{})
	if err != nil {
		t.Fatalf("SchedulePods failed: %v", err)
	}
	if len(results) != 1 || !results[0].Status.IsSuccess() {
		t.Fatalf("SchedulePods results = %+v, want 1 successful result", results)
	}
	if results[0].CycleState.IsPodGroupSchedulingCycle() {
		t.Errorf("SchedulePods set PodGroupCycleState on single-pod CycleState; want IsPodGroupSchedulingCycle() == false")
	}
}

const fakeReservePluginName = "FakeReserve"

type fakeReservePlugin struct {
	reserved                 sets.Set[string]
	reserveCalls             map[string]int
	unreserveCalls           map[string]int
	reserveInPodGroupCycle   map[string][]bool
	reserveHasPlacementState map[string][]bool
	failOn                   func(pod *v1.Pod, call int) *fwk.Status
}

var _ fwk.ReservePlugin = &fakeReservePlugin{}

func newFakeReservePlugin() *fakeReservePlugin {
	return &fakeReservePlugin{
		reserved:                 sets.New[string](),
		reserveCalls:             make(map[string]int),
		unreserveCalls:           make(map[string]int),
		reserveInPodGroupCycle:   make(map[string][]bool),
		reserveHasPlacementState: make(map[string][]bool),
	}
}

func (p *fakeReservePlugin) Name() string { return fakeReservePluginName }

func (p *fakeReservePlugin) Reserve(_ context.Context, state fwk.CycleState, pod *v1.Pod, _ string) *fwk.Status {
	p.reserveCalls[pod.Name]++
	call := p.reserveCalls[pod.Name]
	p.reserveInPodGroupCycle[pod.Name] = append(p.reserveInPodGroupCycle[pod.Name], state.IsPodGroupSchedulingCycle())
	p.reserveHasPlacementState[pod.Name] = append(p.reserveHasPlacementState[pod.Name], state.GetPlacementCycleState() != nil)
	if p.failOn != nil {
		if status := p.failOn(pod, call); !status.IsSuccess() {
			return status
		}
	}
	p.reserved.Insert(pod.Name)
	return nil
}

func (p *fakeReservePlugin) Unreserve(_ context.Context, _ fwk.CycleState, pod *v1.Pod, _ string) {
	p.unreserveCalls[pod.Name]++
	p.reserved.Delete(pod.Name)
}

func (p *fakeReservePlugin) registry() frameworkruntime.Registry {
	return frameworkruntime.Registry{
		fakeReservePluginName: func(context.Context, runtime.Object, fwk.Handle) (fwk.Plugin, error) {
			return p, nil
		},
	}
}

func TestScheduleWorkload_ReservePlugin(t *testing.T) {
	setup := func(t *testing.T, nodeCPU string, existingPods []*v1.Pod, plugin *fakeReservePlugin) (*ClusterSnapshot, *cache.Snapshot, *schedulingv1beta1.PodGroup) {
		t.Helper()
		node := st.MakeNode().Name("node1").Capacity(map[v1.ResourceName]string{
			v1.ResourceCPU:    nodeCPU,
			v1.ResourceMemory: "8Gi",
			v1.ResourcePods:   "10",
		}).Obj()
		pg := testutils.MakeGangPodGroup("gang-pg", "", 2)
		profiles, snap, err := ft.SetupSnapshotTestWithPodGroups(
			t.Context(),
			t,
			existingPods,
			[]*v1.Node{node},
			[]*schedulingv1beta1.PodGroup{pg},
			nil,
			ft.WithOutOfTreeRegistry(plugin.registry()),
			ft.WithProfileModifier(func(prof *schedulerapi.KubeSchedulerProfile) {
				prof.Plugins.Reserve.Enabled = append(prof.Plugins.Reserve.Enabled, schedulerapi.Plugin{Name: fakeReservePluginName})
			}),
		)
		if err != nil {
			t.Fatalf("SetupSnapshotTestWithPodGroups failed: %v", err)
		}
		return New(snap, profiles, 0), snap, pg
	}

	assertCycleStateCleared := func(t *testing.T, results []SchedulingResult) {
		t.Helper()
		for _, r := range results {
			if r.CycleState == nil {
				t.Errorf("pod %s has nil CycleState", r.Pod.Name)
				continue
			}
			if r.CycleState.IsPodGroupSchedulingCycle() {
				t.Errorf("pod %s IsPodGroupSchedulingCycle() = true, want false", r.Pod.Name)
			}
			if r.CycleState.GetPodGroupCycleState() != nil {
				t.Errorf("pod %s GetPodGroupCycleState() is non-nil, want nil", r.Pod.Name)
			}
			if r.CycleState.GetPlacementCycleState() != nil {
				t.Errorf("pod %s GetPlacementCycleState() is non-nil, want nil", r.Pod.Name)
			}
		}
	}

	assertUndoLogCleared := func(t *testing.T, cs *ClusterSnapshot) {
		t.Helper()
		if cs.undoLog.stateVersion != 0 || len(cs.undoLog.undoOperations) != 0 {
			t.Errorf("undoLog stateVersion=%d len=%d, want 0 and 0", cs.undoLog.stateVersion, len(cs.undoLog.undoOperations))
		}
		backing := cs.undoLog.undoOperations[:cap(cs.undoLog.undoOperations)]
		for i, op := range backing {
			if op != nil {
				t.Errorf("undoLog.undoOperations backing slot %d was not cleared on pop", i)
			}
		}
	}

	t.Run("DryRun false retains reservations and ResetMutations unreserves", func(t *testing.T) {
		plugin := newFakeReservePlugin()
		cs, snap, pg := setup(t, "4", nil, plugin)
		pod1 := testutils.MakePod("pod1", pg.Name, "2")
		pod2 := testutils.MakePod("pod2", pg.Name, "2")

		result := cs.ScheduleWorkload(t.Context(), []*v1.Pod{pod1, pod2}, NewScheduleWorkloadOptions(false))
		if !result.Status.IsSuccess() {
			t.Fatalf("ScheduleWorkload() status code = %v, want Success (msg=%q)", result.Status.Code(), result.Status.Message())
		}
		if len(result.PodResults) != 2 {
			t.Fatalf("len(PodResults) = %d, want 2", len(result.PodResults))
		}
		assertCycleStateCleared(t, result.PodResults)

		// Each pod is reserved once inside RunRootSchedulingAlgorithm (with group/placement state)
		// and once during re-assumption (after both cycle state pointers are cleared).
		wantFlags := []bool{true, false}
		for _, name := range []string{"pod1", "pod2"} {
			if diff := cmp.Diff(wantFlags, plugin.reserveInPodGroupCycle[name]); diff != "" {
				t.Errorf("pod %s Reserve IsPodGroupSchedulingCycle mismatch (-want +got):\n%s", name, diff)
			}
			if diff := cmp.Diff(wantFlags, plugin.reserveHasPlacementState[name]); diff != "" {
				t.Errorf("pod %s Reserve has PlacementCycleState mismatch (-want +got):\n%s", name, diff)
			}
		}
		if diff := cmp.Diff(sets.New("pod1", "pod2"), plugin.reserved); diff != "" {
			t.Errorf("reserved pods mismatch after ScheduleWorkload (-want +got):\n%s", diff)
		}

		if err := cs.ResetMutations(); err != nil {
			t.Fatalf("ResetMutations() failed: %v", err)
		}
		if plugin.reserved.Len() != 0 {
			t.Errorf("reserved pods after ResetMutations() = %v, want empty", sets.List(plugin.reserved))
		}
		if diff := cmp.Diff(map[string]int{"pod1": 2, "pod2": 2}, plugin.unreserveCalls); diff != "" {
			t.Errorf("unreserveCalls mismatch after ResetMutations (-want +got):\n%s", diff)
		}
		ft.VerifySnapshot(t, snap, map[string]sets.Set[string]{"node1": nil})
		verifyPodGroupState(t, snap, pg.Namespace, pg.Name, nil, nil)
		assertUndoLogCleared(t, cs)
	})

	t.Run("DryRun true skips re-assumption and leaves no reservations", func(t *testing.T) {
		plugin := newFakeReservePlugin()
		cs, snap, pg := setup(t, "4", nil, plugin)
		pod1 := testutils.MakePod("pod1", pg.Name, "2")
		pod2 := testutils.MakePod("pod2", pg.Name, "2")

		result := cs.ScheduleWorkload(t.Context(), []*v1.Pod{pod1, pod2}, NewScheduleWorkloadOptions(true))
		if !result.Status.IsSuccess() {
			t.Fatalf("ScheduleWorkload() status code = %v, want Success (msg=%q)", result.Status.Code(), result.Status.Message())
		}
		if len(result.PodResults) != 2 {
			t.Fatalf("len(PodResults) = %d, want 2", len(result.PodResults))
		}
		assertCycleStateCleared(t, result.PodResults)

		if diff := cmp.Diff(map[string]int{"pod1": 1, "pod2": 1}, plugin.reserveCalls); diff != "" {
			t.Errorf("reserveCalls mismatch (-want +got):\n%s", diff)
		}
		if plugin.reserved.Len() != 0 {
			t.Errorf("reserved pods after DryRun = %v, want empty", sets.List(plugin.reserved))
		}
		ft.VerifySnapshot(t, snap, map[string]sets.Set[string]{"node1": nil})
		verifyPodGroupState(t, snap, pg.Namespace, pg.Name, nil, nil)
		assertUndoLogCleared(t, cs)
	})

	t.Run("Reserve failure on second pod during re-assumption returns Error and rolls back without preemption", func(t *testing.T) {
		plugin := newFakeReservePlugin()
		// Return Unschedulable (rather than Error) to verify scheduleWorkloadWithoutPreemption
		// promotes any re-assumption failure to fwk.Error and skips preemption.
		plugin.failOn = func(pod *v1.Pod, call int) *fwk.Status {
			if pod.Name == "pod2" && call == 2 {
				return fwk.NewStatus(fwk.Unschedulable, "injected reserve failure")
			}
			return nil
		}
		victimPod := makeScheduledTestPod("victim", "node1", "", "2")
		cs, snap, pg := setup(t, "6", []*v1.Pod{victimPod}, plugin)
		pod1 := testutils.MakePod("pod1", pg.Name, "2")
		pod2 := testutils.MakePod("pod2", pg.Name, "2")

		preemptionEntered := false
		opts := NewScheduleWorkloadOptions(false)
		opts.PotentialVictims = func(yield func(PreemptionVictim) bool) {
			preemptionEntered = true
			yield(&testVictim{name: "victim", pods: []*v1.Pod{victimPod}})
		}

		result := cs.ScheduleWorkload(t.Context(), []*v1.Pod{pod1, pod2}, opts)
		if result.Status.Code() != fwk.Error {
			t.Fatalf("ScheduleWorkload() status code = %v, want %v (msg=%q)", result.Status.Code(), fwk.Error, result.Status.Message())
		}
		if !strings.Contains(result.Status.Message(), "injected reserve failure") {
			t.Errorf("ScheduleWorkload() status message = %q, want substring %q", result.Status.Message(), "injected reserve failure")
		}
		if len(result.PodResults) != 0 {
			t.Errorf("len(PodResults) = %d, want 0", len(result.PodResults))
		}
		if preemptionEntered || result.WaitingForPreemption || len(result.PreemptionVictims) != 0 {
			t.Errorf("expected preemption to be skipped, got entered=%v waiting=%v victims=%v",
				preemptionEntered, result.WaitingForPreemption, victimNames(result.PreemptionVictims))
		}
		if diff := cmp.Diff(map[string]int{"pod1": 2, "pod2": 2}, plugin.reserveCalls); diff != "" {
			t.Errorf("reserveCalls mismatch (-want +got):\n%s", diff)
		}
		if plugin.unreserveCalls["pod1"] != 2 {
			t.Errorf("unreserveCalls[pod1] = %d, want 2 (initial rollback + re-assumption rollback)", plugin.unreserveCalls["pod1"])
		}
		if plugin.reserved.Len() != 0 {
			t.Errorf("reserved pods after rollback = %v, want empty", sets.List(plugin.reserved))
		}
		if pod1.Spec.NodeName != "" || pod2.Spec.NodeName != "" {
			t.Errorf("expected input pod NodeNames to stay empty, got pod1=%q pod2=%q", pod1.Spec.NodeName, pod2.Spec.NodeName)
		}
		ft.VerifySnapshot(t, snap, map[string]sets.Set[string]{"node1": sets.New("victim")})
		verifyPodGroupState(t, snap, pg.Namespace, pg.Name, nil, nil)
		assertUndoLogCleared(t, cs)
	})
}

func TestSchedulePods_MultiNodeRotation(t *testing.T) {
	upstreamsync.InitMetricsOnce()
	nodeNames := []string{"node-0", "node-1", "node-2"}
	nodes := make([]*v1.Node, len(nodeNames))
	for i, name := range nodeNames {
		nodes[i] = st.MakeNode().Name(name).Capacity(map[v1.ResourceName]string{
			v1.ResourceCPU:    "4",
			v1.ResourceMemory: "8Gi",
			v1.ResourcePods:   "10",
		}).Obj()
	}
	wantNodes := []string{"node-0", "node-1", "node-2", "node-0", "node-1"}

	newSnapshot := func(t *testing.T) (*ClusterSnapshot, *fwk.Placement) {
		t.Helper()
		ctx := t.Context()
		snap := cache.NewSnapshot(nil, nodes)
		fts := plfeature.NewSchedulerFeaturesFromGates(utilfeature.DefaultFeatureGate)
		registerPlugins := []tf.RegisterPluginFunc{
			tf.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
			tf.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
			tf.RegisterPluginAsExtensions(noderesources.Name, func(ctx context.Context, _ runtime.Object, fh fwk.Handle) (fwk.Plugin, error) {
				return noderesources.NewFit(ctx, &schedulerapi.NodeResourcesFitArgs{
					ScoringStrategy: &schedulerapi.ScoringStrategy{Type: schedulerapi.LeastAllocated},
				}, fh, fts)
			}, "PreFilter", "Filter"),
		}
		fwkInst, err := tf.NewFramework(ctx, registerPlugins, v1.DefaultSchedulerName,
			frameworkruntime.WithSnapshotSharedLister(snap),
			frameworkruntime.WithParallelism(1),
		)
		if err != nil {
			t.Fatalf("tf.NewFramework failed: %v", err)
		}
		profiles := &upstreamsync.ProfileMap{
			Map: profile.Map{v1.DefaultSchedulerName: fwkInst},
		}
		slframework.ApplySimulationNeutralizers(profiles)

		cs := New(snap, profiles, 0)
		placement, err := cs.MakePlacement(nodeNames)
		if err != nil {
			t.Fatalf("MakePlacement failed: %v", err)
		}
		return cs, placement
	}

	assertSelectedNodes := func(t *testing.T, results []SchedulingResult) {
		t.Helper()
		got := make([]string, len(results))
		for i, r := range results {
			if !r.Status.IsSuccess() {
				t.Fatalf("results[%d] (%s) status code = %v, want Success (msg=%q)", i, r.Pod.Name, r.Status.Code(), r.Status.Message())
			}
			got[i] = r.SelectedNodeName
		}
		if diff := cmp.Diff(wantNodes, got); diff != "" {
			t.Errorf("selected nodes mismatch (-want +got):\n%s", diff)
		}
	}

	t.Run("SchedulePods", func(t *testing.T) {
		cs, placement := newSnapshot(t)
		pods := make([]*v1.Pod, len(wantNodes))
		for i := range pods {
			pods[i] = testutils.MakePod(fmt.Sprintf("pod-%d", i), "", "1")
		}
		results, err := cs.SchedulePods(t.Context(), pods, placement, SchedulePodsOptions{})
		if err != nil {
			t.Fatalf("SchedulePods failed: %v", err)
		}
		assertSelectedNodes(t, results)
	})

	t.Run("SchedulePodsByTemplate", func(t *testing.T) {
		cs, placement := newSnapshot(t)
		template := &v1.PodTemplateSpec{
			Spec: v1.PodSpec{
				Containers: []v1.Container{{
					Name:      "container",
					Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")}},
				}},
			},
		}
		results, err := cs.SchedulePodsByTemplate(t.Context(), template, placement, len(wantNodes), SchedulePodsByTemplateOptions{})
		if err != nil {
			t.Fatalf("SchedulePodsByTemplate failed: %v", err)
		}
		assertSelectedNodes(t, results)
	})
}

// TestScheduleWorkloadPreservesVictimInstances verifies that ScheduleWorkload passes the exact
// caller-provided PreemptionVictim instances from CommittedVictims and PotentialVictims to
// PreemptionFilter and returns the exact instances in WorkloadSchedulingResult.PreemptionVictims.
//
// Scenario: a 6-CPU node holds vic1 (1 CPU) and vic2 (4 CPU), with vCommitted already removed
// from the snapshot. A 4-CPU workload requires at least 2 preempted victims via PreemptionFilter.
// Pass 1 temporarily unpreempts and re-preempts vCommitted, Pass 2 fails with only vCommitted
// active, and Pass 3 preempts vic2 while reprieving vZeroPod and vic1.
func TestScheduleWorkloadPreservesVictimInstances(t *testing.T) {
	ctx := t.Context()

	node1 := st.MakeNode().Name("node1").Capacity(map[v1.ResourceName]string{
		v1.ResourceCPU:    "6",
		v1.ResourceMemory: "8Gi",
		v1.ResourcePods:   "10",
	}).Obj()

	vCommittedPod := makeScheduledTestPod("v-committed-pod", "node1", "", "1")
	v1Pod := makeScheduledTestPod("v1-pod", "node1", "", "1")
	v2Pod := makeScheduledTestPod("v2-pod", "node1", "", "4")

	vCommitted := &testVictim{name: "vCommitted", pods: []*v1.Pod{vCommittedPod}}
	vZeroPod := &testVictim{name: "vZeroPod"}
	vic1 := &testVictim{name: "v1", pods: []*v1.Pod{v1Pod}}
	vic2 := &testVictim{name: "v2", pods: []*v1.Pod{v2Pod}}

	profileMap, snap, err := ft.SetupSnapshotTestWithPodGroups(
		ctx,
		t,
		[]*v1.Pod{v1Pod.DeepCopy(), v2Pod.DeepCopy()},
		[]*v1.Node{node1},
		[]*schedulingv1beta1.PodGroup{testutils.MakeGangPodGroup("gang-pg", "", 1)},
		nil,
	)
	if err != nil {
		t.Fatalf("SetupSnapshotTestWithPodGroups failed: %v", err)
	}

	cs := New(snap, profileMap, 0)

	filter := ft.NewVictimIdentityFilter(t, []*testVictim{vCommitted, vZeroPod, vic1, vic2}, []*testVictim{vCommitted}, 2)

	result := cs.ScheduleWorkload(ctx, []*v1.Pod{testutils.MakePod("w-pod", "gang-pg", "4")}, ScheduleWorkloadOptions{
		WorkloadPreemptionOptions: WorkloadPreemptionOptions{
			CommittedVictims: []PreemptionVictim{vCommitted},
			PotentialVictims: slices.Values([]PreemptionVictim{vZeroPod, vic1, vic2}),
			PreemptionFilter: filter,
		},
	})
	if result.Status.Code() != fwk.Unschedulable || !result.WaitingForPreemption {
		t.Fatalf("ScheduleWorkload() = (code=%v, waiting=%v), want (Unschedulable, true)", result.Status.Code(), result.WaitingForPreemption)
	}
	wantSeen := sets.New(vCommitted, vZeroPod, vic1, vic2)
	if !filter.Preempted.Equal(wantSeen) {
		t.Errorf("filter.Preempted = %v, want exact instances %v", filter.Preempted.UnsortedList(), wantSeen.UnsortedList())
	}
	if !filter.Unpreempted.Equal(wantSeen) {
		t.Errorf("filter.Unpreempted = %v, want exact instances %v", filter.Unpreempted.UnsortedList(), wantSeen.UnsortedList())
	}
	wantActive := sets.New(vCommitted, vic2)
	if !filter.Active.Equal(wantActive) {
		t.Errorf("filter.Active = %v, want exact instances %v", filter.Active.UnsortedList(), wantActive.UnsortedList())
	}
	wantVictims := []PreemptionVictim{vic2}
	if !slices.Equal(result.PreemptionVictims, wantVictims) {
		t.Errorf("ScheduleWorkload() PreemptionVictims = %v, want exact instances %v", result.PreemptionVictims, wantVictims)
	}
}

type fakeGroupRejectPlacementPlugin struct {
	rejectGroup string
	reason      string
}

var _ fwk.PlacementGeneratePlugin = (*fakeGroupRejectPlacementPlugin)(nil)

func (p *fakeGroupRejectPlacementPlugin) Name() string {
	return "FakeGroupRejectPlacement"
}

func (p *fakeGroupRejectPlacementPlugin) GeneratePlacements(_ context.Context, _ fwk.PodGroupCycleState, podGroup fwk.PodGroupInfo, parentPlacement *fwk.Placement) (*fwk.GeneratePlacementsResult, *fwk.Status) {
	if p.rejectGroup != "" && podGroup.GetName() == p.rejectGroup {
		return nil, fwk.NewStatus(fwk.Unschedulable, p.reason)
	}
	return &fwk.GeneratePlacementsResult{Placements: []*fwk.Placement{parentPlacement}}, nil
}

func TestScheduleWorkload_GroupResult(t *testing.T) {
	node := st.MakeNode().Name("node1").Capacity(map[v1.ResourceName]string{
		v1.ResourceCPU:    "16",
		v1.ResourceMemory: "16Gi",
		v1.ResourcePods:   "20",
	}).Obj()
	smallNode := st.MakeNode().Name("node1").Capacity(map[v1.ResourceName]string{
		v1.ResourceCPU:    "4",
		v1.ResourceMemory: "4Gi",
		v1.ResourcePods:   "20",
	}).Obj()

	const superpodReason = "no single superpod has enough free slots (needed 2)"
	const pluginName = "FakeGroupRejectPlacement"
	rootKey := fwk.CompositePodGroupKey("default", "root-cpg")
	midKey := fwk.CompositePodGroupKey("default", "mid-cpg")
	gangPGKey := fwk.PodGroupKey("default", "gang-pg")
	wantLeafGangStatus := fwk.NewStatus(fwk.Unschedulable, "0/1 placements are available, first placement status: scheduling policy's minimum threshold (3) cannot be satisfied: 1 scheduled, 1 unschedulable, 1 not-evaluated")
	wantPreemptGangStatus := fwk.NewStatus(fwk.Unschedulable, "0/1 placements are available, first placement status: scheduling policy's minimum threshold (2) cannot be satisfied: 0 scheduled, 1 unschedulable, 1 not-evaluated")

	statusCmpOpt := cmp.Transformer("Status", func(s *fwk.Status) struct {
		Code    fwk.Code
		Plugin  string
		Message string
	} {
		if s == nil {
			return struct {
				Code    fwk.Code
				Plugin  string
				Message string
			}{Code: fwk.Success}
		}
		return struct {
			Code    fwk.Code
			Plugin  string
			Message string
		}{Code: s.Code(), Plugin: s.Plugin(), Message: s.Message()}
	})
	podNameOpt := cmp.Transformer("PodName", func(p *v1.Pod) string {
		if p == nil {
			return ""
		}
		return p.Name
	})

	driverPod := testutils.MakePod("driver", "driver-pg", "1")
	p1 := testutils.MakePod("p1", "gang-pg", "3")
	p2 := testutils.MakePod("p2", "gang-pg", "3")
	p3 := testutils.MakePod("p3", "gang-pg", "3")
	preemptP1 := testutils.MakePod("p1", "gang-pg", "2")
	preemptP2 := testutils.MakePod("p2", "gang-pg", "2")
	committedPod := st.MakePod().Name("committed").Namespace("default").UID("committed").Node("node1").Req(map[v1.ResourceName]string{v1.ResourceCPU: "3"}).Obj()
	victim := st.MakePod().Name("victim").Namespace("default").UID("victim").Node("node1").Req(map[v1.ResourceName]string{v1.ResourceCPU: "3"}).Obj()
	succP1 := testutils.MakePod("p1", "leaf-pg1", "2")
	succP2 := testutils.MakePod("p2", "leaf-pg2", "2")

	tests := []struct {
		name                     string
		node                     *v1.Node
		existingPods             []*v1.Pod
		cpgs                     []*schedulingv1beta1.CompositePodGroup
		pgs                      []*schedulingv1beta1.PodGroup
		pods                     []*v1.Pod
		rejectGroup              string
		committedVictims         []PreemptionVictim
		victims                  []PreemptionVictim
		wantWaitingForPreemption bool
		wantGroupResult          *GroupSchedulingResult
		wantPodFailedAncestors   map[string]*fwk.EntityKey
	}{
		{
			name:        "2-level CPG failure records root status and skipped leaves without children",
			node:        node,
			cpgs:        []*schedulingv1beta1.CompositePodGroup{testutils.MakeGangCompositePodGroup("root-cpg", "", 2)},
			pgs:         []*schedulingv1beta1.PodGroup{testutils.MakeGangPodGroup("leaf-pg1", "root-cpg", 1), testutils.MakeGangPodGroup("leaf-pg2", "root-cpg", 1)},
			pods:        []*v1.Pod{testutils.MakePod("p1", "leaf-pg1", "2"), testutils.MakePod("p2", "leaf-pg2", "2")},
			rejectGroup: "root-cpg",
			wantGroupResult: &GroupSchedulingResult{
				Key:     rootKey,
				Outcome: SchedulingOutcomeUnschedulable,
				Status:  fwk.NewStatus(fwk.Unschedulable, superpodReason).WithPlugin(pluginName),
				Children: []GroupSchedulingResult{
					{
						Key:            fwk.PodGroupKey("default", "leaf-pg1"),
						Outcome:        SchedulingOutcomeSkipped,
						Status:         fwk.NewStatus(fwk.Unschedulable, `ancestor composite pod group "root-cpg" is unschedulable`),
						FailedAncestor: &rootKey,
					},
					{
						Key:            fwk.PodGroupKey("default", "leaf-pg2"),
						Outcome:        SchedulingOutcomeSkipped,
						Status:         fwk.NewStatus(fwk.Unschedulable, `ancestor composite pod group "root-cpg" is unschedulable`),
						FailedAncestor: &rootKey,
					},
				},
			},
			wantPodFailedAncestors: map[string]*fwk.EntityKey{"p1": &rootKey, "p2": &rootKey},
		},
		{
			name: "3-level CPG root failure omits skipped mid-cpg children and points grandchild pods to root",
			node: node,
			cpgs: []*schedulingv1beta1.CompositePodGroup{
				testutils.MakeGangCompositePodGroup("root-cpg", "", 2),
				testutils.MakeGangCompositePodGroup("mid-cpg", "root-cpg", 2),
			},
			pgs: []*schedulingv1beta1.PodGroup{
				testutils.MakeGangPodGroup("driver-pg", "root-cpg", 1),
				testutils.MakeGangPodGroup("leaf-pg1", "mid-cpg", 1),
				testutils.MakeGangPodGroup("leaf-pg2", "mid-cpg", 1),
			},
			pods: []*v1.Pod{
				testutils.MakePod("driver", "driver-pg", "1"),
				testutils.MakePod("w1", "leaf-pg1", "2"),
				testutils.MakePod("w2", "leaf-pg2", "2"),
			},
			rejectGroup: "root-cpg",
			wantGroupResult: &GroupSchedulingResult{
				Key:     rootKey,
				Outcome: SchedulingOutcomeUnschedulable,
				Status:  fwk.NewStatus(fwk.Unschedulable, superpodReason).WithPlugin(pluginName),
				Children: []GroupSchedulingResult{
					{
						Key:            fwk.PodGroupKey("default", "driver-pg"),
						Outcome:        SchedulingOutcomeSkipped,
						Status:         fwk.NewStatus(fwk.Unschedulable, `ancestor composite pod group "root-cpg" is unschedulable`),
						FailedAncestor: &rootKey,
					},
					{
						Key:            midKey,
						Outcome:        SchedulingOutcomeSkipped,
						Status:         fwk.NewStatus(fwk.Unschedulable, `ancestor composite pod group "root-cpg" is unschedulable`),
						FailedAncestor: &rootKey,
					},
				},
			},
			wantPodFailedAncestors: map[string]*fwk.EntityKey{"driver": &rootKey, "w1": &rootKey, "w2": &rootKey},
		},
		{
			name: "3-level CPG failure distinguishes tentatively scheduled, unschedulable, and skipped entities",
			node: node,
			cpgs: []*schedulingv1beta1.CompositePodGroup{
				testutils.MakeGangCompositePodGroup("root-cpg", "", 2),
				testutils.MakeGangCompositePodGroup("mid-cpg", "root-cpg", 2),
			},
			pgs: []*schedulingv1beta1.PodGroup{
				testutils.MakeGangPodGroup("driver-pg", "root-cpg", 1),
				testutils.MakeGangPodGroup("leaf-pg1", "mid-cpg", 1),
				testutils.MakeGangPodGroup("leaf-pg2", "mid-cpg", 1),
			},
			pods: []*v1.Pod{
				driverPod,
				testutils.MakePod("w1", "leaf-pg1", "2"),
				testutils.MakePod("w2", "leaf-pg2", "2"),
			},
			rejectGroup: "mid-cpg",
			wantGroupResult: &GroupSchedulingResult{
				Key:     rootKey,
				Outcome: SchedulingOutcomeUnschedulable,
				Status:  fwk.NewStatus(fwk.Unschedulable, "0/1 placements are available, first placement status: scheduling policy's minimum threshold (2) cannot be satisfied: 1 scheduled, 1 unschedulable, 0 not-evaluated"),
				Children: []GroupSchedulingResult{
					{
						Key:            fwk.PodGroupKey("default", "driver-pg"),
						Outcome:        SchedulingOutcomeTentativelyScheduled,
						Status:         fwk.NewStatus(fwk.Unschedulable, `ancestor composite pod group "root-cpg" is unschedulable`),
						FailedAncestor: &rootKey,
						Pods: []PodSchedulingResult{
							{
								Pod:            driverPod,
								Outcome:        SchedulingOutcomeTentativelyScheduled,
								Status:         fwk.NewStatus(fwk.Unschedulable, `ancestor composite pod group "root-cpg" is unschedulable`),
								FailedAncestor: &rootKey,
							},
						},
					},
					{
						Key:     midKey,
						Outcome: SchedulingOutcomeUnschedulable,
						Status:  fwk.NewStatus(fwk.Unschedulable, superpodReason).WithPlugin(pluginName),
						Children: []GroupSchedulingResult{
							{
								Key:            fwk.PodGroupKey("default", "leaf-pg1"),
								Outcome:        SchedulingOutcomeSkipped,
								Status:         fwk.NewStatus(fwk.Unschedulable, `ancestor composite pod group "mid-cpg" is unschedulable`),
								FailedAncestor: &midKey,
							},
							{
								Key:            fwk.PodGroupKey("default", "leaf-pg2"),
								Outcome:        SchedulingOutcomeSkipped,
								Status:         fwk.NewStatus(fwk.Unschedulable, `ancestor composite pod group "mid-cpg" is unschedulable`),
								FailedAncestor: &midKey,
							},
						},
					},
				},
			},
			wantPodFailedAncestors: map[string]*fwk.EntityKey{"driver": &rootKey, "w1": &midKey, "w2": &midKey},
		},
		{
			name: "leaf PodGroup failure distinguishes tentatively scheduled, unschedulable, and skipped pods",
			node: smallNode,
			pgs:  []*schedulingv1beta1.PodGroup{testutils.MakeGangPodGroup("gang-pg", "", 3)},
			pods: []*v1.Pod{p1, p2, p3},
			wantGroupResult: &GroupSchedulingResult{
				Key:     gangPGKey,
				Outcome: SchedulingOutcomeUnschedulable,
				Status:  wantLeafGangStatus,
				Pods: []PodSchedulingResult{
					{Pod: p1, Outcome: SchedulingOutcomeTentativelyScheduled, Status: wantLeafGangStatus, FailedAncestor: &gangPGKey},
					{Pod: p2, Outcome: SchedulingOutcomeUnschedulable, Status: fwk.NewStatus(fwk.Unschedulable, "0/1 nodes are available: 1 Insufficient cpu.")},
					{Pod: p3, Outcome: SchedulingOutcomeSkipped, Status: wantLeafGangStatus, FailedAncestor: &gangPGKey},
				},
			},
			wantPodFailedAncestors: map[string]*fwk.EntityKey{"p1": &gangPGKey, "p2": nil, "p3": &gangPGKey},
		},
		{
			name:                     "Pass 2 (CommittedVictims) success preserves Pass 1 GroupResult",
			node:                     smallNode,
			pgs:                      []*schedulingv1beta1.PodGroup{testutils.MakeGangPodGroup("gang-pg", "", 2)},
			pods:                     []*v1.Pod{preemptP1, preemptP2},
			committedVictims:         []PreemptionVictim{&testVictim{name: "c", pods: []*v1.Pod{committedPod}}},
			wantWaitingForPreemption: true,
			wantGroupResult: &GroupSchedulingResult{
				Key:     gangPGKey,
				Outcome: SchedulingOutcomeUnschedulable,
				Status:  wantPreemptGangStatus,
				Pods: []PodSchedulingResult{
					{Pod: preemptP1, Outcome: SchedulingOutcomeUnschedulable, Status: fwk.NewStatus(fwk.Unschedulable, "0/1 nodes are available: 1 node is occupied by a committed victim.")},
					{Pod: preemptP2, Outcome: SchedulingOutcomeSkipped, Status: wantPreemptGangStatus, FailedAncestor: &gangPGKey},
				},
			},
			wantPodFailedAncestors: map[string]*fwk.EntityKey{"p1": nil, "p2": nil},
		},
		{
			name:                     "Pass 3 preemption success preserves pre-preemption GroupResult",
			node:                     smallNode,
			existingPods:             []*v1.Pod{victim},
			pgs:                      []*schedulingv1beta1.PodGroup{testutils.MakeGangPodGroup("gang-pg", "", 2)},
			pods:                     []*v1.Pod{preemptP1, preemptP2},
			victims:                  []PreemptionVictim{&testVictim{name: "v1", pods: []*v1.Pod{victim}}},
			wantWaitingForPreemption: true,
			wantGroupResult: &GroupSchedulingResult{
				Key:     gangPGKey,
				Outcome: SchedulingOutcomeUnschedulable,
				Status:  wantPreemptGangStatus,
				Pods: []PodSchedulingResult{
					{Pod: preemptP1, Outcome: SchedulingOutcomeUnschedulable, Status: fwk.NewStatus(fwk.Unschedulable, "0/1 nodes are available: 1 Insufficient cpu.")},
					{Pod: preemptP2, Outcome: SchedulingOutcomeSkipped, Status: wantPreemptGangStatus, FailedAncestor: &gangPGKey},
				},
			},
			wantPodFailedAncestors: map[string]*fwk.EntityKey{"p1": nil, "p2": nil},
		},
		{
			name: "Pass 1 success populates GroupResult with Scheduled outcomes",
			node: node,
			cpgs: []*schedulingv1beta1.CompositePodGroup{testutils.MakeGangCompositePodGroup("root-cpg", "", 2)},
			pgs:  []*schedulingv1beta1.PodGroup{testutils.MakeGangPodGroup("leaf-pg1", "root-cpg", 1), testutils.MakeGangPodGroup("leaf-pg2", "root-cpg", 1)},
			pods: []*v1.Pod{succP1, succP2},
			wantGroupResult: &GroupSchedulingResult{
				Key:     rootKey,
				Outcome: SchedulingOutcomeScheduled,
				Children: []GroupSchedulingResult{
					{
						Key:     fwk.PodGroupKey("default", "leaf-pg1"),
						Outcome: SchedulingOutcomeScheduled,
						Pods:    []PodSchedulingResult{{Pod: succP1, Outcome: SchedulingOutcomeScheduled}},
					},
					{
						Key:     fwk.PodGroupKey("default", "leaf-pg2"),
						Outcome: SchedulingOutcomeScheduled,
						Pods:    []PodSchedulingResult{{Pod: succP2, Outcome: SchedulingOutcomeScheduled}},
					},
				},
			},
			wantPodFailedAncestors: map[string]*fwk.EntityKey{"p1": nil, "p2": nil},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			var setupOpts []ft.SnapshotTestOption
			if tt.rejectGroup != "" {
				plugin := &fakeGroupRejectPlacementPlugin{rejectGroup: tt.rejectGroup, reason: superpodReason}
				setupOpts = append(setupOpts,
					ft.WithProfileModifier(func(prof *schedulerapi.KubeSchedulerProfile) {
						prof.Plugins.PlacementGenerate.Enabled = []schedulerapi.Plugin{{Name: plugin.Name()}}
					}),
					ft.WithOutOfTreeRegistry(frameworkruntime.Registry{
						plugin.Name(): func(_ context.Context, _ runtime.Object, _ fwk.Handle) (fwk.Plugin, error) {
							return plugin, nil
						},
					}),
				)
			}
			profileMap, snap, err := ft.SetupSnapshotTestWithPodGroups(ctx, t, tt.existingPods, []*v1.Node{tt.node}, tt.pgs, tt.cpgs, setupOpts...)
			if err != nil {
				t.Fatalf("SetupSnapshotTestWithPodGroups failed: %v", err)
			}

			opts := NewScheduleWorkloadOptions(true)
			opts.CommittedVictims = tt.committedVictims
			if len(tt.victims) > 0 {
				opts.PotentialVictims = slices.Values(tt.victims)
			}
			res := New(snap, profileMap, 0).ScheduleWorkload(ctx, tt.pods, opts)
			if res.WaitingForPreemption != tt.wantWaitingForPreemption {
				t.Errorf("WaitingForPreemption = %v, want %v (status: %v)", res.WaitingForPreemption, tt.wantWaitingForPreemption, res.Status)
			}
			if diff := cmp.Diff(tt.wantGroupResult, res.GroupResult, statusCmpOpt, podNameOpt); diff != "" {
				t.Errorf("GroupResult mismatch (-want +got):\n%s", diff)
			}
			gotPodFailedAncestors := make(map[string]*fwk.EntityKey, len(res.PodResults))
			for _, pr := range res.PodResults {
				gotPodFailedAncestors[pr.Pod.Name] = pr.FailedAncestor
			}
			if diff := cmp.Diff(tt.wantPodFailedAncestors, gotPodFailedAncestors); diff != "" {
				t.Errorf("PodResults FailedAncestor mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestGroupSchedulingResult_Find(t *testing.T) {
	root := fwk.CompositePodGroupKey("default", "root")
	mid := fwk.CompositePodGroupKey("default", "mid")
	leaf := fwk.PodGroupKey("default", "leaf")
	other := fwk.PodGroupKey("default", "other")
	tree := &GroupSchedulingResult{
		Key: root,
		Children: []GroupSchedulingResult{
			{Key: other},
			{
				Key: mid,
				Children: []GroupSchedulingResult{
					{Key: leaf, Outcome: SchedulingOutcomeSkipped},
				},
			},
		},
	}

	if got := tree.Find(root); got != tree {
		t.Errorf("Find(root) = %p, want %p", got, tree)
	}
	if got := tree.Find(leaf); got != &tree.Children[1].Children[0] {
		t.Errorf("Find(leaf) = %p, want %p", got, &tree.Children[1].Children[0])
	}
	if got := tree.Find(fwk.PodGroupKey("default", "missing")); got != nil {
		t.Errorf("Find(missing) = %+v, want nil", got)
	}
	// Same name with a different entity type must not match.
	if got := tree.Find(fwk.PodGroupKey("default", "mid")); got != nil {
		t.Errorf("Find(PodGroup mid) = %+v, want nil", got)
	}
	if got := (*GroupSchedulingResult)(nil).Find(root); got != nil {
		t.Errorf("nil.Find(root) = %+v, want nil", got)
	}
}

func TestSchedulingOutcome(t *testing.T) {
	ancestor := fwk.PodGroupKey("default", "gang-pg")
	tests := []struct {
		name           string
		evaluated      bool
		status         *fwk.Status
		failedAncestor *fwk.EntityKey
		want           SchedulingOutcome
	}{
		{
			name:      "not evaluated without failedAncestor",
			evaluated: false,
			status:    fwk.NewStatus(fwk.Unschedulable, "skipped"),
			want:      SchedulingOutcomeSkipped,
		},
		{
			name:           "not evaluated with failedAncestor and success status",
			evaluated:      false,
			status:         fwk.NewStatus(fwk.Success),
			failedAncestor: &ancestor,
			want:           SchedulingOutcomeSkipped,
		},
		{
			name:      "evaluated success without failedAncestor",
			evaluated: true,
			status:    fwk.NewStatus(fwk.Success),
			want:      SchedulingOutcomeScheduled,
		},
		{
			name:      "evaluated unschedulable without failedAncestor",
			evaluated: true,
			status:    fwk.NewStatus(fwk.Unschedulable, "no nodes"),
			want:      SchedulingOutcomeUnschedulable,
		},
		{
			name:           "evaluated success with failedAncestor",
			evaluated:      true,
			status:         fwk.NewStatus(fwk.Success),
			failedAncestor: &ancestor,
			want:           SchedulingOutcomeTentativelyScheduled,
		},
		{
			name:           "evaluated with status overwritten by failedAncestor",
			evaluated:      true,
			status:         fwk.NewStatus(fwk.Unschedulable, "ancestor failed"),
			failedAncestor: &ancestor,
			want:           SchedulingOutcomeTentativelyScheduled,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := schedulingOutcome(tt.evaluated, tt.status, tt.failedAncestor); got != tt.want {
				t.Errorf("schedulingOutcome(%v, %v, %v) = %q, want %q", tt.evaluated, tt.status, tt.failedAncestor, got, tt.want)
			}
		})
	}
}
