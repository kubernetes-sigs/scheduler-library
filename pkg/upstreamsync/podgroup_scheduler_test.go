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

package upstreamsync

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	schedulingv1beta1 "k8s.io/api/scheduling/v1beta1"
	"k8s.io/apimachinery/pkg/runtime"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/klog/v2"
	fwk "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/features"
	"k8s.io/kubernetes/pkg/scheduler"
	schedulerapi "k8s.io/kubernetes/pkg/scheduler/apis/config"
	"k8s.io/kubernetes/pkg/scheduler/backend/cache"
	"k8s.io/kubernetes/pkg/scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/defaultbinder"
	plfeature "k8s.io/kubernetes/pkg/scheduler/framework/plugins/feature"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/gangscheduling"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/noderesources"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/queuesort"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/topologyaware"
	frameworkruntime "k8s.io/kubernetes/pkg/scheduler/framework/runtime"
	st "k8s.io/kubernetes/pkg/scheduler/testing"
	tf "k8s.io/kubernetes/pkg/scheduler/testing/framework"
	"k8s.io/utils/ptr"
	testutils "sigs.k8s.io/scheduler-library/pkg/upstreamsync/testutils"
)

func mustQueuedPodInfo(t *testing.T, pod *v1.Pod, index int) *framework.QueuedPodInfo {
	t.Helper()
	pInfo, err := framework.NewPodInfo(pod)
	if err != nil {
		t.Fatalf("NewPodInfo(%s) failed: %v", pod.Name, err)
	}
	return &framework.QueuedPodInfo{
		PodInfo: pInfo,
		QueueingParams: framework.QueueingParams{
			Timestamp: time.Unix(0, int64(index)),
		},
	}
}

func cloneStatus(s *fwk.Status) *fwk.Status {
	if s == nil {
		return nil
	}
	return s.Clone()
}

// entityKeyPtr converts a (key, ok) FailedAncestor result to a pointer for ptr.Equal comparisons.
func entityKeyPtr(key fwk.EntityKey, ok bool) *fwk.EntityKey {
	if !ok {
		return nil
	}
	return &key
}

