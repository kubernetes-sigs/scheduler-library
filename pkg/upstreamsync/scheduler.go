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
	"fmt"
	"maps"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"

	v1 "k8s.io/api/core/v1"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	restclient "k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"
	fwk "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/features"
	"k8s.io/kubernetes/pkg/scheduler"
	schedulerapi "k8s.io/kubernetes/pkg/scheduler/apis/config"
	"k8s.io/kubernetes/pkg/scheduler/backend/cache"
	"k8s.io/kubernetes/pkg/scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework/parallelize"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/dynamicresources"
	frameworkruntime "k8s.io/kubernetes/pkg/scheduler/framework/runtime"
	"k8s.io/kubernetes/pkg/scheduler/metrics"
	utiltrace "k8s.io/utils/trace"
	"sigs.k8s.io/scheduler-library/pkg/upstreamsync/preemption"
)

/*

This is a proposal for extracting common logic from Scheduler for scheduling pods.

This component would be used in PG scheduling cycle, pod-by-pod scheduling cycle and the simulations.

In PG scheduling cycle, the caller would additionally run the placement feasible extensions etc.
In pod-by-pod scheduling cycle, the caller would additionally run post filter extensions.

Extracted from kubernetes/kubernetes/pkg/scheduler/schedule_one.go and schedule_one_podgroup.go

The upstream doc comments are kept verbatim so that each copy can be diffed against its origin.
Every intentional deviation is marked with the "UPSTREAM-DIFF:" prefix, either on the declaration
or on the exact line that differs. See pkg/upstreamsync/doc.go and CONTRIBUTING.md.

*/

const (
	// minFeasibleNodesToFind is the minimum number of nodes that would be scored
	// in each scheduling cycle. This is a semi-arbitrary value to ensure that a
	// certain minimum of nodes are checked for feasibility. This in turn helps
	// ensure a minimum level of spreading.
	//
	// UPSTREAM-DIFF: none, copied verbatim.
	minFeasibleNodesToFind = 100
	// minFeasibleNodesPercentageToFind is the minimum percentage of nodes that
	// would be scored in each scheduling cycle. This is a semi-arbitrary value
	// to ensure that a certain minimum of nodes are checked for feasibility.
	// This in turn helps ensure a minimum level of spreading.
	//
	// UPSTREAM-DIFF: none, copied verbatim.
	minFeasibleNodesPercentageToFind = 5
)

// ScheduleResult represents the result of scheduling a pod.
type ScheduleResult = scheduler.ScheduleResult

// Scheduler holds the state a single scheduling attempt needs.
//
// UPSTREAM-DIFF: replaces scheduler.Scheduler and the scheduler.SchedulingAlgorithm it holds,
// keeping only the fields the scheduling algorithm reads. The library has no scheduler cache (the
// snapshot is mutated directly), no scheduling queue and no scheduler-level extenders (they are
// taken from the framework), so those fields are absent. nextStartNodeIndex is supplied by the
// caller instead of being owned and advanced by a long-running scheduler, because each simulation
// drives its own sequence of scheduling cycles; for the same reason the cycle number comes from
// the caller's cycle provider. batchingDisabled, podSignatures and batchCycleInvalidator are
// library-only: the framework has no switch to turn batching off for preemption, the library has
// no scheduling queue to sign pods, and upstream keeps cached rankings when it forgets pods (see
// WithBatchCycleInvalidator).
type Scheduler struct {
	nodeInfoSnapshot         *cache.Snapshot
	nextStartNodeIndex       int
	percentageOfNodesToScore int32
	firstFit                 bool
	cache                    cache.Cache

	// cycleProvider reports the current scheduling cycle counter. It is used by opportunistic
	// batching to key and reuse scoring state and node hints strictly across consecutive cycles.
	cycleProvider func() int64
	// batchCycleInvalidator is called whenever a pod is forgotten from the snapshot. It ends the
	// current batch cycle, so that opportunistic batching drops the rankings it cached before.
	batchCycleInvalidator func()
	batchingDisabled      bool
	podSignatures         map[podSignatureKey]fwk.PodSignature
}

// podSignatureKey identifies a pod signed by a profile.
type podSignatureKey struct {
	profile string
	pod     *v1.Pod
}

type schedulerOptions struct {
	profiles                   []schedulerapi.KubeSchedulerProfile
	extenders                  []schedulerapi.Extender
	frameworkOutOfTreeRegistry frameworkruntime.Registry
	kubeConfig                 *restclient.Config
	parallelism                int32
	applyDefaultProfile        bool
}

// Option configures scheduler framework components and profiles.
type Option func(*schedulerOptions)

// WithProfiles sets profiles for the scheduler framework.
func WithProfiles(p ...schedulerapi.KubeSchedulerProfile) Option {
	return func(o *schedulerOptions) {
		o.profiles = p
		o.applyDefaultProfile = false
	}
}

// WithExtenders sets extenders for the scheduler.
func WithExtenders(e ...schedulerapi.Extender) Option {
	return func(o *schedulerOptions) {
		o.extenders = e
	}
}

// WithParallelism sets the parallelism for scheduler plugins.
func WithParallelism(threads int32) Option {
	return func(o *schedulerOptions) {
		o.parallelism = threads
	}
}

// WithFrameworkOutOfTreeRegistry registers out-of-tree plugins with the in-tree registry.
//
// UPSTREAM-DIFF: clones registry with maps.Clone so that mutating the caller's map after
// passing it to this option cannot alter the stored registry across subsequent NewFrameworkMap calls.
// Tracked upstream in https://github.com/kubernetes/kubernetes/pull/142968.
func WithFrameworkOutOfTreeRegistry(registry frameworkruntime.Registry) Option {
	cloned := maps.Clone(registry)
	return func(o *schedulerOptions) {
		o.frameworkOutOfTreeRegistry = cloned
	}
}

// WithKubeConfig sets the client config exposed to plugins via fwk.Handle.KubeConfig().
func WithKubeConfig(cfg *restclient.Config) Option {
	return func(o *schedulerOptions) {
		o.kubeConfig = cfg
	}
}

type frameworkMapOptions struct {
	sharedDRAManager         fwk.SharedDRAManager
	preemptionManagerFactory preemption.PreemptionManagerFactory
}

// FrameworkMapOption configures a single ProfileMap built by NewFrameworkMap. Unlike Option,
// which configures the FrameworkComponents shared by every map, it applies to that map only.
//
// UPSTREAM-DIFF: library-only. Upstream builds a single profile map per scheduler, so its options
// all live on scheduler.New. The library builds one ProfileMap per snapshot from shared
// FrameworkComponents, and the DRA manager is per ProfileMap, so it is configured here.
type FrameworkMapOption func(*frameworkMapOptions)

// WithSharedDRAManager makes the plugins of the map read DRA objects through the given manager
// rather than through the one built from FrameworkComponents. A nil manager keeps the default.
//
// UPSTREAM-DIFF: library-only. Upstream has one cluster to schedule against and builds the
// manager from its own informers. The interface is documented as the place to plug a simulated
// state in, so a caller holding claims the cluster has never seen can have them judged by the
// same plugin kube-scheduler runs.
func WithSharedDRAManager(m fwk.SharedDRAManager) FrameworkMapOption {
	return func(o *frameworkMapOptions) {
		o.sharedDRAManager = m
	}
}

