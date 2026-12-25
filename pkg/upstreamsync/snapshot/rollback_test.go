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
	"errors"
	"slices"
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
	schedulingv1beta1 "k8s.io/api/scheduling/v1beta1"
	"k8s.io/apimachinery/pkg/util/sets"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	fwk "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/features"
	"k8s.io/kubernetes/pkg/scheduler/backend/cache"
	st "k8s.io/kubernetes/pkg/scheduler/testing"
	ft "sigs.k8s.io/scheduler-library/pkg/framework/testing"
	testutils "sigs.k8s.io/scheduler-library/pkg/upstreamsync/testutils"
)

func TestUndoLogRunsEveryOperation(t *testing.T) {
	errB, errC := errors.New("b failed"), errors.New("c failed")
	var ul undoLog
	var order []string
	for _, op := range []struct {
		name string
		err  error
	}{{"a", nil}, {"b", errB}, {"c", errC}} {
		ul.registerOperation(func() error {
			order = append(order, op.name)
			return op.err
		})
	}

	if err := ul.restoreState(1); !errors.Is(err, errB) || !errors.Is(err, errC) {
		t.Errorf("restoreState(1) = %v, want both errors", err)
	}
	if err := ul.restoreState(0); err != nil {
		t.Errorf("restoreState(0) = %v, want nil", err)
	}
	if want := []string{"c", "b", "a"}; !slices.Equal(order, want) {
		t.Errorf("undo order = %v, want %v", order, want)
	}
}

func TestPreemptedPodChangedByCaller(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T, cs *ClusterSnapshot, victim *v1.Pod) error
	}{
		{
			name: "reverted transaction",
			run: func(t *testing.T, cs *ClusterSnapshot, victim *v1.Pod) error {
				return cs.Transaction(t.Context(), func() (TransactionResult, error) {
					_, err := cs.PreemptPods(t.Context(), []*v1.Pod{victim})
					victim.Spec.NodeName = ""
					return Revert, err
				})
			},
		},
		{
			name: "unpreempt",
			run: func(t *testing.T, cs *ClusterSnapshot, victim *v1.Pod) error {
				handle, err := cs.PreemptPods(t.Context(), []*v1.Pod{victim})
				if err != nil {
					return err
				}
				victim.Spec.NodeName = ""
				_, err = cs.Unpreempt(handle)
				return err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := st.MakeNode().Name("node1").Capacity(map[v1.ResourceName]string{v1.ResourcePods: "10"}).Obj()
			victim := makeScheduledTestPod("victim", "node1", "", "")
			cs, snap, _ := setupSnapshotTest(t.Context(), t, []*v1.Node{node}, []*v1.Pod{victim.DeepCopy()})
			if err := tt.run(t, cs, victim); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			ft.VerifySnapshot(t, snap, map[string]sets.Set[string]{"node1": sets.New("victim")})
		})
	}
}

// mayFitFunc is a PreemptionFilter that lets a test act while ScheduleWorkload runs.
type mayFitFunc func()

func (f mayFitFunc) PreemptVictim(PreemptionVictim)   {}
func (f mayFitFunc) UnpreemptVictim(PreemptionVictim) {}
func (f mayFitFunc) MayFit() bool                     { f(); return true }