func TestCompletePodGroupAlgorithmResult(t *testing.T) {
	pg := testutils.MakeGangPodGroup("pg1", "", 3)
	pgInfo := framework.NewPodGroupInfo(fwk.NewGenericPodGroup(pg))
	pgKey := pgInfo.GetKey()
	ancestorKey := fwk.CompositePodGroupKey("default", "root-cpg")

	qpi1 := mustQueuedPodInfo(t, testutils.MakePod("pod1", "pg1", "1"), 0)
	qpi2 := mustQueuedPodInfo(t, testutils.MakePod("pod2", "pg1", "1"), 1)
	qpi3 := mustQueuedPodInfo(t, testutils.MakePod("pod3", "pg1", "1"), 2)
	qpi4 := mustQueuedPodInfo(t, testutils.MakePod("pod4", "pg1", "1"), 3)

	type wantPod struct {
		name           string
		code           fwk.Code
		msgSub         string
		nodeName       string
		failedAncestor *fwk.EntityKey
	}

	tests := []struct {
		name                string
		queuedPods          []*framework.QueuedPodInfo
		groupStatus         *fwk.Status
		groupFailedAncestor *fwk.EntityKey
		podResults          []PodScheduledResult
		wantPods            []wantPod
		checkSkipped        bool
	}{
		{
			name:        "success keeps all evaluated pod results intact",
			queuedPods:  []*framework.QueuedPodInfo{qpi1, qpi2, qpi3},
			groupStatus: nil,
			podResults: []PodScheduledResult{
				{podInfo: qpi1, scheduleResult: scheduler.ScheduleResult{SuggestedHost: "node1"}, status: nil},
				{podInfo: qpi2, scheduleResult: scheduler.ScheduleResult{SuggestedHost: "node1"}, status: nil},
				{podInfo: qpi3, scheduleResult: scheduler.ScheduleResult{SuggestedHost: "node2"}, status: nil},
			},
			wantPods: []wantPod{
				{name: "pod1", code: fwk.Success, nodeName: "node1"},
				{name: "pod2", code: fwk.Success, nodeName: "node1"},
				{name: "pod3", code: fwk.Success, nodeName: "node2"},
			},
		},
		{
			name:        "unschedulable group overwrites successful pods and backfills skipped pods",
			queuedPods:  []*framework.QueuedPodInfo{qpi1, qpi2, qpi3},
			groupStatus: fwk.NewStatus(fwk.Unschedulable, "fewer than minCount pods fit"),
			podResults: []PodScheduledResult{
				{podInfo: qpi1, scheduleResult: scheduler.ScheduleResult{SuggestedHost: "node1"}, status: nil},
				{podInfo: qpi2, status: fwk.NewStatus(fwk.Unschedulable, "insufficient cpu")},
			},
			wantPods: []wantPod{
				{name: "pod1", code: fwk.Unschedulable, msgSub: "fewer than minCount pods fit", nodeName: "node1", failedAncestor: &pgKey},
				{name: "pod2", code: fwk.Unschedulable, msgSub: "insufficient cpu"},
				{name: "pod3", code: fwk.Unschedulable, msgSub: "fewer than minCount pods fit", failedAncestor: &pgKey},
			},
			checkSkipped: true,
		},
		{
			name:        "unschedulable group with all pods evaluated still overwrites successful pods",
			queuedPods:  []*framework.QueuedPodInfo{qpi1, qpi2, qpi3},
			groupStatus: fwk.NewStatus(fwk.Unschedulable, "group quorum not met"),
			podResults: []PodScheduledResult{
				{podInfo: qpi1, scheduleResult: scheduler.ScheduleResult{SuggestedHost: "node1"}, status: nil},
				{podInfo: qpi2, status: fwk.NewStatus(fwk.Unschedulable, "insufficient cpu")},
				{podInfo: qpi3, status: fwk.NewStatus(fwk.Unschedulable, "insufficient memory")},
			},
			wantPods: []wantPod{
				{name: "pod1", code: fwk.Unschedulable, msgSub: "group quorum not met", nodeName: "node1", failedAncestor: &pgKey},
				{name: "pod2", code: fwk.Unschedulable, msgSub: "insufficient cpu"},
				{name: "pod3", code: fwk.Unschedulable, msgSub: "insufficient memory"},
			},
		},
		{
			name:        "error group rewrites non-error pods and skipped pods to parent error",
			queuedPods:  []*framework.QueuedPodInfo{qpi1, qpi2, qpi3, qpi4},
			groupStatus: fwk.AsStatus(errors.New("plugin boom")),
			podResults: []PodScheduledResult{
				{podInfo: qpi1, scheduleResult: scheduler.ScheduleResult{SuggestedHost: "node1"}, status: nil},
				{podInfo: qpi2, status: fwk.NewStatus(fwk.Unschedulable, "insufficient cpu")},
				{podInfo: qpi3, status: fwk.AsStatus(errors.New("pod3 specific error"))},
			},
			wantPods: []wantPod{
				{name: "pod1", code: fwk.Error, msgSub: `parent pod group "pg1" encountered an error`, nodeName: "node1", failedAncestor: &pgKey},
				{name: "pod2", code: fwk.Error, msgSub: `parent pod group "pg1" encountered an error`, failedAncestor: &pgKey},
				{name: "pod3", code: fwk.Error, msgSub: "pod3 specific error"},
				{name: "pod4", code: fwk.Error, msgSub: `parent pod group "pg1" encountered an error`, failedAncestor: &pgKey},
			},
			checkSkipped: true,
		},
		{
			name:                "preserves propagated failedAncestor from composite ancestor",
			queuedPods:          []*framework.QueuedPodInfo{qpi1, qpi2},
			groupStatus:         fwk.NewStatus(fwk.Unschedulable, `ancestor composite pod group "root-cpg" is unschedulable`),
			groupFailedAncestor: &ancestorKey,
			podResults: []PodScheduledResult{
				{podInfo: qpi1, scheduleResult: scheduler.ScheduleResult{SuggestedHost: "node1"}, status: nil},
			},
			wantPods: []wantPod{
				{name: "pod1", code: fwk.Unschedulable, msgSub: `ancestor composite pod group "root-cpg" is unschedulable`, nodeName: "node1", failedAncestor: &ancestorKey},
				{name: "pod2", code: fwk.Unschedulable, msgSub: `ancestor composite pod group "root-cpg" is unschedulable`, failedAncestor: &ancestorKey},
			},
			checkSkipped: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pgState := framework.NewCycleState()
			initialLen := len(tt.podResults)
			res := &PodGroupScheduledResult{
				podGroupInfo:   pgInfo,
				podResults:     append([]PodScheduledResult(nil), tt.podResults...),
				status:         cloneStatus(tt.groupStatus),
				failedAncestor: tt.groupFailedAncestor,
			}

			got := completePodGroupAlgorithmResult(tt.queuedPods, pgState, res)
			if len(got.PodResults()) != len(tt.wantPods) {
				t.Fatalf("len(PodResults()) = %d, want %d", len(got.PodResults()), len(tt.wantPods))
			}

			for i, want := range tt.wantPods {
				pRes := got.PodResults()[i]
				if pRes.GetPod().Name != want.name {
					t.Errorf("podResults[%d].GetPod().Name = %q, want %q", i, pRes.GetPod().Name, want.name)
				}
				if pRes.Status().Code() != want.code {
					t.Errorf("podResults[%d] (%s) status code = %v, want %v (msg=%q)", i, want.name, pRes.Status().Code(), want.code, pRes.Status().Message())
				}
				if want.msgSub != "" && !strings.Contains(pRes.Status().Message(), want.msgSub) {
					t.Errorf("podResults[%d] (%s) status message = %q, want substring %q", i, want.name, pRes.Status().Message(), want.msgSub)
				}
				if pRes.GetNodeName() != want.nodeName {
					t.Errorf("podResults[%d] (%s) nodeName = %q, want %q", i, want.name, pRes.GetNodeName(), want.nodeName)
				}
				if gotAncestor := entityKeyPtr(pRes.FailedAncestor()); !ptr.Equal(gotAncestor, want.failedAncestor) {
					t.Errorf("podResults[%d] (%s) FailedAncestor() = %v, want %v", i, want.name, gotAncestor, want.failedAncestor)
				}
				if tt.checkSkipped && i >= initialLen {
					cs := pRes.GetCycleState()
					if cs == nil {
						t.Errorf("skipped pod %s has nil CycleState", want.name)
						continue
					}
					if cs.GetPodGroupCycleState() != pgState {
						t.Errorf("skipped pod %s PodGroupCycleState does not match root pgState", want.name)
					}
					if cs.GetPlacementCycleState() == nil || cs.GetPlacementCycleState().GetPodGroupCycleState() != pgState {
						t.Errorf("skipped pod %s PlacementCycleState not linked to root pgState", want.name)
					}
				}
			}
		})
	}
}