// WithPreemptionManager sets the factory that creates the PreemptionManager of each profile in the
// map. Without it the profiles have no PreemptionManager.
//
// UPSTREAM-DIFF: upstream WithPreemptionManager uses a frameworkruntime.PreemptionManagerFactory.
// Migration Plan (1.38): Delete this function and use frameworkruntime.WithPreemptionManager.
func WithPreemptionManager(f preemption.PreemptionManagerFactory) FrameworkMapOption {
	return func(o *frameworkMapOptions) {
		o.preemptionManagerFactory = f
	}
}

// AlgorithmOption configures a Scheduler built by NewScheduler.
//
// UPSTREAM-DIFF: configures Scheduler instead of SchedulingAlgorithm.
type AlgorithmOption func(*Scheduler)

// WithAlgorithmPercentageOfNodesToScore sets how many nodes the algorithm should evaluate
// while filtering, as a percentage of all nodes: once the number of evaluated nodes reaches the set value and
// at least N feasible nodes are found (where N is calculated by numFeasibleNodesToFind),
// the search stops, and those are the nodes that go on to scoring.
// If percentageOfNodesToScore is set on scheduler profile level, the value in profile will be used
// instead of the global percentageOfNodesToScore value.
// If percentageOfNodesToScore is set to 0, scheduler will use an adaptive algorithm to calculate a percentage
// value to use; the larger the cluster, the lower the result value.
// If the limit of nodes to score is reached but the number of feasible nodes found is lower than the value
// from numFeasibleNodesToFind, the filtering of subsequent nodes will continue.
//
// UPSTREAM-DIFF: configures Scheduler instead of SchedulingAlgorithm.
func WithAlgorithmPercentageOfNodesToScore(percentage int32) AlgorithmOption {
	return func(sched *Scheduler) {
		sched.percentageOfNodesToScore = percentage
	}
}

// WithFirstFit makes every scheduling attempt skip scoring and, when no extender filters are
// configured, stop at the first feasible node Filter finds (ignoring percentageOfNodesToScore).
// When extender filters are configured, Filter still collects candidate nodes according to
// percentageOfNodesToScore before filtering through extenders. FindAllNodesThatFitPod still
// evaluates every node.
//
// UPSTREAM-DIFF: configures Scheduler instead of SchedulingAlgorithm.
func WithFirstFit() AlgorithmOption {
	return func(sched *Scheduler) {
		sched.firstFit = true
	}
}

// WithCurrentCycleProvider supplies the function reporting the scheduling cycle the
// algorithm is running in. Only opportunistic batching consumes it: the batch keys
// its cached scoring state by cycle number and reuses that state only across
// consecutive cycles. Without this option the algorithm does not batch at all,
// rather than batching against a synthetic counter that would make unrelated pods
// look consecutive.
//
// UPSTREAM-DIFF: configures Scheduler instead of SchedulingAlgorithm.
func WithCurrentCycleProvider(cycleProvider func() int64) AlgorithmOption {
	return func(sched *Scheduler) {
		sched.cycleProvider = cycleProvider
	}
}

// WithBatchCycleInvalidator supplies the function that ends the current batch cycle, which the
// algorithm calls to invalidate the batch whenever it forgets a pod it assumed in the snapshot,
// as the pod group algorithm does for every placement it tries and for every group that fails.
// Opportunistic batching re-checks only the node it chose last, so a ranking it cached before
// then may lack the nodes those pods freed, or rank them on stale scores. The function must
// move the cycle provider past the cycles that ranking can be reused in.
//
// UPSTREAM-DIFF: library-only. Upstream keeps the cached ranking when it forgets pods from the
// snapshot, so a pod group tried after another one was undone can reuse a ranking that lacks the
// nodes the undone pods freed.
func WithBatchCycleInvalidator(invalidator func()) AlgorithmOption {
	return func(sched *Scheduler) {
		sched.batchCycleInvalidator = invalidator
	}
}

// NewScheduler creates a Scheduler operating on the given snapshot.
//
// UPSTREAM-DIFF: replaces both scheduler.New and scheduler.NewSchedulingAlgorithm (which New calls
// to build the algorithm the Scheduler holds), taking nextStartNodeIndex directly and constructing
// only the in-memory scheduling state without informers, event handlers, or a scheduling queue.
// Like scheduler.NewSchedulingAlgorithm, it takes AlgorithmOptions and defaults the percentage of
// nodes to score to DefaultPercentageOfNodesToScore.
func NewScheduler(nodeInfoSnapshot *cache.Snapshot,
	nextStartNodeIndex int,
	cache cache.Cache,
	opts ...AlgorithmOption) *Scheduler {
	sched := &Scheduler{
		nodeInfoSnapshot:         nodeInfoSnapshot,
		nextStartNodeIndex:       nextStartNodeIndex,
		percentageOfNodesToScore: schedulerapi.DefaultPercentageOfNodesToScore,
		cache:                    cache,
	}
	for _, opt := range opts {
		opt(sched)
	}
	return sched
}

// SetBatchingDisabled disables or re-enables opportunistic batching on the framework.
//
// UPSTREAM-DIFF: batching is disabled on the Scheduler rather than on framework.Framework, and
// the cached batch state is kept rather than cleared, so callers must move to a new cycle before batching again.
// Migration Plan (1.38): delete it, as upstream's RunPodGroupPostFilterPlugins turns batching off,
// and have opportunisticBatchingEnabled check schedFramework.IsBatchingDisabled().
func (sched *Scheduler) SetBatchingDisabled(disabled bool) {
	sched.batchingDisabled = disabled
}

// opportunisticBatchingEnabled reports whether opportunistic batching can run. It needs the
// feature gate, a cycle provider (batch state is keyed by scheduling cycle, so without a real
// counter the batch cannot tell consecutive cycles apart), and batching not to be disabled on
// the framework.
//
// UPSTREAM-DIFF: batching is disabled on the Scheduler rather than on the framework.
func (sched *Scheduler) opportunisticBatchingEnabled() bool {
	return sched.cycleProvider != nil && utilfeature.DefaultFeatureGate.Enabled(features.OpportunisticBatching) && !sched.batchingDisabled
}

// SignPod computes the scheduling signature for the given pod when OpportunisticBatching is enabled.
// The signature is used to cache and reuse scheduling results for identical pods.
//
// UPSTREAM-DIFF: a Scheduler method rather than a PriorityQueue one, as the library has no queue:
// it signs with the given framework instead of looking the profile up by pod.Spec.SchedulerName,
// returns nil whenever opportunisticBatchingEnabled is false, and keeps each signature for the
// Scheduler's lifetime, because ScheduleWorkload builds a new PendingPod for the same pod in every
// pass and placement, while upstream keeps it in the pod's QueuedPodInfo.
func (sched *Scheduler) SignPod(ctx context.Context, schedFwk framework.Framework, pod *v1.Pod) fwk.PodSignature {
	if !sched.opportunisticBatchingEnabled() {
		return nil
	}
	key := podSignatureKey{profile: schedFwk.ProfileName(), pod: pod}
	if signature, ok := sched.podSignatures[key]; ok {
		return signature
	}
	signature := schedFwk.SignPod(ctx, pod)
	if sched.podSignatures == nil {
		sched.podSignatures = make(map[podSignatureKey]fwk.PodSignature)
	}
	sched.podSignatures[key] = signature
	return signature
}