func TestFailedRollback(t *testing.T) {
	featuregatetesting.SetFeatureGatesDuringTest(t, utilfeature.DefaultFeatureGate, featuregatetesting.FeatureOverrides{
		features.GenericWorkload: true,
	})
	failUndo := func(cs *ClusterSnapshot) {
		cs.undoLog.registerOperation(func() error { return errors.New("undo failed") })
	}
	scheduleWorkload := func(t *testing.T, cs *ClusterSnapshot, pods []*v1.Pod, dryRun bool, during func()) error {
		result := cs.ScheduleWorkload(t.Context(), pods, ScheduleWorkloadOptions{
			CommonSchedulingOptions:   CommonSchedulingOptions{DryRun: dryRun},
			WorkloadPreemptionOptions: WorkloadPreemptionOptions{PreemptionFilter: mayFitFunc(during)},
		})
		if result.Status.Code() != fwk.Error || len(result.PodResults) != 0 {
			t.Errorf("ScheduleWorkload = %+v, want only an Error status", result)
		}
		return result.Status.AsError()
	}

	tests := []struct {
		name    string
		run     func(t *testing.T, cs *ClusterSnapshot) error
		wantErr string
	}{
		{
			name: "ResetMutations",
			run: func(t *testing.T, cs *ClusterSnapshot) error {
				failUndo(cs)
				return cs.ResetMutations()
			},
			wantErr: "undo failed",
		},
		{
			name: "Transaction",
			run: func(t *testing.T, cs *ClusterSnapshot) error {
				return cs.Transaction(t.Context(), func() (TransactionResult, error) {
					failUndo(cs)
					return Revert, nil
				})
			},
			wantErr: "undo failed",
		},
		{
			name: "SchedulePods",
			run: func(t *testing.T, cs *ClusterSnapshot) error {
				placement, err := cs.MakePlacement([]string{"node1"})
				if err != nil {
					t.Fatalf("MakePlacement = %v, want nil", err)
				}
				pods := func(yield func(*v1.Pod) bool) {
					failUndo(cs)
					yield(testutils.MakePod("p1", "", "1"))
				}
				_, err = cs.schedulePods(t.Context(), pods, placement, SchedulePodsOptions{
					CommonSchedulingOptions: CommonSchedulingOptions{DryRun: true},
				})
				return err
			},
			wantErr: "undo failed",
		},
		{
			name: "pod scheduled again after its preemption",
			run: func(t *testing.T, cs *ClusterSnapshot) error {
				placement, err := cs.MakePlacement([]string{"node1"})
				if err != nil {
					t.Fatalf("MakePlacement = %v, want nil", err)
				}
				pods := []*v1.Pod{testutils.MakePod("p1", "", "1")}
				results, err := cs.SchedulePods(t.Context(), pods, placement, SchedulePodsOptions{})
				if err != nil || !results[0].Status.IsSuccess() {
					t.Fatalf("SchedulePods = %+v, %v, want success", results, err)
				}
				if _, err := cs.PreemptPods(t.Context(), []*v1.Pod{results[0].Pod}); err != nil {
					t.Fatalf("PreemptPods = %v, want nil", err)
				}
				// Undoing this makes the scheduler forget the first assumption too.
				if _, err := cs.SchedulePods(t.Context(), pods, placement, SchedulePodsOptions{
					CommonSchedulingOptions: CommonSchedulingOptions{DryRun: true},
				}); err != nil {
					t.Fatalf("SchedulePods = %v, want nil", err)
				}
				return cs.ResetMutations()
			},
			wantErr: "failed to remove pod default/p1 from node node1",
		},
		{
			name: "ScheduleWorkload within a transaction",
			run: func(t *testing.T, cs *ClusterSnapshot) error {
				return cs.Transaction(t.Context(), func() (TransactionResult, error) {
					err := scheduleWorkload(t, cs, []*v1.Pod{testutils.MakePod("p1", "pg", "1")}, true, func() { failUndo(cs) })
					if err == nil || !strings.Contains(err.Error(), "undo failed") {
						t.Errorf("ScheduleWorkload = %v, want the failed undo", err)
					}
					return Revert, nil
				})
			},
			wantErr: "undo failed",
		},
		{
			name: "ScheduleWorkload with an unscheduled pod",
			run: func(t *testing.T, cs *ClusterSnapshot) error {
				small, big := testutils.MakePod("small", "pg", "1"), testutils.MakePod("big", "pg", "100")
				err := scheduleWorkload(t, cs, []*v1.Pod{small, big}, false, func() {
					if err := cs.schedulerSnapshot.RemovePodGroupMember(big); err != nil {
						t.Errorf("RemovePodGroupMember = %v, want nil", err)
					}
				})
				if small.Spec.NodeName != "" {
					t.Errorf("small has node name %q, want none", small.Spec.NodeName)
				}
				return err
			},
			wantErr: "failed to remove pod group member default/big",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := st.MakeNode().Name("node1").Capacity(map[v1.ResourceName]string{v1.ResourceCPU: "4", v1.ResourcePods: "10"}).Obj()
			victim := makeScheduledTestPod("victim", "node1", "", "1")
			profiles, snap, err := ft.SetupSnapshotTestWithPodGroups(t.Context(), t, []*v1.Pod{victim}, []*v1.Node{node},
				[]*schedulingv1beta1.PodGroup{testutils.MakeBasicPodGroup("pg", "")}, nil)
			if err != nil {
				t.Fatalf("failed to set up snapshot: %v", err)
			}
			cs := New(snap, profiles, 0)
			handle, err := cs.PreemptPods(t.Context(), []*v1.Pod{victim})
			if err != nil {
				t.Fatalf("PreemptPods = %v, want nil", err)
			}

			if err := tt.run(t, cs); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("got error %v, want %q", err, tt.wantErr)
			}
			if _, err := cs.Unpreempt(handle); err == nil || !strings.Contains(err.Error(), "handle is invalid") {
				t.Errorf("Unpreempt = %v, want an invalid handle", err)
			}
			if err := cs.ResetMutations(); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("ResetMutations = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestPodUndoFails(t *testing.T) {
	node := st.MakeNode().Name("node1").Capacity(map[v1.ResourceName]string{v1.ResourcePods: "10"}).Obj()
	pod := makeScheduledTestPod("p1", "node1", "", "")
	snap := newSnapshot(nil, []*v1.Node{node})
	undoAdd, err := addPodToNode(t.Context(), snap, pod, "node1")
	if err != nil {
		t.Fatalf("addPodToNode = %v, want nil", err)
	}
	undoRemove, err := removePodFromNode(t.Context(), snap, pod)
	if err != nil {
		t.Fatalf("removePodFromNode = %v, want nil", err)
	}

	if err := undoAdd(); err == nil {
		t.Error("undoing addPodToNode succeeded although the pod is gone")
	}
	pod.Spec.NodeName = "missing"
	if err := undoRemove(); err == nil {
		t.Error("undoing removePodFromNode succeeded although the node is missing")
	}
}

func TestPodGroupUndoFails(t *testing.T) {
	featuregatetesting.SetFeatureGatesDuringTest(t, utilfeature.DefaultFeatureGate, featuregatetesting.FeatureOverrides{
		features.GenericWorkload:                 true,
		features.TopologyAwareWorkloadScheduling: true,
		features.CompositePodGroup:               true,
	})
	pg := testutils.MakeBasicPodGroup("pg", "")
	cpg := testutils.MakeBasicCompositePodGroup("cpg", "")
	tests := []struct {
		name   string
		exists *fwk.GenericPodGroup
		mutate func(t *testing.T, cs *ClusterSnapshot) error
		// interfere changes the snapshot behind the undo log.
		interfere func(snap *cache.Snapshot) error
		wantErr   string
	}{
		{
			name:      "AddPodGroup",
			mutate:    func(t *testing.T, cs *ClusterSnapshot) error { return cs.AddPodGroup(t.Context(), pg) },
			interfere: func(snap *cache.Snapshot) error { return snap.RemoveGenericPodGroup(fwk.NewGenericPodGroup(pg)) },
			wantErr:   "failed to remove pod group default/pg",
		},
		{
			name:      "RemovePodGroup",
			exists:    fwk.NewGenericPodGroup(pg),
			mutate:    func(t *testing.T, cs *ClusterSnapshot) error { return cs.RemovePodGroup(t.Context(), pg) },
			interfere: func(snap *cache.Snapshot) error { return snap.AddGenericPodGroup(fwk.NewGenericPodGroup(pg)) },
			wantErr:   "failed to restore pod group default/pg",
		},
		{
			name:   "AddCompositePodGroup",
			mutate: func(t *testing.T, cs *ClusterSnapshot) error { return cs.AddCompositePodGroup(t.Context(), cpg) },
			interfere: func(snap *cache.Snapshot) error {
				return snap.RemoveGenericPodGroup(fwk.NewGenericCompositePodGroup(cpg))
			},
			wantErr: "failed to remove composite pod group default/cpg",
		},
		{
			name:      "RemoveCompositePodGroup",
			exists:    fwk.NewGenericCompositePodGroup(cpg),
			mutate:    func(t *testing.T, cs *ClusterSnapshot) error { return cs.RemoveCompositePodGroup(t.Context(), cpg) },
			interfere: func(snap *cache.Snapshot) error { return snap.AddGenericPodGroup(fwk.NewGenericCompositePodGroup(cpg)) },
			wantErr:   "failed to restore composite pod group default/cpg",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			snap := cache.NewEmptySnapshot()
			if tt.exists != nil {
				if err := snap.AddGenericPodGroup(tt.exists); err != nil {
					t.Fatalf("AddGenericPodGroup = %v, want nil", err)
				}
			}
			cs := New(snap, nil, 0)
			if err := errors.Join(tt.mutate(t, cs), tt.interfere(snap)); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if err := cs.ResetMutations(); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("ResetMutations = %v, want %q", err, tt.wantErr)
			}
		})
	}
}