func TestCompleteCompositePodGroupAlgorithmResultMap(t *testing.T) {
	pgInfo1 := framework.NewPodGroupInfo(fwk.NewGenericPodGroup(testutils.MakeGangPodGroup("pg1", "sub1", 1)))
	pgInfo2 := framework.NewPodGroupInfo(fwk.NewGenericPodGroup(testutils.MakeGangPodGroup("pg2", "sub1", 1)))
	subInfo1 := framework.NewPodGroupInfo(fwk.NewGenericCompositePodGroup(testutils.MakeGangCompositePodGroup("sub1", "root", 2)), pgInfo1, pgInfo2)

	pgInfo3 := framework.NewPodGroupInfo(fwk.NewGenericPodGroup(testutils.MakeGangPodGroup("pg3", "sub2", 1)))
	pgInfo4 := framework.NewPodGroupInfo(fwk.NewGenericPodGroup(testutils.MakeGangPodGroup("pg4", "sub2", 1)))
	subInfo2 := framework.NewPodGroupInfo(fwk.NewGenericCompositePodGroup(testutils.MakeGangCompositePodGroup("sub2", "root", 2)), pgInfo3, pgInfo4)

	rootInfo := framework.NewPodGroupInfo(fwk.NewGenericCompositePodGroup(testutils.MakeGangCompositePodGroup("root", "", 2)), subInfo1, subInfo2)
	rootKey := rootInfo.GetKey()
	sub1Key := subInfo1.GetKey()
	sub2Key := subInfo2.GetKey()

	tests := []struct {
		name                string
		initialStatuses     map[*framework.PodGroupInfo]*fwk.Status
		wantStatuses        map[*framework.PodGroupInfo]*fwk.Status
		wantFailedAncestors map[*framework.PodGroupInfo]*fwk.EntityKey
	}{
		{
			name: "all groups succeed",
			initialStatuses: map[*framework.PodGroupInfo]*fwk.Status{
				rootInfo: nil,
				subInfo1: nil,
				pgInfo1:  nil,
				pgInfo2:  nil,
				subInfo2: nil,
				pgInfo3:  nil,
				pgInfo4:  nil,
			},
			wantStatuses: map[*framework.PodGroupInfo]*fwk.Status{
				rootInfo: nil,
				subInfo1: nil,
				pgInfo1:  nil,
				pgInfo2:  nil,
				subInfo2: nil,
				pgInfo3:  nil,
				pgInfo4:  nil,
			},
		},
		{
			name: "root unschedulable propagates to successful and unevaluated descendants while keeping specific child failure",
			initialStatuses: map[*framework.PodGroupInfo]*fwk.Status{
				rootInfo: fwk.NewStatus(fwk.Unschedulable, "root unschedulable"),
				subInfo1: nil,
				pgInfo1:  nil,
				pgInfo2:  nil,
				subInfo2: fwk.NewStatus(fwk.Unschedulable, "sub2 unschedulable"),
				pgInfo3:  fwk.NewStatus(fwk.Unschedulable, "pg3 unschedulable"),
				// pgInfo4 omitted (unevaluated)
			},
			wantStatuses: map[*framework.PodGroupInfo]*fwk.Status{
				rootInfo: fwk.NewStatus(fwk.Unschedulable, "root unschedulable"),
				subInfo1: fwk.NewStatus(fwk.Unschedulable, `ancestor composite pod group "root" is unschedulable`),
				pgInfo1:  fwk.NewStatus(fwk.Unschedulable, `ancestor composite pod group "root" is unschedulable`),
				pgInfo2:  fwk.NewStatus(fwk.Unschedulable, `ancestor composite pod group "root" is unschedulable`),
				subInfo2: fwk.NewStatus(fwk.Unschedulable, "sub2 unschedulable"),
				pgInfo3:  fwk.NewStatus(fwk.Unschedulable, "pg3 unschedulable"),
				pgInfo4:  fwk.NewStatus(fwk.Unschedulable, `ancestor composite pod group "sub2" is unschedulable`),
			},
			wantFailedAncestors: map[*framework.PodGroupInfo]*fwk.EntityKey{
				subInfo1: &rootKey,
				pgInfo1:  &rootKey,
				pgInfo2:  &rootKey,
				pgInfo4:  &sub2Key,
			},
		},
		{
			name: "root unschedulable and unresolvable propagates code to successful and unevaluated descendants while keeping specific child failure",
			initialStatuses: map[*framework.PodGroupInfo]*fwk.Status{
				rootInfo: fwk.NewStatus(fwk.UnschedulableAndUnresolvable, "root unresolvable"),
				subInfo1: nil,
				pgInfo1:  nil,
				// pgInfo2 omitted (unevaluated)
				subInfo2: fwk.NewStatus(fwk.Unschedulable, "sub2 unschedulable"),
				pgInfo3:  nil,
				// pgInfo4 omitted (unevaluated)
			},
			wantStatuses: map[*framework.PodGroupInfo]*fwk.Status{
				rootInfo: fwk.NewStatus(fwk.UnschedulableAndUnresolvable, "root unresolvable"),
				subInfo1: fwk.NewStatus(fwk.UnschedulableAndUnresolvable, `ancestor composite pod group "root" is unschedulable`),
				pgInfo1:  fwk.NewStatus(fwk.UnschedulableAndUnresolvable, `ancestor composite pod group "root" is unschedulable`),
				pgInfo2:  fwk.NewStatus(fwk.UnschedulableAndUnresolvable, `ancestor composite pod group "root" is unschedulable`),
				subInfo2: fwk.NewStatus(fwk.Unschedulable, "sub2 unschedulable"),
				pgInfo3:  fwk.NewStatus(fwk.Unschedulable, `ancestor composite pod group "sub2" is unschedulable`),
				pgInfo4:  fwk.NewStatus(fwk.Unschedulable, `ancestor composite pod group "sub2" is unschedulable`),
			},
			wantFailedAncestors: map[*framework.PodGroupInfo]*fwk.EntityKey{
				subInfo1: &rootKey,
				pgInfo1:  &rootKey,
				pgInfo2:  &rootKey,
				pgInfo3:  &sub2Key,
				pgInfo4:  &sub2Key,
			},
		},
		{
			name: "root error overrides child non-error failure and unevaluated descendants",
			initialStatuses: map[*framework.PodGroupInfo]*fwk.Status{
				rootInfo: fwk.AsStatus(errors.New("root error")),
				subInfo1: fwk.NewStatus(fwk.Unschedulable, "sub1 unschedulable"),
				pgInfo1:  fwk.NewStatus(fwk.Unschedulable, "pg1 unschedulable"),
				// pgInfo2, subInfo2, pgInfo3, pgInfo4 omitted
			},
			wantStatuses: map[*framework.PodGroupInfo]*fwk.Status{
				rootInfo: fwk.AsStatus(errors.New("root error")),
				subInfo1: fwk.AsStatus(errors.New(`ancestor composite pod group "root" encountered an error`)),
				pgInfo1:  fwk.AsStatus(errors.New(`ancestor composite pod group "root" encountered an error`)),
				pgInfo2:  fwk.AsStatus(errors.New(`ancestor composite pod group "root" encountered an error`)),
				subInfo2: fwk.AsStatus(errors.New(`ancestor composite pod group "root" encountered an error`)),
				pgInfo3:  fwk.AsStatus(errors.New(`ancestor composite pod group "root" encountered an error`)),
				pgInfo4:  fwk.AsStatus(errors.New(`ancestor composite pod group "root" encountered an error`)),
			},
			wantFailedAncestors: map[*framework.PodGroupInfo]*fwk.EntityKey{
				subInfo1: &rootKey,
				pgInfo1:  &rootKey,
				pgInfo2:  &rootKey,
				subInfo2: &rootKey,
				pgInfo3:  &rootKey,
				pgInfo4:  &rootKey,
			},
		},
		{
			name: "child error is preserved when root also has error and propagates to child subtree",
			initialStatuses: map[*framework.PodGroupInfo]*fwk.Status{
				rootInfo: fwk.AsStatus(errors.New("root error")),
				subInfo1: fwk.AsStatus(errors.New("sub1 error")),
				pgInfo1:  nil,
				subInfo2: fwk.NewStatus(fwk.Unschedulable, "sub2 unschedulable"),
			},
			wantStatuses: map[*framework.PodGroupInfo]*fwk.Status{
				rootInfo: fwk.AsStatus(errors.New("root error")),
				subInfo1: fwk.AsStatus(errors.New("sub1 error")),
				pgInfo1:  fwk.AsStatus(errors.New(`ancestor composite pod group "sub1" encountered an error`)),
				pgInfo2:  fwk.AsStatus(errors.New(`ancestor composite pod group "sub1" encountered an error`)),
				subInfo2: fwk.AsStatus(errors.New(`ancestor composite pod group "root" encountered an error`)),
				pgInfo3:  fwk.AsStatus(errors.New(`ancestor composite pod group "root" encountered an error`)),
				pgInfo4:  fwk.AsStatus(errors.New(`ancestor composite pod group "root" encountered an error`)),
			},
			wantFailedAncestors: map[*framework.PodGroupInfo]*fwk.EntityKey{
				pgInfo1:  &sub1Key,
				pgInfo2:  &sub1Key,
				subInfo2: &rootKey,
				pgInfo3:  &rootKey,
				pgInfo4:  &rootKey,
			},
		},
		{
			name: "mid-level composite failure leaves successful sibling branch untouched",
			initialStatuses: map[*framework.PodGroupInfo]*fwk.Status{
				rootInfo: nil,
				subInfo1: nil,
				pgInfo1:  nil,
				pgInfo2:  nil,
				subInfo2: fwk.NewStatus(fwk.Unschedulable, "sub2 unschedulable"),
				pgInfo3:  nil,
				// pgInfo4 omitted
			},
			wantStatuses: map[*framework.PodGroupInfo]*fwk.Status{
				rootInfo: nil,
				subInfo1: nil,
				pgInfo1:  nil,
				pgInfo2:  nil,
				subInfo2: fwk.NewStatus(fwk.Unschedulable, "sub2 unschedulable"),
				pgInfo3:  fwk.NewStatus(fwk.Unschedulable, `ancestor composite pod group "sub2" is unschedulable`),
				pgInfo4:  fwk.NewStatus(fwk.Unschedulable, `ancestor composite pod group "sub2" is unschedulable`),
			},
			wantFailedAncestors: map[*framework.PodGroupInfo]*fwk.EntityKey{
				pgInfo3: &sub2Key,
				pgInfo4: &sub2Key,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pgResults := make(map[fwk.EntityKey]*PodGroupScheduledResult, len(tt.initialStatuses))
			for pgi, status := range tt.initialStatuses {
				pgResults[pgi.GetKey()] = &PodGroupScheduledResult{
					podGroupInfo: pgi,
					status:       cloneStatus(status),
				}
			}

			completeCompositePodGroupAlgorithmResultMap(rootInfo, pgResults)

			if len(pgResults) != len(tt.wantStatuses) {
				t.Fatalf("len(pgResults) = %d, want %d", len(pgResults), len(tt.wantStatuses))
			}
			for pgi, want := range tt.wantStatuses {
				got, ok := pgResults[pgi.GetKey()]
				if !ok {
					t.Errorf("missing result for %v", pgi.GetKey())
					continue
				}
				if got.Status().Code() != want.Code() {
					t.Errorf("%v status code = %v, want %v (msg=%q)", pgi.GetKey(), got.Status().Code(), want.Code(), got.Status().Message())
				}
				if got.Status().Message() != want.Message() {
					t.Errorf("%v status message = %q, want %q", pgi.GetKey(), got.Status().Message(), want.Message())
				}
				wantAncestor := tt.wantFailedAncestors[pgi]
				if gotAncestor := entityKeyPtr(got.FailedAncestor()); !ptr.Equal(gotAncestor, wantAncestor) {
					t.Errorf("%v FailedAncestor() = %v, want %v", pgi.GetKey(), gotAncestor, wantAncestor)
				}
			}
		})
	}
}