// PendingPod is the pod being scheduled together with the state of its scheduling cycle.
//
// UPSTREAM-DIFF: replaces framework.QueuedPodInfo, which additionally carries queueing metadata
// (attempt counters, timestamps, unschedulable plugins) that only a scheduling queue produces.
// The CycleState is carried here instead of being passed as a separate argument, as upstream does.
type PendingPod struct {
	*framework.PodInfo
	PodSignature fwk.PodSignature
	CycleState   fwk.CycleState
}

// AlgorithmResult is the outcome of a single pod scheduling attempt.
//
// UPSTREAM-DIFF: replaces the unexported algorithmResult from schedule_one_podgroup.go. The
// scheduling duration, the pod scheduling context and the permit status are dropped: the library
// records no scheduling metrics and runs no Permit plugins (see SchedulePod).
type AlgorithmResult struct {
	scheduleResult ScheduleResult
	pod            *v1.Pod
	podInfo        *framework.PodInfo
	status         *fwk.Status
	cycleState     fwk.CycleState
}

// GetPod returns the pod associated with the algorithm result.
//
// UPSTREAM-DIFF: none, copied verbatim.
func (ar *AlgorithmResult) GetPod() *v1.Pod {
	return ar.pod
}

// GetPodInfo returns the PodInfo associated with the algorithm result.
//
// UPSTREAM-DIFF: none, copied verbatim.
func (ar *AlgorithmResult) GetPodInfo() fwk.PodInfo {
	return ar.podInfo
}

// GetNodeName returns the suggested host name from the algorithm result.
//
// UPSTREAM-DIFF: none, copied verbatim.
func (ar *AlgorithmResult) GetNodeName() string {
	return ar.scheduleResult.SuggestedHost
}

// GetCycleState returns the scheduling cycle state from the algorithm result.
//
// UPSTREAM-DIFF: none, copied verbatim.
func (ar *AlgorithmResult) GetCycleState() fwk.CycleState {
	return ar.cycleState
}

// GetStatus returns the scheduling status from the algorithm result.
//
// UPSTREAM-DIFF: Added getter since AlgorithmResult fields are unexported and status gets inspected beyond package boundaries.
func (ar *AlgorithmResult) GetStatus() *fwk.Status {
	return ar.status
}

// SchedulePod runs a scheduling algorithm for individual pod.
// It returns the algorithm result with the revert function.
//
// UPSTREAM-DIFF: extracted from Scheduler.podGroupPodSchedulingAlgorithm to be usable both for workload and pod-by-pod scheduling. Differences:
//   - no pod group: the caller supplies the CycleState in the PendingPod instead of it being
//     derived from the pod group cycle state, and there is no podSchedulingContext.
//   - schedulePod is called directly rather than through schedulingAlgorithm, so no PostFilter
//     plugins run and no nomination happens. Preemption is not an implicit part of a scheduling
//     attempt in the library; it is requested explicitly via ClusterSnapshot.PreemptPods.
//     The upstream errors are mapped to a Status here, which schedulingAlgorithm does upstream.
//   - Permit plugins are not run, since nothing waits on them in an in-memory simulation.
//   - no scheduling duration or nominatingInfo in the result, as the library records no
//     scheduling metrics and has no scheduling queue to nominate to.
func (sched *Scheduler) SchedulePod(ctx context.Context, schedFwk framework.Framework, podInfo *PendingPod) (AlgorithmResult, func()) {
	pod := podInfo.Pod
	state := podInfo.CycleState

	scheduleResult, err := sched.schedulePod(ctx, schedFwk, podInfo)
	if err != nil {
		var status *fwk.Status
		if errors.Is(err, scheduler.ErrNoNodesAvailable) {
			status = fwk.NewStatus(fwk.UnschedulableAndUnresolvable).WithError(err)
		} else if _, ok := errors.AsType[*framework.FitError](err); !ok {
			status = fwk.AsStatus(err)
		} else {
			status = fwk.NewStatus(fwk.Unschedulable).WithError(err)
		}

		return AlgorithmResult{
			pod:            pod,
			podInfo:        podInfo.PodInfo,
			scheduleResult: scheduleResult,
			status:         status,
			cycleState:     state,
		}, nil
	}
	assumedPodInfo, assumeStatus := sched.assumeAndReserve(ctx, state, schedFwk, podInfo.PodInfo, scheduleResult)
	if !assumeStatus.IsSuccess() {
		return AlgorithmResult{
			pod:            pod,
			podInfo:        podInfo.PodInfo,
			scheduleResult: ScheduleResult{},
			status:         assumeStatus,
			cycleState:     state,
		}, nil
	}

	revertFn := func() {
		err := sched.unreserveAndForget(ctx, state, schedFwk, assumedPodInfo, scheduleResult.SuggestedHost)
		if err != nil {
			utilruntime.HandleErrorWithContext(ctx, err, "ForgetPod failed")
		}
	}

	return AlgorithmResult{
		pod:            pod,
		podInfo:        podInfo.PodInfo,
		scheduleResult: scheduleResult,
		status:         nil,
		cycleState:     state,
	}, revertFn
}

// AssumeAndReserveInCache assumes and reserves the pod in scheduler's cache.
//
// UPSTREAM-DIFF: identical to Scheduler.assumeAndReserve for non-pod-group pods, except that it takes and returns
// *framework.PodInfo instead of *framework.QueuedPodInfo (see PendingPod) and takes nodeName string instead of ScheduleResult.
// NOTE: This assumes that pod.Spec.NodeName is set.
func (sched *Scheduler) AssumeAndReserveInCache(ctx context.Context, state fwk.CycleState,
	schedFramework framework.Framework, podInfo *framework.PodInfo,
	nodeName string) (*framework.PodInfo, *fwk.Status) {

	logger := klog.FromContext(ctx)
	if sched.cache == nil {
		return nil, fwk.AsStatus(errors.New("Scheduler was built without a cache: " +
			"pass one to NewScheduler, or assume into the snapshot instead"))
	}

	assumedPodInfo := podInfo.DeepCopy()
	assumedPodInfo.Pod.Spec.NodeName = nodeName
	assumedPod := assumedPodInfo.Pod
	if utilfeature.DefaultFeatureGate.Enabled(features.DRANodeAllocatableResources) {
		assumedPodInfo.Pod.Status.NodeAllocatableResourceClaimStatuses = dynamicresources.ExtractPodNodeAllocatableResourceClaimStatus(logger, state, nodeName)
	}

	if err := sched.cache.AssumePod(logger, assumedPod); err != nil {
		return nil, fwk.AsStatus(err)
	}

	// Run the Reserve method of reserve plugins.
	if sts := schedFramework.RunReservePluginsReserve(ctx, state, assumedPod, nodeName); !sts.IsSuccess() {
		// trigger un-reserve to clean up state associated with the reserved Pod
		err := sched.UnreserveAndForgetFromCache(ctx, state, schedFramework, assumedPodInfo, nodeName)
		if err != nil {
			utilruntime.HandleErrorWithContext(ctx, err, "ForgetPod failed")
		}

		if sts.IsRejected() {
			fitErr := &framework.FitError{
				NumAllNodes: 1,
				Pod:         podInfo.Pod,
				Diagnosis: framework.Diagnosis{
					NodeToStatus: framework.NewDefaultNodeToStatus(),
				},
			}
			fitErr.Diagnosis.NodeToStatus.Set(nodeName, sts)
			fitErr.Diagnosis.AddPluginStatus(sts)
			return assumedPodInfo, fwk.NewStatus(sts.Code()).WithError(fitErr)
		}
		return assumedPodInfo, sts
	}

	return assumedPodInfo, nil
}

