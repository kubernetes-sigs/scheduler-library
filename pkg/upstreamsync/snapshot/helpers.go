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
	"maps"
	"reflect"

	"github.com/google/uuid"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/scheduler/framework"
	"sigs.k8s.io/scheduler-library/pkg/upstreamsync"
)

// addPodToNode adds a new pod to the specific node and returns the corresponding revert function
func addPodToNode(ctx context.Context, schedulerSnapshot *upstreamsync.MutatingSnapshot, pod *v1.Pod, nodeName string) (func(), error) {
	logger := klog.FromContext(ctx)
	clonedPod := pod.DeepCopy()
	clonedPod.Spec.NodeName = nodeName
	podInfo, err := framework.NewPodInfo(clonedPod)
	if err != nil {
		return nil, fmt.Errorf("failed to create pod info: %w", err)
	}
	err = trackUsedPVCRefCounts(schedulerSnapshot, nodeName, func() error {
		return schedulerSnapshot.AddPod(logger, podInfo)
	})
	if err != nil {
		return nil, fmt.Errorf("failed to add pod to snapshot: %w", err)
	}

	revertFn := func() {
		if _, err := removePodFromNode(ctx, schedulerSnapshot, podInfo.Pod); err != nil {
			logger.Error(err, "revert addPodToNode failed")
		}
	}

	return revertFn, nil
}

// removePodFromNode removes a pod from a specific node and returns the corresponding revert function.
func removePodFromNode(ctx context.Context, schedulerSnapshot *upstreamsync.MutatingSnapshot, pod *v1.Pod) (func(), error) {
	logger := klog.FromContext(ctx)
	podInfo, err := framework.NewPodInfo(pod.DeepCopy())
	if err != nil {
		return nil, fmt.Errorf("failed to create pod info: %w", err)
	}
	err = trackUsedPVCRefCounts(schedulerSnapshot, pod.Spec.NodeName, func() error {
		return schedulerSnapshot.RemovePod(logger, podInfo)
	})
	if err != nil {
		return nil, fmt.Errorf("failed to remove pod from snapshot: %w", err)
	}

	revertFn := func() {
		if _, err := addPodToNode(ctx, schedulerSnapshot, pod, pod.Spec.NodeName); err != nil {
			logger.Error(err, "revert removePodFromNode failed")
		}
	}

	return revertFn, nil
}

// trackUsedPVCRefCounts runs mutate, which adds a pod to the given node or removes one from it, and
// applies the change mutate made to the node's PVC reference counts to the snapshot-wide ones,
// which VolumeRestrictions reads through StorageInfos().IsPVCUsedByPods. Left alone, they would
// keep counting a pod that is no longer on the node, or miss one that is.
//
// The change is read off the node, before and after mutate, rather than off the pod: the node
// removes the pod it holds, which need not be the very object the caller passed.
//
// UPSTREAM-DIFF: Snapshot.AddPod and Snapshot.RemovePod maintain usedPVCRefCounts, but refuse to
// run outside a StartMutations session. Such a session cannot outlive the call the way the undo log
// does, and cannot be stacked with the one the pod group preemption opens, so the unexported field
// is updated here through reflection. kubernetes/kubernetes#140181 tracks exposing the operation;
// once it is, call it instead and delete this function.
func trackUsedPVCRefCounts(schedulerSnapshot *upstreamsync.MutatingSnapshot, nodeName string, mutate func() error) error {
	nodeInfo, err := schedulerSnapshot.Get(nodeName)
	if err != nil {
		return err
	}
	before := maps.Clone(nodeInfo.GetPVCRefCounts())

	if err := mutate(); err != nil {
		return err
	}

	rv := reflect.ValueOf(schedulerSnapshot.Snapshot).Elem()
	usedPVCRefCounts := writableField(rv, "usedPVCRefCounts").Interface().(map[string]int)
	after := nodeInfo.GetPVCRefCounts()

	// Update claims that existed before the mutation.
	for key, beforeCount := range before {
		usedPVCRefCounts[key] += after[key] - beforeCount
		if usedPVCRefCounts[key] <= 0 {
			delete(usedPVCRefCounts, key)
		}
	}

	// Handle claims newly added to this node.
	for key, afterCount := range after {
		if _, existedBefore := before[key]; existedBefore {
			continue
		}
		usedPVCRefCounts[key] += afterCount
	}
	return nil
}

// createPodFromTemplate creates a new v1.Pod based on the provided pod template spec and index.
// The pod's name is constructed as "<template-name>-<index>", and it is assigned a random UUID.
func createPodFromTemplate(template *v1.PodTemplateSpec, index int) *v1.Pod {
	podNamePrefix := template.Name
	if podNamePrefix == "" {
		podNamePrefix = "templated-pod"
	}
	ns := template.Namespace
	if ns == "" {
		ns = "default"
	}
	uid := types.UID(uuid.New().String())

	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-%d-%s", podNamePrefix, index, uid),
			Namespace: ns,
			UID:       uid,
			Labels:    template.Labels,
		},
		Spec: template.Spec,
	}
}

// scheduleOnePod simulates a single scheduling cycle for a pod against the assumed placement.
// On success it returns the revert function undoing the changes the cycle made to the snapshot;
// on a scheduling failure the returned function is nil and the reason is carried by the result's
// Status. The pod is left untouched: it is up to the caller to reflect suggestedHost on it.
func scheduleOnePod(ctx context.Context, profiles *upstreamsync.ProfileMap, sched *upstreamsync.Scheduler, pod *v1.Pod) (*upstreamsync.AlgorithmResult, func(), error) {
	schedFramework, err := profiles.FrameworkForPod(pod)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get framework for pod %s: %w", klog.KObj(pod), err)
	}

	cycleState := framework.NewCycleState()
	cycleState.SetPodGroupSchedulingCycle(framework.NewCycleState())
	podInfo, err := framework.NewPodInfo(pod)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create pod info for pod %s: %w", klog.KObj(pod), err)
	}

	pendingPod := &upstreamsync.PendingPod{
		PodInfo:    podInfo,
		CycleState: cycleState,
	}
	algRes, revertFn := sched.SchedulePod(ctx, schedFramework, pendingPod)

	if !algRes.GetStatus().IsSuccess() {
		return &algRes, nil, nil
	}

	return &algRes, revertFn, nil
}