type unimplementedCache struct {
	cache.Cache
}

type noopPodNominator struct{}

func (*noopPodNominator) AddNominatedPod(klog.Logger, fwk.PodInfo, *fwk.NominatingInfo) {}
func (*noopPodNominator) DeleteNominatedPodIfExists(*v1.Pod)                            {}
func (*noopPodNominator) UpdateNominatedPod(klog.Logger, *v1.Pod, fwk.PodInfo)          {}
func (*noopPodNominator) NominatedPodsForNode(klog.Logger, string) []fwk.PodInfo        { return nil }

func newTestPodGroupFramework(t *testing.T, snap *cache.Snapshot) framework.Framework {
	t.Helper()
	InitMetricsOnce()
	fts := plfeature.NewSchedulerFeaturesFromGates(utilfeature.DefaultFeatureGate)
	registeredPlugins := []tf.RegisterPluginFunc{
		tf.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
		tf.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
		tf.RegisterPluginAsExtensions(noderesources.Name, func(ctx context.Context, args runtime.Object, fh fwk.Handle) (fwk.Plugin, error) {
			return noderesources.NewFit(ctx, &schedulerapi.NodeResourcesFitArgs{
				ScoringStrategy: &schedulerapi.ScoringStrategy{Type: schedulerapi.LeastAllocated},
			}, fh, fts)
		}, "PreFilter", "Filter"),
		tf.RegisterPluginAsExtensions(gangscheduling.Name, func(ctx context.Context, args runtime.Object, fh fwk.Handle) (fwk.Plugin, error) {
			return gangscheduling.New(ctx, args, fh, fts)
		}, "PlacementFeasible"),
		tf.RegisterPluginAsExtensions(topologyaware.Name, func(ctx context.Context, args runtime.Object, fh fwk.Handle) (fwk.Plugin, error) {
			return topologyaware.New(ctx, args, fh, fts)
		}, "PlacementGenerate"),
	}
	f, err := tf.NewFramework(
		t.Context(),
		registeredPlugins,
		v1.DefaultSchedulerName,
		frameworkruntime.WithSnapshotSharedLister(snap),
		frameworkruntime.WithPodGroupManager(&snapshotPodGroupManager{Snapshot: snap}),
		frameworkruntime.WithPodNominator(&noopPodNominator{}),
	)
	if err != nil {
		t.Fatalf("tf.NewFramework failed: %v", err)
	}
	return f
}