// UnreserveAndForgetFromCache unreserves and forgets the pod from scheduler's cache.
//
// UPSTREAM-DIFF: upstream branches on state.IsPodGroupSchedulingCycle() and forgets the pod either
// from the snapshot or from the scheduler cache. This function always forgets from the cache.
// Restoring the pod's nomination is dropped as well, since there is no scheduling queue holding nominated pods.
func (sched *Scheduler) UnreserveAndForgetFromCache(ctx context.Context, state fwk.CycleState,
	schedFramework framework.Framework, assumedPodInfo *framework.PodInfo, nodeName string) error {
	logger := klog.FromContext(ctx)
	schedFramework.RunReservePluginsUnreserve(ctx, state, assumedPodInfo.Pod, nodeName)

	if err := sched.cache.ForgetPod(logger, assumedPodInfo.Pod); err != nil {
		return fmt.Errorf("failed to forget pod: %w", err)
	}

	return nil
}

// assumeAndReserve assumes and reserves the pod in scheduler's memory.
//
// UPSTREAM-DIFF: identical to Scheduler.assumeAndReserve, except that it takes and returns
// *framework.PodInfo instead of *framework.QueuedPodInfo (see PendingPod).
func (sched *Scheduler) assumeAndReserve(
	ctx context.Context,
	state fwk.CycleState,
	schedFramework framework.Framework,
	podInfo *framework.PodInfo,
	scheduleResult ScheduleResult,
) (*framework.PodInfo, *fwk.Status) {
	logger := klog.FromContext(ctx)
	// Tell the cache to assume that a pod now is running on a given node, even though it hasn't been bound yet.
	// This allows us to keep scheduling without waiting on binding to occur.
	assumedPodInfo := podInfo.DeepCopy()
	assumedPod := assumedPodInfo.Pod
	// assume modifies `assumedPod` by setting NodeName=scheduleResult.SuggestedHost
	err := sched.assume(logger, state, assumedPodInfo, scheduleResult.SuggestedHost)
	if err != nil {
		// This is most probably result of a BUG in retrying logic.
		// We report an error here so that pod scheduling can be retried.
		// This relies on the fact that Error will check if the pod has been bound
		// to a node and if so will not add it back to the unscheduled pods queue
		// (otherwise this would cause an infinite loop).
		return assumedPodInfo, fwk.AsStatus(err)
	}

	// Run the Reserve method of reserve plugins.
	if sts := schedFramework.RunReservePluginsReserve(ctx, state, assumedPod, scheduleResult.SuggestedHost); !sts.IsSuccess() {
		// trigger un-reserve to clean up state associated with the reserved Pod
		err := sched.unreserveAndForget(ctx, state, schedFramework, assumedPodInfo, scheduleResult.SuggestedHost)
		if err != nil {
			utilruntime.HandleErrorWithContext(ctx, err, "ForgetPod failed")
		}

		if sts.IsRejected() {
			fitErr := &framework.FitError{
				NumAllNodes: 1,
				Pod:         podInfo.Pod,
				Diagnosis: framework.Diagnosis{
					NodeToStatus: framework.NewDefaultNodeToStatus(),
				},
			}
			fitErr.Diagnosis.NodeToStatus.Set(scheduleResult.SuggestedHost, sts)
			fitErr.Diagnosis.AddPluginStatus(sts)
			return assumedPodInfo, fwk.NewStatus(sts.Code()).WithError(fitErr)
		}
		return assumedPodInfo, sts
	}
	return assumedPodInfo, nil
}

// unreserveAndForget unreserves and forgets the pod from scheduler's memory.
// This function shouldn't be called during binding cycle with a state, where IsPodGroupSchedulingCycle is set to true,
// but this shouldn't happen, because such pods with such state cannot reach binding.
//
// UPSTREAM-DIFF: upstream branches on state.IsPodGroupSchedulingCycle() and forgets the pod either
// from the snapshot or from the scheduler cache. The function always forgets from the snapshot,
// because it has no scheduler cache to bind through. Restoring the pod's nomination is dropped
// as well, since there is no scheduling queue holding nominated pods.
// It also invalidates the current batch cycle, so that opportunistic batching drops the rankings it cached before.
func (sched *Scheduler) unreserveAndForget(
	ctx context.Context,
	state fwk.CycleState,
	schedFramework framework.Framework,
	assumedPodInfo *framework.PodInfo,
	nodeName string,
) error {
	logger := klog.FromContext(ctx)

	schedFramework.RunReservePluginsUnreserve(ctx, state, assumedPodInfo.Pod, nodeName)
	if sched.batchCycleInvalidator != nil {
		sched.batchCycleInvalidator()
	}
	return sched.nodeInfoSnapshot.ForgetPod(logger, assumedPodInfo.Pod)
}

// assume signals to the cache that a pod is already in the cache, so that binding can be asynchronous.
// When called during pod group scheduling cycle, pod is assumed in the snapshot instead.
//
// UPSTREAM-DIFF: the library always takes the pod group branch and assumes into the snapshot,
// since nothing here ever binds a pod through the scheduler cache. Removing the pod from the
// nominator is dropped, as there is no scheduling queue.
func (sched *Scheduler) assume(logger klog.Logger, state fwk.CycleState, assumedPodInfo *framework.PodInfo, host string) error {
	// Optimistically assume that the binding will succeed and send it to apiserver
	// in the background.
	// If the binding fails, scheduler will release resources allocated to assumed pod
	// immediately.
	assumedPodInfo.Pod.Spec.NodeName = host
	if utilfeature.DefaultFeatureGate.Enabled(features.DRANodeAllocatableResources) {
		// If DRANodeAllocatableResources is enabled, copy the calculated node allocatable resource claim status
		// from the cycle state to the assumed pod's status. This ensures that the scheduler's
		// cached version of the pod reflects the node allocatable resources allocated by the DRA plugin
		// for this scheduling cycle, making this information available for NodeInfo cache update.
		// Any potential NodeAllocatableResourceClaimStatuses from a previously failed scheduling attempt is overwritten.
		// This field is not explicitly cleared as the Pod object is reconstructed in handleSchedulingFailure()
		// before re-queueing.
		assumedPodInfo.Pod.Status.NodeAllocatableResourceClaimStatuses = dynamicresources.ExtractPodNodeAllocatableResourceClaimStatus(logger, state, host)
	}

	err := sched.nodeInfoSnapshot.AssumePod(assumedPodInfo)
	if err != nil {
		logger.Error(err, "Scheduler snapshot AssumePod failed")
		return err
	}
	return nil
}