func TestCompleteAlgorithmResult_FromUpstream(t *testing.T) {
	featuregatetesting.SetFeatureGatesDuringTest(t, utilfeature.DefaultFeatureGate, featuregatetesting.FeatureOverrides{
		features.GenericWorkload:                 true,
		features.TopologyAwareWorkloadScheduling: true,
		features.CompositePodGroup:               true,
	})

	t.Run("CompletePodGroupAlgorithmResult converts upstream result and backfills skipped pods", func(t *testing.T) {
		node := st.MakeNode().Name("node1").Capacity(map[v1.ResourceName]string{
			v1.ResourceCPU:    "1",
			v1.ResourceMemory: "4Gi",
			v1.ResourcePods:   "10",
		}).Obj()
		pg := testutils.MakeGangPodGroup("pg1", "", 3)
		pod1 := testutils.MakePod("pod1", "pg1", "1")
		pod2 := testutils.MakePod("pod2", "pg1", "1")
		pod3 := testutils.MakePod("pod3", "pg1", "1")

		snap := cache.NewTestSnapshotWithPodGroups(nil, []*v1.Node{node}, []*schedulingv1beta1.PodGroup{pg}, nil)
		for _, p := range []*v1.Pod{pod1, pod2, pod3} {
			if err := snap.AddPodGroupMember(p); err != nil {
				t.Fatalf("AddPodGroupMember(%s) failed: %v", p.Name, err)
			}
		}

		f := newTestPodGroupFramework(t, snap)
		podAlg, err := scheduler.NewSchedulingAlgorithm(snap, unimplementedCache{})
		if err != nil {
			t.Fatalf("NewSchedulingAlgorithm failed: %v", err)
		}
		pgAlg := scheduler.NewPodGroupAlgorithm(snap, podAlg)

		qpg := &framework.QueuedPodGroupInfo{
			PodGroupInfo: framework.NewPodGroupInfo(fwk.NewGenericPodGroup(pg)),
		}
		for i, p := range []*v1.Pod{pod1, pod2, pod3} {
			qpg.AddPod(mustQueuedPodInfo(t, p, i))
		}

		pgCycleState := framework.NewCycleState()
		upstreamResults := pgAlg.RunRootSchedulingAlgorithm(t.Context(), f, pgCycleState, qpg)
		upstreamRoot := upstreamResults[qpg.PodGroupInfo.GetKey()]
		if upstreamRoot.Status().Code() != fwk.Unschedulable {
			t.Fatalf("upstream root status = %v, want Unschedulable", upstreamRoot.Status())
		}
		if len(upstreamRoot.PodResults()) >= 3 {
			t.Fatalf("expected upstream algorithm to stop early before pod3, got %d pod results", len(upstreamRoot.PodResults()))
		}

		pgKey := qpg.PodGroupInfo.GetKey()
		completed := CompletePodGroupAlgorithmResult(qpg.PodInfosForGroup(pgKey), pgCycleState, upstreamRoot)
		if completed.Status().Code() != fwk.Unschedulable {
			t.Fatalf("completed status = %v, want Unschedulable", completed.Status())
		}
		if len(completed.PodResults()) != 3 {
			t.Fatalf("len(completed.PodResults()) = %d, want 3", len(completed.PodResults()))
		}
		wantFailedAncestors := []*fwk.EntityKey{&pgKey, nil, &pgKey}
		for i, pRes := range completed.PodResults() {
			if pRes.Status().Code() != fwk.Unschedulable {
				t.Errorf("completed podResults[%d] (%s) status = %v, want Unschedulable", i, pRes.GetPod().Name, pRes.Status())
			}
			if gotAncestor := entityKeyPtr(pRes.FailedAncestor()); !ptr.Equal(gotAncestor, wantFailedAncestors[i]) {
				t.Errorf("completed podResults[%d] (%s) FailedAncestor() = %v, want %v", i, pRes.GetPod().Name, gotAncestor, wantFailedAncestors[i])
			}
			if pRes.GetCycleState() == nil {
				t.Errorf("completed podResults[%d] (%s) has nil CycleState", i, pRes.GetPod().Name)
			}
		}
	})

	t.Run("CompleteCompositePodGroupAlgorithmResult propagates root failure to successful and skipped children", func(t *testing.T) {
		node := st.MakeNode().Name("node1").Capacity(map[v1.ResourceName]string{
			v1.ResourceCPU:    "1",
			v1.ResourceMemory: "4Gi",
			v1.ResourcePods:   "10",
		}).Obj()
		rootCPG := testutils.MakeGangCompositePodGroup("root-cpg", "", 3)
		pg1 := testutils.MakeGangPodGroup("pg1", "root-cpg", 1)
		pg2 := testutils.MakeGangPodGroup("pg2", "root-cpg", 1)
		pg3 := testutils.MakeGangPodGroup("pg3", "root-cpg", 1)
		pod1 := testutils.MakePod("pod1", "pg1", "1")
		pod2 := testutils.MakePod("pod2", "pg2", "1")
		pod3 := testutils.MakePod("pod3", "pg3", "1")

		snap := cache.NewTestSnapshotWithPodGroups(nil, []*v1.Node{node}, []*schedulingv1beta1.PodGroup{pg1, pg2, pg3}, []*schedulingv1beta1.CompositePodGroup{rootCPG})
		for _, p := range []*v1.Pod{pod1, pod2, pod3} {
			if err := snap.AddPodGroupMember(p); err != nil {
				t.Fatalf("AddPodGroupMember(%s) failed: %v", p.Name, err)
			}
		}

		f := newTestPodGroupFramework(t, snap)
		podAlg, err := scheduler.NewSchedulingAlgorithm(snap, unimplementedCache{})
		if err != nil {
			t.Fatalf("NewSchedulingAlgorithm failed: %v", err)
		}
		pgAlg := scheduler.NewPodGroupAlgorithm(snap, podAlg)

		pgInfo1 := framework.NewPodGroupInfo(fwk.NewGenericPodGroup(pg1))
		pgInfo2 := framework.NewPodGroupInfo(fwk.NewGenericPodGroup(pg2))
		pgInfo3 := framework.NewPodGroupInfo(fwk.NewGenericPodGroup(pg3))
		rootInfo := framework.NewPodGroupInfo(fwk.NewGenericCompositePodGroup(rootCPG), pgInfo1, pgInfo2, pgInfo3)
		qpg := &framework.QueuedPodGroupInfo{PodGroupInfo: rootInfo}
		qpg.AddPod(mustQueuedPodInfo(t, pod1, 0))
		qpg.AddPod(mustQueuedPodInfo(t, pod2, 1))
		qpg.AddPod(mustQueuedPodInfo(t, pod3, 2))

		pgCycleState := framework.NewCycleState()
		upstreamResults := pgAlg.RunRootSchedulingAlgorithm(t.Context(), f, pgCycleState, qpg)
		if _, evaluated := upstreamResults[pgInfo3.GetKey()]; evaluated {
			t.Fatalf("expected upstream algorithm to stop early before pg3")
		}
		completed := CompleteCompositePodGroupAlgorithmResult(qpg, pgCycleState, upstreamResults)

		rootKey := rootInfo.GetKey()
		const wantAncestorMsg = `ancestor composite pod group "root-cpg" is unschedulable`
		for _, tc := range []struct {
			name               string
			key                fwk.EntityKey
			wantAncestorMsg    bool
			wantFailedAncestor *fwk.EntityKey
		}{
			{name: "pg1", key: pgInfo1.GetKey(), wantAncestorMsg: true, wantFailedAncestor: &rootKey},
			{name: "pg2", key: pgInfo2.GetKey(), wantAncestorMsg: false, wantFailedAncestor: nil},
			{name: "pg3", key: pgInfo3.GetKey(), wantAncestorMsg: true, wantFailedAncestor: &rootKey},
		} {
			pgRes := completed[tc.key]
			if pgRes == nil {
				t.Fatalf("%s result is nil, want %v", tc.name, fwk.Unschedulable)
			}
			if pgRes.Status().Code() != fwk.Unschedulable {
				t.Fatalf("%s status code = %v, want %v (msg=%q)", tc.name, pgRes.Status().Code(), fwk.Unschedulable, pgRes.Status().Message())
			}
			if got := strings.Contains(pgRes.Status().Message(), wantAncestorMsg); got != tc.wantAncestorMsg {
				t.Errorf("%s status message = %q, contains %q = %v, want %v", tc.name, pgRes.Status().Message(), wantAncestorMsg, got, tc.wantAncestorMsg)
			}
			if gotAncestor := entityKeyPtr(pgRes.FailedAncestor()); !ptr.Equal(gotAncestor, tc.wantFailedAncestor) {
				t.Errorf("%s FailedAncestor() = %v, want %v", tc.name, gotAncestor, tc.wantFailedAncestor)
			}
			podResults := pgRes.PodResults()
			if len(podResults) != 1 {
				t.Fatalf("%s len(PodResults()) = %d, want 1", tc.name, len(podResults))
			}
			if podResults[0].Status().Code() != fwk.Unschedulable {
				t.Errorf("%s podResults[0] status code = %v, want %v (msg=%q)", tc.name, podResults[0].Status().Code(), fwk.Unschedulable, podResults[0].Status().Message())
			}
			if gotAncestor := entityKeyPtr(podResults[0].FailedAncestor()); !ptr.Equal(gotAncestor, tc.wantFailedAncestor) {
				t.Errorf("%s podResults[0] FailedAncestor() = %v, want %v", tc.name, gotAncestor, tc.wantFailedAncestor)
			}
			if podResults[0].GetCycleState() == nil {
				t.Errorf("%s podResults[0] has nil CycleState", tc.name)
			}
		}
	})
}