// schedulePod tries to schedule the given pod to one of the nodes in the node list.
// If it succeeds, it will return the name of the node.
// If it fails, it will return a FitError with reasons.
//
// UPSTREAM-DIFF: the CycleState comes from podInfo instead of a separate argument, and the extenders
// come from the framework instead of sched.Extenders.
func (sched *Scheduler) schedulePod(ctx context.Context, fwk framework.Framework, podInfo *PendingPod) (result ScheduleResult, err error) {
	pod := podInfo.Pod
	trace := utiltrace.New("Scheduling", utiltrace.Field{Key: "namespace", Value: pod.Namespace}, utiltrace.Field{Key: "name", Value: pod.Name})
	defer trace.LogIfLong(100 * time.Millisecond)

	if sched.nodeInfoSnapshot.NumNodesInPlacement() == 0 {
		return result, scheduler.ErrNoNodesAvailable
	}

	feasibleNodes, diagnosis, nodeHint, err := sched.findNodesThatFitPod(ctx, fwk, podInfo)
	if err != nil {
		return result, err
	}
	trace.Step("Computing predicates done")

	if len(feasibleNodes) == 0 {
		return result, &framework.FitError{
			Pod:         pod,
			NumAllNodes: sched.nodeInfoSnapshot.NumNodesInPlacement(),
			Diagnosis:   *diagnosis,
		}
	}

	// When only one node after predicate, or when firstFit is enabled, skip scoring.
	// UPSTREAM-DIFF: takes the first feasible node instead of the one with the lowest Rank. The
	// library runs no RankNodes (see findNodesThatPassFilters), so all ranks would be equal and
	// upstream would pick the first node as well.
	if len(feasibleNodes) == 1 || sched.firstFit {
		node := feasibleNodes[0].Node().Name
		if sched.opportunisticBatchingEnabled() {
			fwk.StoreScheduleResults(ctx, podInfo.PodSignature, nodeHint, node, nil, sched.cycleProvider())
		}
		return ScheduleResult{
			SuggestedHost:  node,
			EvaluatedNodes: len(feasibleNodes) + diagnosis.NodeToStatus.Len(),
			FeasibleNodes:  len(feasibleNodes),
		}, nil
	}

	priorityList, err := prioritizeNodes(ctx, fwk.Extenders(), fwk, podInfo.CycleState, pod, feasibleNodes)
	if err != nil {
		return result, err
	}

	sortedPrioritizedNodes := framework.NewSortedScoredNodes(priorityList)
	node := sortedPrioritizedNodes.Pop().Name
	trace.Step("Prioritizing done")

	if sched.opportunisticBatchingEnabled() {
		fwk.StoreScheduleResults(ctx, podInfo.PodSignature, nodeHint, node, sortedPrioritizedNodes, sched.cycleProvider())
	}

	return ScheduleResult{
		SuggestedHost:  node,
		EvaluatedNodes: len(feasibleNodes) + diagnosis.NodeToStatus.Len(),
		FeasibleNodes:  len(feasibleNodes),
	}, err
}

// FindAllNodesThatFitPod evaluates all placement nodes without early-exit shortcuts
// so callers inspecting cluster capacity or running custom batching receive exhaustive results.
//
// UPSTREAM-DIFF: the CycleState comes from podInfo instead of a separate argument, and
// findNodesThatPassFilters already returns []fwk.NodeInfo, so the feasible nodes need no conversion
// from []framework.NodeWithRank.
func (sched *Scheduler) FindAllNodesThatFitPod(ctx context.Context, schedFramework framework.Framework, podInfo *PendingPod) ([]fwk.NodeInfo, *framework.Diagnosis, error) {
	state := podInfo.CycleState
	pod := podInfo.Pod
	preFilterOutcome, status := sched.prefilterNodes(ctx, schedFramework, state, pod)
	diagnosis := preFilterOutcome.diagnosis
	if !status.IsSuccess() {
		if status.IsRejected() {
			return nil, diagnosis, nil
		}
		return nil, diagnosis, status.AsError()
	}

	nodes := sched.getCandidateNodes(preFilterOutcome)
	if len(nodes) == 0 {
		return nil, diagnosis, nil
	}

	feasibleNodes, err := sched.findNodesThatPassFilters(ctx, schedFramework, state, pod, diagnosis, nodes, int32(len(nodes)))
	if err != nil {
		return nil, diagnosis, err
	}
	feasibleNodes, err = sched.filterWithExtenders(ctx, schedFramework, pod, feasibleNodes, diagnosis)
	if err != nil {
		return nil, diagnosis, err
	}
	return feasibleNodes, diagnosis, nil
}

// preFilterOutcome captures the state and intermediate results produced while running
// PreFilter plugins for a pod. It aggregates node candidates and plugin diagnoses so
// downstream candidate selection and filtering can proceed without re-evaluating cluster
// snapshots or dropping diagnostic context needed for preemption.
//
// UPSTREAM-DIFF: none, copied verbatim.
type preFilterOutcome struct {
	// result is the optional node subset returned by PreFilter plugins. When non-nil
	// and containing a specific node set, getCandidateNodes restricts filter evaluations
	// to only these nodes instead of scanning the full cluster snapshot.
	result *fwk.PreFilterResult

	// allNodes holds the complete list of nodes in the placement snapshot prior to
	// plugin narrowing. The algorithm retains this full set so it can accurately
	// advance nextStartNodeIndex across cycles to prevent node starvation.
	allNodes []fwk.NodeInfo

	// diagnosis accumulates rejection reasons, messages, and plugin failure statuses
	// encountered during PreFilter. It is propagated to the caller and preemption
	// logic if no candidate nodes fit the pod.
	diagnosis *framework.Diagnosis
}

// prefilterNodes runs PreFilter plugins against the current cluster placement snapshot and captures
// the outcome for downstream filtering.
//
// It retains the complete snapshot node list so nextStartNodeIndex can advance uniformly across
// cycles even if PreFilter restricts candidate nodes. When a plugin explicitly rejects the pod,
// the rejection status is broadcast across all absent nodes in Diagnosis.NodeToStatus so preemption
// (PostFilter) has the necessary diagnostic context without triggering a full filter pass.
//
// UPSTREAM-DIFF: none, copied verbatim.
func (sched *Scheduler) prefilterNodes(ctx context.Context, schedFramework framework.Framework, state fwk.CycleState, pod *v1.Pod) (preFilterOutcome, *fwk.Status) {
	logger := klog.FromContext(ctx)
	diagnosis := framework.Diagnosis{
		NodeToStatus: framework.NewDefaultNodeToStatus(),
	}
	prefilterOutcome := preFilterOutcome{
		diagnosis: &diagnosis,
	}
	allNodes, err := sched.nodeInfoSnapshot.ListNodesInPlacement()
	prefilterOutcome.allNodes = allNodes
	if err != nil {
		return prefilterOutcome, fwk.AsStatus(err)
	}
	if len(allNodes) == 0 {
		return prefilterOutcome, nil
	}

	// Run "prefilter" plugins.
	preRes, s, unscheduledPlugins := schedFramework.RunPreFilterPlugins(ctx, state, pod)
	prefilterOutcome.result = preRes
	diagnosis.UnschedulablePlugins = unscheduledPlugins

	if s.IsSuccess() {
		return prefilterOutcome, nil
	}

	if !s.IsRejected() {
		return prefilterOutcome, s
	}

	// All nodes in NodeToStatus will have the same status so that they can be handled in the preemption.
	diagnosis.NodeToStatus.SetAbsentNodesStatus(s)

	// Record the messages from PreFilter in Diagnosis.PreFilterMsg.
	msg := s.Message()
	diagnosis.PreFilterMsg = msg
	logger.V(5).Info("Status after running PreFilter plugins for pod", "pod", klog.KObj(pod), "status", msg)
	diagnosis.AddPluginStatus(s)
	return prefilterOutcome, s

}

// getCandidateNodes derives the subset of nodes to evaluate in Filter from the PreFilter outcome.
//
// When PreFilter plugins return a restricted set of node names, each name is validated against
// the placement snapshot to prevent invalid or out-of-placement references from entering parallel
// filter workers. Any cluster nodes omitted by PreFilter are marked UnschedulableAndUnresolvable
// in Diagnosis.NodeToStatus so preemption avoids attempting unresolvable evictions on them.
//
// UPSTREAM-DIFF: none, copied verbatim.
func (sched *Scheduler) getCandidateNodes(preFilterOutcome preFilterOutcome) []fwk.NodeInfo {
	preRes := preFilterOutcome.result
	if preRes.AllNodes() {
		return preFilterOutcome.allNodes
	}

	diagnosis := preFilterOutcome.diagnosis
	nodes := make([]fwk.NodeInfo, 0, len(preRes.NodeNames))
	for nodeName := range preRes.NodeNames {
		// PreRes may return nodeName(s) which do not exist; we verify
		// node exists in the Snapshot within the selected placement.
		if nodeInfo, err := sched.nodeInfoSnapshot.GetNodeInPlacement(nodeName); err == nil {
			nodes = append(nodes, nodeInfo)
		}
	}
	diagnosis.NodeToStatus.SetAbsentNodesStatus(fwk.NewStatus(fwk.UnschedulableAndUnresolvable, fmt.Sprintf("node(s) didn't satisfy plugin(s) %v", sets.List(diagnosis.UnschedulablePlugins))))

	return nodes
}

// filterWithExtenders filters candidate nodes through configured extenders.
//
// Because external extenders lack event-driven requeueing hooks (EnqueueExtensions), any extender
// rejection that reduces the feasible set adds framework.ExtenderName to Diagnosis.UnschedulablePlugins.
// This ensures unschedulable pods are retried on any cluster event rather than waiting for plugin-specific
// triggers.
//
// UPSTREAM-DIFF: filters []fwk.NodeInfo instead of []framework.NodeWithRank.
func (sched *Scheduler) filterWithExtenders(ctx context.Context, schedFramework framework.Framework, pod *v1.Pod, feasibleNodes []fwk.NodeInfo, diagnosis *framework.Diagnosis) ([]fwk.NodeInfo, error) {
	feasibleNodesAfterExtender, err := findNodesThatPassExtenders(ctx, schedFramework.Extenders(), pod, feasibleNodes, diagnosis.NodeToStatus)
	if err != nil {
		return nil, err
	}
	if len(feasibleNodesAfterExtender) != len(feasibleNodes) {
		// Extenders filtered out some nodes.
		//
		// Extender doesn't support any kind of requeueing feature like EnqueueExtensions in the scheduling framework.
		// When Extenders reject some Nodes and the pod ends up being unschedulable,
		// we put fwk.ExtenderName to pInfo.UnschedulablePlugins.
		// This Pod will be requeued from unschedulable pod pool to activeQ/backoffQ
		// by any kind of cluster events.
		// https://github.com/kubernetes/kubernetes/issues/122019
		if diagnosis.UnschedulablePlugins == nil {
			diagnosis.UnschedulablePlugins = sets.New[string]()
		}
		diagnosis.UnschedulablePlugins.Insert(framework.ExtenderName)
	}

	return feasibleNodesAfterExtender, nil
}

// findNodesThatFitPod filters the nodes to find the ones that fit the pod based on the framework
// filter plugins and filter extenders.
//
// UPSTREAM-DIFF: the CycleState comes from podInfo, the nominated node is read from pod.Status.NominatedNodeName
// rather than through schedFramework.NominatedNodeName (which the pinned k8s.io/kubernetes lacks; with the DRAPreemption
// feature gate, it reads the nomination from the PodNominator, so that lagging pod objects do not ignore or drop
// held DRA devices), and the feasible nodes are returned as []fwk.NodeInfo instead of []framework.NodeWithRank (see findNodesThatPassFilters).
func (sched *Scheduler) findNodesThatFitPod(ctx context.Context, schedFramework framework.Framework, podInfo *PendingPod) ([]fwk.NodeInfo, *framework.Diagnosis, string, error) {
	state := podInfo.CycleState
	pod := podInfo.Pod
	preFilterOutcome, status := sched.prefilterNodes(ctx, schedFramework, state, pod)
	diagnosis := preFilterOutcome.diagnosis
	if !status.IsSuccess() {
		if status.IsRejected() {
			return nil, diagnosis, "", nil
		}
		return nil, diagnosis, "", status.AsError()
	}

	var nodeHint string
	if sched.opportunisticBatchingEnabled() {
		// We get the node hint even if we have a nominated name for simplicity, but we could potentially avoid it
		// in this scenario in the future.
		nodeHint = schedFramework.GetNodeHint(ctx, pod, podInfo.PodSignature, state, sched.cycleProvider())
	}

	// "NominatedNodeName" can potentially be set in a previous scheduling cycle as a result of preemption.
	// This node is likely the only candidate that will fit the pod, and hence we try it first before iterating over all nodes.
	// We take the same tack for hinted nodes from the batch module.
	if len(pod.Status.NominatedNodeName) > 0 || len(nodeHint) > 0 {
		feasibleNodes, err := sched.evaluateNominatedNode(ctx, pod, schedFramework, state, nodeHint, diagnosis)
		if err != nil {
			utilruntime.HandleErrorWithContext(ctx, err, "Evaluation failed on nominated node", "pod", klog.KObj(pod), "node", pod.Status.NominatedNodeName)
		}
		// Nominated node passes all the filters, scheduler is good to assign this node to the pod.
		if len(feasibleNodes) != 0 {
			return feasibleNodes, diagnosis, nodeHint, nil
		}
	}

	nodes := sched.getCandidateNodes(preFilterOutcome)
	if len(nodes) == 0 {
		return nil, diagnosis, nodeHint, nil
	}

	// The budget is computed from the candidate list, which PreFilter may have narrowed —
	// not from allNodes.
	numNodesToFind := sched.numNodesToFind(schedFramework, int32(len(nodes)))
	feasibleNodes, err := sched.findNodesThatPassFilters(ctx, schedFramework, state, pod, diagnosis, nodes, numNodesToFind)
	// always try to update the sched.nextStartNodeIndex regardless of whether an error has occurred
	// this is helpful to make sure that all the nodes have a chance to be searched
	processedNodes := len(feasibleNodes) + diagnosis.NodeToStatus.Len()
	if len(preFilterOutcome.allNodes) > 0 {
		sched.nextStartNodeIndex = (sched.nextStartNodeIndex + processedNodes) % len(preFilterOutcome.allNodes)
	}
	if err != nil {
		return nil, diagnosis, nodeHint, err
	}

	feasibleNodes, err = sched.filterWithExtenders(ctx, schedFramework, pod, feasibleNodes, diagnosis)
	if err != nil {
		return nil, diagnosis, nodeHint, err
	}
	return feasibleNodes, diagnosis, nodeHint, nil
}

// evaluateNominatedNode checks whether the pod fits the node it was nominated to (or hinted at).
//
// UPSTREAM-DIFF: reads the nominated node from pod.Status.NominatedNodeName instead of taking it as
// the nominatedNodeName argument (see findNodesThatFitPod), and returns the feasible nodes as
// []fwk.NodeInfo instead of []framework.NodeWithRank.
func (sched *Scheduler) evaluateNominatedNode(ctx context.Context, pod *v1.Pod, schedFramework framework.Framework, state fwk.CycleState, nodeHint string, diagnosis *framework.Diagnosis) ([]fwk.NodeInfo, error) {
	// In the future we could potentially use the hint if the nominated node failed.
	// https://github.com/kubernetes/kubernetes/issues/135163
	nnn := pod.Status.NominatedNodeName
	if len(nnn) == 0 {
		nnn = nodeHint
	}

	nodeInfo, err := sched.nodeInfoSnapshot.GetNodeInPlacement(nnn)
	if err != nil {
		if _, err := sched.nodeInfoSnapshot.Get(nnn); err != nil {
			return nil, err
		}
		// It's not an error if NNN is in the cluster but not in the placement.
		// This can happen during the pod group placement scheduling cycle, where we simulate multiple potential placements.
		logger := klog.FromContext(ctx)
		logger.V(4).Info("Pod's nominated node is present in the cluster but not available in the current placement", "pod", klog.KObj(pod), "node", pod.Status.NominatedNodeName)
		return nil, nil
	}
	node := []fwk.NodeInfo{nodeInfo}
	feasibleNodes, err := sched.findNodesThatPassFilters(ctx, schedFramework, state, pod, diagnosis, node, int32(len(node)))
	if err != nil {
		return nil, err
	}

	feasibleNodes, err = findNodesThatPassExtenders(ctx, schedFramework.Extenders(), pod, feasibleNodes, diagnosis.NodeToStatus)
	if err != nil {
		return nil, err
	}

	return feasibleNodes, nil
}

// hasScoring checks if scoring nodes is configured.
//
// UPSTREAM-DIFF: a plain function taking the framework, instead of a Scheduler method, because the
// extenders are read from the framework rather than from sched.Extenders.
func hasScoring(fwk framework.Framework) bool {
	if fwk.HasScorePlugins() {
		return true
	}
	for _, extender := range fwk.Extenders() {
		if extender.IsPrioritizer() {
			return true
		}
	}
	return false
}

// hasExtenderFilters checks if any extenders filter nodes.
//
// UPSTREAM-DIFF: a plain function taking the framework, instead of a Scheduler method, because the
// extenders are read from the framework rather than from sched.Extenders.
func hasExtenderFilters(fwk framework.Framework) bool {
	for _, extender := range fwk.Extenders() {
		if extender.IsFilter() {
			return true
		}
	}
	return false
}

// findNodesThatPassFilters finds the nodes that fit the filter plugins.
//
// UPSTREAM-DIFF: returns []fwk.NodeInfo instead of []framework.NodeWithRank and has no
// allowRankNodes argument: the pinned k8s.io/kubernetes has no RankNodes extension point, so the
// RankNodes pass and nodeFilterCoordinator are left out and a plain parallel loop filters the nodes
// instead. That loop cancels on the first feasible node past numNodesToFind rather than as soon as
// numNodesToFind are found, and records the rejected nodes in diagnosis after the loop rather than
// during it.
// Migration Plan (1.38): copy the upstream body, together with nodeFilterCoordinator, once
// k8s.io/kubernetes provides RankNodes.
func (sched *Scheduler) findNodesThatPassFilters(
	ctx context.Context,
	schedFramework framework.Framework,
	state fwk.CycleState,
	pod *v1.Pod,
	diagnosis *framework.Diagnosis,
	nodes []fwk.NodeInfo,
	numNodesToFind int32) ([]fwk.NodeInfo, error) {
	numAllNodes := len(nodes)
	if numAllNodes == 0 {
		return nil, nil
	}

	// Create feasible list with enough space to avoid growing it
	// and allow assigning.
	feasibleNodes := make([]fwk.NodeInfo, numNodesToFind)

	if !schedFramework.HasFilterPlugins() {
		for i := range feasibleNodes {
			feasibleNodes[i] = nodes[(sched.nextStartNodeIndex+i)%numAllNodes]
		}
		return feasibleNodes, nil
	}

	errCh := parallelize.NewResultChannel[error]()
	var feasibleNodesLen int32
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(errors.New("findNodesThatPassFilters has completed"))

	type nodeStatus struct {
		node   string
		status *fwk.Status
	}
	result := make([]*nodeStatus, numAllNodes)
	checkNode := func(i int) {
		// We check the nodes starting from where we left off in the previous scheduling cycle,
		// this is to make sure all nodes have the same chance of being examined across pods.
		nodeInfo := nodes[(sched.nextStartNodeIndex+i)%numAllNodes]
		status := schedFramework.RunFilterPluginsWithNominatedPods(ctx, state, pod, nodeInfo)
		if status.Code() == fwk.Error {
			errCh.SendWithCancel(status.AsError(), func() {
				cancel(errors.New("some other Filter operation failed"))
			})
			return
		}
		if status.IsSuccess() {
			length := atomic.AddInt32(&feasibleNodesLen, 1)
			if length > numNodesToFind {
				cancel(errors.New("findNodesThatPassFilters has found enough nodes"))
				atomic.AddInt32(&feasibleNodesLen, -1)
			} else {
				feasibleNodes[length-1] = nodeInfo
			}
		} else {
			result[i] = &nodeStatus{node: nodeInfo.Node().Name, status: status}
		}
	}

	beginCheckNode := time.Now()
	statusCode := fwk.Success
	defer func() {
		// We record Filter extension point latency here instead of in framework.go because framework.RunFilterPlugins
		// function is called for each node, whereas we want to have an overall latency for all nodes per scheduling cycle.
		// Note that this latency also includes latency for `addNominatedPods`, which calls framework.RunPreFilterAddPod.
		metrics.FrameworkExtensionPointDuration.WithLabelValues(metrics.Filter, statusCode.String(), schedFramework.ProfileName()).Observe(metrics.SinceInSeconds(beginCheckNode))
	}()

	// Stops searching for more nodes once the configured number of feasible nodes
	// are found.
	schedFramework.Parallelizer().Until(ctx, numAllNodes, checkNode, metrics.Filter)
	feasibleNodes = feasibleNodes[:feasibleNodesLen]
	for _, item := range result {
		if item == nil {
			continue
		}
		diagnosis.NodeToStatus.Set(item.node, item.status)
		diagnosis.AddPluginStatus(item.status)
	}
	if err := errCh.Receive(); err != nil {
		statusCode = fwk.Error
		return feasibleNodes, err
	}
	return feasibleNodes, nil
}

// numNodesToFind decides how many feasible nodes Filter should collect, following
// kube-scheduler's percentageOfNodesToScore policy. When no extenders filter nodes and scoring is
// either unconfigured or skipped via firstFit, there is no use for a second candidate, so one is enough.
//
// UPSTREAM-DIFF: none, copied verbatim.
func (sched *Scheduler) numNodesToFind(schedFramework framework.Framework, numAllNodes int32) int32 {
	if numAllNodes == 0 {
		return 0
	}

	if !hasExtenderFilters(schedFramework) && (sched.firstFit || !hasScoring(schedFramework)) {
		return 1
	}
	return sched.numFeasibleNodesToFind(schedFramework.PercentageOfNodesToScore(), numAllNodes)
}

// numFeasibleNodesToFind returns the number of feasible nodes that once found, the scheduler stops
// its search for more feasible nodes.
//
// UPSTREAM-DIFF: none, copied verbatim.
func (sched *Scheduler) numFeasibleNodesToFind(percentageOfNodesToScore *int32, numAllNodes int32) (numNodes int32) {
	if numAllNodes < minFeasibleNodesToFind {
		return numAllNodes
	}

	// Use profile percentageOfNodesToScore if it's set. Otherwise, use global percentageOfNodesToScore.
	var percentage int32
	if percentageOfNodesToScore != nil {
		percentage = *percentageOfNodesToScore
	} else {
		percentage = sched.percentageOfNodesToScore
	}

	if percentage == 0 {
		percentage = max(int32(50)-numAllNodes/125, minFeasibleNodesPercentageToFind)
	}

	numNodes = numAllNodes * percentage / 100
	if numNodes < minFeasibleNodesToFind {
		return minFeasibleNodesToFind
	}

	return numNodes
}

// findNodesThatPassExtenders runs the filter extenders over the nodes that passed the filter plugins.
//
// UPSTREAM-DIFF: none, copied verbatim.
func findNodesThatPassExtenders(ctx context.Context, extenders []fwk.Extender, pod *v1.Pod, feasibleNodes []fwk.NodeInfo, statuses *framework.NodeToStatus) ([]fwk.NodeInfo, error) {
	logger := klog.FromContext(ctx)

	// Extenders are called sequentially.
	// Nodes in original feasibleNodes can be excluded in one extender, and pass on to the next
	// extender in a decreasing manner.
	for _, extender := range extenders {
		if len(feasibleNodes) == 0 {
			break
		}
		if !extender.IsInterested(pod) {
			continue
		}

		// Status of failed nodes in failedAndUnresolvableMap will be added to <statuses>,
		// so that the scheduler framework can respect the UnschedulableAndUnresolvable status for
		// particular nodes, and this may eventually improve preemption efficiency.
		// Note: users are recommended to configure the extenders that may return UnschedulableAndUnresolvable
		// status ahead of others.
		feasibleList, failedMap, failedAndUnresolvableMap, err := extender.Filter(pod, feasibleNodes)
		if err != nil {
			if extender.IsIgnorable() {
				logger.Info("Skipping extender as it returned error and has ignorable flag set", "extender", extender, "err", err)
				continue
			}
			return nil, err
		}

		for failedNodeName, failedMsg := range failedAndUnresolvableMap {
			statuses.Set(failedNodeName, fwk.NewStatus(fwk.UnschedulableAndUnresolvable, failedMsg))
		}

		for failedNodeName, failedMsg := range failedMap {
			if _, found := failedAndUnresolvableMap[failedNodeName]; found {
				// failedAndUnresolvableMap takes precedence over failedMap
				// note that this only happens if the extender returns the node in both maps
				continue
			}
			statuses.Set(failedNodeName, fwk.NewStatus(fwk.Unschedulable, failedMsg))
		}

		feasibleNodes = feasibleList
	}
	return feasibleNodes, nil
}

// prioritizeNodes prioritizes the nodes by running the score plugins,
// which return a score for each node from the call to RunScorePlugins().
// The scores from each plugin are added together to make the score for that node, then
// any extenders are run as well.
// All scores are finally combined (added) to get the total weighted scores of all nodes
//
// UPSTREAM-DIFF: none, copied verbatim.
func prioritizeNodes(
	ctx context.Context,
	extenders []fwk.Extender,
	schedFramework framework.Framework,
	state fwk.CycleState,
	pod *v1.Pod,
	nodes []fwk.NodeInfo,
) ([]fwk.NodePluginScores, error) {
	logger := klog.FromContext(ctx)
	// If no priority configs are provided, then all nodes will have a score of one.
	// This is required to generate the priority list in the required format
	if len(extenders) == 0 && !schedFramework.HasScorePlugins() {
		result := make([]fwk.NodePluginScores, 0, len(nodes))
		for i := range nodes {
			result = append(result, fwk.NodePluginScores{
				Name:       nodes[i].Node().Name,
				TotalScore: 1,
			})
		}
		return result, nil
	}

	// Run PreScore plugins.
	preScoreStatus := schedFramework.RunPreScorePlugins(ctx, state, pod, nodes)
	if !preScoreStatus.IsSuccess() {
		return nil, preScoreStatus.AsError()
	}

	// Run the Score plugins.
	nodesScores, scoreStatus := schedFramework.RunScorePlugins(ctx, state, pod, nodes)
	if !scoreStatus.IsSuccess() {
		return nil, scoreStatus.AsError()
	}

	// Additional details logged at level 10 if enabled.
	loggerVTen := logger.V(10)
	if loggerVTen.Enabled() {
		for _, nodeScore := range nodesScores {
			for _, pluginScore := range nodeScore.Scores {
				loggerVTen.Info("Plugin scored node for pod", "pod", klog.KObj(pod), "plugin", pluginScore.Name, "node", nodeScore.Name, "score", pluginScore.Score)
			}
		}
	}

	if len(extenders) != 0 && nodes != nil {
		// allNodeExtendersScores has all extenders scores for all nodes.
		// It is keyed with node name.
		allNodeExtendersScores := make(map[string]*fwk.NodePluginScores, len(nodes))
		var mu sync.Mutex
		var wg sync.WaitGroup
		for i := range extenders {
			if !extenders[i].IsInterested(pod) {
				continue
			}
			wg.Add(1)
			go func(extIndex int) {
				metrics.Goroutines.WithLabelValues(metrics.PrioritizingExtender).Inc()
				defer func() {
					metrics.Goroutines.WithLabelValues(metrics.PrioritizingExtender).Dec()
					wg.Done()
				}()
				prioritizedList, weight, err := extenders[extIndex].Prioritize(pod, nodes)
				if err != nil {
					// Prioritization errors from extender can be ignored, let k8s/other extenders determine the priorities
					logger.V(5).Info("Failed to run extender's priority function. No score given by this extender.", "error", err, "pod", klog.KObj(pod), "extender", extenders[extIndex].Name())
					return
				}
				mu.Lock()
				defer mu.Unlock()
				for i := range *prioritizedList {
					nodename := (*prioritizedList)[i].Host
					score := (*prioritizedList)[i].Score
					if loggerVTen.Enabled() {
						loggerVTen.Info("Extender scored node for pod", "pod", klog.KObj(pod), "extender", extenders[extIndex].Name(), "node", nodename, "score", score)
					}

					// MaxExtenderPriority may diverge from the max priority used in the scheduler and defined by MaxNodeScore,
					// therefore we need to scale the score returned by extenders to the score range used by the scheduler.
					// UPSTREAM-DIFF: uses fwk.MaxScore, while upstream still uses the deprecated fwk.MaxNodeScore alias.
					finalscore := score * weight * (fwk.MaxScore / extenderv1.MaxExtenderPriority)

					if allNodeExtendersScores[nodename] == nil {
						allNodeExtendersScores[nodename] = &fwk.NodePluginScores{
							Name:   nodename,
							Scores: make([]fwk.PluginScore, 0, len(extenders)),
						}
					}
					allNodeExtendersScores[nodename].Scores = append(allNodeExtendersScores[nodename].Scores, fwk.PluginScore{
						Name:  extenders[extIndex].Name(),
						Score: finalscore,
					})
					allNodeExtendersScores[nodename].TotalScore += finalscore
				}
			}(i)
		}
		// wait for all go routines to finish
		wg.Wait()
		for i := range nodesScores {
			if score, ok := allNodeExtendersScores[nodes[i].Node().Name]; ok {
				nodesScores[i].Scores = append(nodesScores[i].Scores, score.Scores...)
				nodesScores[i].TotalScore += score.TotalScore
				nodesScores[i].Randomizer = rand.Int()
			}
		}
	}

	if loggerVTen.Enabled() {
		for i := range nodesScores {
			loggerVTen.Info("Calculated node's final score for pod", "pod", klog.KObj(pod), "node", nodesScores[i].Name, "score", nodesScores[i].TotalScore)
		}
	}
	return nodesScores, nil
}
