/*
Copyright 2026.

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

package controller

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	gpuv1alpha1 "github.com/chirichexe/kratos/api/v1alpha1"
	"github.com/chirichexe/kratos/internal/scoring"
)

const (
	executionJobConditionType       = "ExecutionJobCreated"
	failedConditionType             = "Failed"
	profileSummaryConfigMapKey      = "summary.json"
	profilingCompletedConditionType = "ProfilingCompleted"
	profilingPendingConditionType   = "ProfilingPending"
	profilingRunningConditionType   = "ProfilingRunning"
	defaultRuntimeClassName         = "nvidia"
	defaultNsightComputeImage       = "kratos-nsight-compute-poc:latest"
	defaultWorkloadExecutable       = "/cuda-samples/vectorAdd"
	sharedWorkloadVolumeName        = "workload"
	sharedWorkloadMountPath         = "/shared"
	workloadProfileLabel            = "gpu.scheduler.io/workload-profile"
)

var (
	errInvalidProfileSummary     = errors.New("invalid profile summary")
	errProfileSummaryMissing     = errors.New("profile summary missing")
	errNoEligibleNode            = errors.New("no node satisfies the CUDAExperiment's minimum constraints")
	errExecutionJobUnschedulable = errors.New("execution Job has a Pod that cannot be scheduled onto any node")
)

// CUDAExperimentReconciler reconciles a CUDAExperiment object
type CUDAExperimentReconciler struct {
	client.Client
	Scheme             *runtime.Scheme
	NsightComputeImage string
	NodeScorer         scoring.NodeScorer
}

// +kubebuilder:rbac:groups=gpu.scheduler.io,resources=cudaexperiments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gpu.scheduler.io,resources=cudaexperiments/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=gpu.scheduler.io,resources=cudaexperiments/finalizers,verbs=update
// +kubebuilder:rbac:groups=gpu.scheduler.io,resources=workloadprofiles,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=gpu.scheduler.io,resources=workloadprofiles/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.24.1/pkg/reconcile
func (r *CUDAExperimentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var experiment gpuv1alpha1.CUDAExperiment
	if err := r.Get(ctx, req.NamespacedName, &experiment); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if !experiment.Spec.ProfilingEnabled { // if profiling is disabled
		if err := r.ensureExecutionJob(ctx, &experiment); err != nil {
			return r.handleEnsureExecutionJobErr(ctx, &experiment, err ) // skip profiling and go straight to execution
		}
		return ctrl.Result{}, r.setExecutionJobCreatedCondition(ctx, &experiment)
	}

	// if there is a reusable WorkloadProfile, skip profiling 
	reusableProfile, err := r.findWorkloadProfile(ctx, &experiment)
	if err != nil {
		return ctrl.Result{}, err
	}
	if reusableProfile != nil && reusableProfile.Name != workloadProfileName(&experiment) {
		ctrl.LoggerFrom(ctx).Info("Reusing WorkloadProfile from another CUDAExperiment, skipping profiling",
			"profile", reusableProfile.Name, "sourceExperiment", reusableProfile.Spec.SourceCUDAExperiment)
	}
	if reusableProfile == nil {
		profilingJob, created, err := r.ensureProfilingJob(ctx, &experiment)
		if err != nil {
			return ctrl.Result{}, err
		}
		if created {
			return ctrl.Result{}, r.setProfilingPendingCondition(ctx, &experiment)
		}
		if isJobFailed(profilingJob) {
			return ctrl.Result{}, r.setFailedCondition(
				ctx,
				&experiment,
				"ProfilingJobFailed",
				fmt.Sprintf("Profiling Job %q failed", profilingJobName(&experiment)),
			)
		}
		if isJobComplete(profilingJob) {
			if err := r.createOrUpdateWorkloadProfileFromSummary(ctx, &experiment); err != nil {
				if errors.Is(err, errProfileSummaryMissing) {
					return ctrl.Result{}, r.setFailedCondition(
						ctx,
						&experiment,
						"ProfileSummaryMissing",
						fmt.Sprintf("Profile summary ConfigMap %q or key %q is missing", profileSummaryConfigMapName(&experiment), profileSummaryConfigMapKey),
					)
				}
				if errors.Is(err, errInvalidProfileSummary) {
					return ctrl.Result{}, r.setFailedCondition(
						ctx,
						&experiment,
						"InvalidProfileSummary",
						fmt.Sprintf("Profile summary ConfigMap %q contains invalid %q", profileSummaryConfigMapName(&experiment), profileSummaryConfigMapKey),
					)
				}
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, r.setProfilingCompletedCondition(ctx, &experiment)
		}
		return ctrl.Result{}, r.setProfilingRunningCondition(ctx, &experiment)
	}

	if err := r.ensureExecutionJob(ctx, &experiment); err != nil {
		return r.handleEnsureExecutionJobErr(ctx, &experiment, err)
	}
	return ctrl.Result{}, r.setExecutionJobCreatedCondition(ctx, &experiment)
}

// handleEnsureExecutionJobErr translates an ensureExecutionJob error into a
// reconcile result, setting a Failed condition when no node satisfies the
// experiment's constraints instead of requeuing forever on the same error.
func (r *CUDAExperimentReconciler) handleEnsureExecutionJobErr(
	ctx context.Context,
	experiment *gpuv1alpha1.CUDAExperiment,
	err error,
) (ctrl.Result, error) {
	if errors.Is(err, errNoEligibleNode) {
		return ctrl.Result{}, r.setFailedCondition(ctx, experiment, "NoEligibleNode",
			"No cluster node satisfies spec.minimumComputeCapability / spec.minimumMemory")
	}
	if errors.Is(err, errExecutionJobUnschedulable) {
		return ctrl.Result{}, r.setFailedCondition(ctx, experiment, "ExecutionJobUnschedulable",
			fmt.Sprintf("Execution Job %q has a Pod the scheduler cannot place on any node", executionJobName(experiment)))
	}
	return ctrl.Result{}, err
}

func (r *CUDAExperimentReconciler) ensureExecutionJob(ctx context.Context, experiment *gpuv1alpha1.CUDAExperiment) error {
	jobName := executionJobName(experiment)
	var job batchv1.Job
	err := r.Get(ctx, types.NamespacedName{Name: jobName, Namespace: experiment.Namespace}, &job)
	if apierrors.IsNotFound(err) {
		nodeSelector, usedProfile, err := r.nodeSelectorForExperiment(ctx, experiment)
		if err != nil {
			return err
		}
		job = r.executionJobForExperiment(experiment, nodeSelector, usedProfile)
		if err := ctrl.SetControllerReference(experiment, &job, r.Scheme); err != nil {
			return err
		}
		if err := r.Create(ctx, &job); err != nil {
			return err
		}
		log := ctrl.LoggerFrom(ctx)
		log.Info("Created Job", "name", job.Name, "namespace", job.Namespace)
		return nil
	}
	if err != nil {
		return err
	}
	return r.checkExecutionJobSchedulable(ctx, &job)
}

// checkExecutionJobSchedulable reports errExecutionJobUnschedulable when any
// Pod of the execution Job has been rejected by the scheduler. The Job's own
// status never reflects this: a Pod that cannot be placed just stays
// Pending, and with BackoffLimit 0 the Job neither completes nor fails on
// its own, so without this check the experiment would report
// ExecutionJobCreated forever while doing nothing.
func (r *CUDAExperimentReconciler) checkExecutionJobSchedulable(ctx context.Context, job *batchv1.Job) error {
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(job.Namespace), client.MatchingLabels{"job-name": job.Name}); err != nil {
		return err
	}
	if slices.ContainsFunc(pods.Items, podIsUnschedulable) {
		return errExecutionJobUnschedulable
	}
	return nil
}

// podIsUnschedulable reports whether the scheduler has rejected the Pod,
// per its PodScheduled condition.
func podIsUnschedulable(pod corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodScheduled {
			return condition.Status == corev1.ConditionFalse
		}
	}
	return false
}

// nodeSelectorForExperiment narrows the cluster's nodes to those satisfying
// spec.minimumComputeCapability / spec.minimumMemory (when set), then scores
// the remaining nodes against a reusable WorkloadProfile and returns a
// NodeSelector pinning the execution Job to the best-scoring one, plus the
// name of the WorkloadProfile that informed the decision (empty when none
// was used, e.g. constraint-only selection or no selector at all).
//
// It returns a nil selector (meaning: let the scheduler decide) when there
// are no constraints and either profiling is disabled, no scorer is
// configured, no profile is available yet, or no node could be scored (e.g.
// no GPU Operator labels present). It returns errNoEligibleNode when
// constraints are set but no node satisfies them.
func (r *CUDAExperimentReconciler) nodeSelectorForExperiment(
	ctx context.Context,
	experiment *gpuv1alpha1.CUDAExperiment,
) (map[string]string, string, error) {
	hasConstraints := experiment.Spec.MinimumComputeCapability != "" || experiment.Spec.MinimumMemory != ""
	canScore := experiment.Spec.ProfilingEnabled && r.NodeScorer != nil

	if !hasConstraints && !canScore {
		return nil, "", nil
	}

	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes); err != nil {
		return nil, "", err
	}

	eligible, err := scoring.FilterByConstraints(nodes.Items, experiment.Spec.MinimumComputeCapability, experiment.Spec.MinimumMemory)
	if err != nil {
		return nil, "", err
	}
	// A node can only ever run the execution Job if it actually has the GPU
	// capacity allocatable and is schedulable (not cordoned, no untolerated
	// taint such as the control-plane's NoSchedule); constraint labels alone
	// say nothing about either. Filtering here, before scoring or the
	// constraint-only fallback below, keeps both selection paths from
	// pinning the Job to a node that can never run it.
	eligible = scoring.FilterGPUNodes(eligible, int64(gpuCountForExperiment(experiment)))
	eligible = filterSchedulableNodes(eligible)
	if hasConstraints && len(eligible) == 0 {
		return nil, "", errNoEligibleNode
	}

	log := ctrl.LoggerFrom(ctx)

	if canScore {
		profile, err := r.findWorkloadProfile(ctx, experiment)
		if err != nil {
			return nil, "", err
		}
		if profile != nil {
			scored, err := r.NodeScorer.ScoreNodes(ctx, profile, eligible)
			if err != nil {
				return nil, "", err
			}
			if len(scored) > 0 {
				best := scored[0]
				log.Info("Selected node for execution Job based on scoring",
					"node", best.NodeName, "score", best.TotalScore, "breakdown", best.Breakdown)
				return map[string]string{corev1.LabelHostname: best.NodeName}, profile.Name, nil
			}
		}
	}

	if !hasConstraints {
		return nil, "", nil
	}

	node := firstNodeNameSorted(eligible)
	log.Info("Selected node for execution Job based on constraints only (no profile to score against)", "node", node)
	return map[string]string{corev1.LabelHostname: node}, "", nil
}

// filterSchedulableNodes returns the subset of nodes that can host a Pod
// with no tolerations configured: not cordoned, and carrying no
// NoSchedule/NoExecute taint (e.g. a kind/K8s control-plane node).
func filterSchedulableNodes(nodes []corev1.Node) []corev1.Node {
	result := make([]corev1.Node, 0, len(nodes))
	for _, node := range nodes {
		if node.Spec.Unschedulable {
			continue
		}
		if slices.ContainsFunc(node.Spec.Taints, func(t corev1.Taint) bool {
			return t.Effect == corev1.TaintEffectNoSchedule || t.Effect == corev1.TaintEffectNoExecute
		}) {
			continue
		}
		result = append(result, node)
	}
	return result
}

// firstNodeNameSorted returns the alphabetically first node name, for a
// deterministic pick among constraint-eligible nodes when no WorkloadProfile
// is available to score them.
func firstNodeNameSorted(nodes []corev1.Node) string {
	names := make([]string, len(nodes))
	for i, n := range nodes {
		names[i] = n.Name
	}
	slices.Sort(names)
	return names[0]
}

func (r *CUDAExperimentReconciler) ensureProfilingJob(
	ctx context.Context,
	experiment *gpuv1alpha1.CUDAExperiment,
) (*batchv1.Job, bool, error) {
	jobName := profilingJobName(experiment)
	job := &batchv1.Job{}
	err := r.Get(ctx, types.NamespacedName{Name: jobName, Namespace: experiment.Namespace}, job)
	if apierrors.IsNotFound(err) {
		newJob := r.profilingJobForExperiment(experiment)
		if err := ctrl.SetControllerReference(experiment, &newJob, r.Scheme); err != nil {
			return nil, false, err
		}
		if err := r.Create(ctx, &newJob); err != nil {
			return nil, false, err
		}
		log := ctrl.LoggerFrom(ctx)
		log.Info("Created Job", "name", newJob.Name, "namespace", newJob.Namespace)
		return &newJob, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	return job, false, nil
}

// findWorkloadProfile returns a WorkloadProfile that can be reused for this
// experiment: its own <name>-profile if one exists, otherwise the
// alphabetically first WorkloadProfile in the same namespace whose
// Spec.WorkloadImage and Spec.Command match this experiment's, regardless of
// which CUDAExperiment originally produced it. It returns (nil, nil) when no
// reusable profile exists yet; the caller should then run profiling.
func (r *CUDAExperimentReconciler) findWorkloadProfile(
	ctx context.Context,
	experiment *gpuv1alpha1.CUDAExperiment,
) (*gpuv1alpha1.WorkloadProfile, error) {
	own := &gpuv1alpha1.WorkloadProfile{}
	err := r.Get(ctx, types.NamespacedName{Name: workloadProfileName(experiment), Namespace: experiment.Namespace}, own)
	if err == nil {
		return own, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, err
	}

	var profiles gpuv1alpha1.WorkloadProfileList
	if err := r.List(ctx, &profiles, client.InNamespace(experiment.Namespace)); err != nil {
		return nil, err
	}

	var candidates []gpuv1alpha1.WorkloadProfile
	for _, p := range profiles.Items {
		if p.Spec.WorkloadImage == experiment.Spec.Image && slices.Equal(p.Spec.Command, experiment.Spec.Command) {
			candidates = append(candidates, p)
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	slices.SortFunc(candidates, func(a, b gpuv1alpha1.WorkloadProfile) int { return cmp.Compare(a.Name, b.Name) })
	return &candidates[0], nil
}

func (r *CUDAExperimentReconciler) createOrUpdateWorkloadProfileFromSummary(
	ctx context.Context,
	experiment *gpuv1alpha1.CUDAExperiment,
) error {
	summary, err := r.profileSummary(ctx, experiment)
	if err != nil {
		return err
	}

	profileName := workloadProfileName(experiment)
	profile := &gpuv1alpha1.WorkloadProfile{}
	err = r.Get(ctx, types.NamespacedName{Name: profileName, Namespace: experiment.Namespace}, profile)
	if apierrors.IsNotFound(err) {
		profile = &gpuv1alpha1.WorkloadProfile{
			ObjectMeta: metav1.ObjectMeta{
				Name:      profileName,
				Namespace: experiment.Namespace,
			},
		}
		setWorkloadProfileSpec(profile, experiment)
		if err := ctrl.SetControllerReference(experiment, profile, r.Scheme); err != nil {
			return err
		}
		if err := r.Create(ctx, profile); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else {
		setWorkloadProfileSpec(profile, experiment)
		if err := ctrl.SetControllerReference(experiment, profile, r.Scheme); err != nil {
			return err
		}
		if err := r.Update(ctx, profile); err != nil {
			return err
		}
	}

	profile.Status.BoundType = summary.BoundType
	profile.Status.Metrics = summary.Metrics
	if err := r.Status().Update(ctx, profile); err != nil {
		return err
	}

	log := ctrl.LoggerFrom(ctx)
	log.Info("Updated WorkloadProfile from profile summary", "name", profile.Name, "namespace", profile.Namespace)
	return nil
}

func (r *CUDAExperimentReconciler) profileSummary(
	ctx context.Context,
	experiment *gpuv1alpha1.CUDAExperiment,
) (profileSummary, error) {
	configMap := &corev1.ConfigMap{}
	err := r.Get(ctx, types.NamespacedName{
		Name:      profileSummaryConfigMapName(experiment),
		Namespace: experiment.Namespace,
	}, configMap)
	if apierrors.IsNotFound(err) {
		return profileSummary{}, errProfileSummaryMissing
	}
	if err != nil {
		return profileSummary{}, err
	}

	raw, ok := configMap.Data[profileSummaryConfigMapKey]
	if !ok || raw == "" {
		return profileSummary{}, errProfileSummaryMissing
	}
	return parseProfileSummary(raw)
}

func setWorkloadProfileSpec(profile *gpuv1alpha1.WorkloadProfile, experiment *gpuv1alpha1.CUDAExperiment) {
	profile.Spec.WorkloadImage = experiment.Spec.Image
	profile.Spec.Command = append([]string(nil), experiment.Spec.Command...)
	profile.Spec.Arguments = append([]string(nil), experiment.Spec.Arguments...)
	profile.Spec.SourceCUDAExperiment = experiment.Name
}

type profileSummary struct {
	BoundType gpuv1alpha1.WorkloadBoundType
	Metrics   map[string]string
}

func parseProfileSummary(raw string) (profileSummary, error) {
	var summary struct {
		BoundType string         `json:"boundType"`
		Metrics   map[string]any `json:"metrics"`
	}
	if err := json.Unmarshal([]byte(raw), &summary); err != nil {
		return profileSummary{}, errInvalidProfileSummary
	}

	boundType, ok := workloadBoundType(summary.BoundType)
	if !ok {
		return profileSummary{}, errInvalidProfileSummary
	}

	metrics := make(map[string]string, len(summary.Metrics))
	for key, value := range summary.Metrics {
		switch typed := value.(type) {
		case string:
			metrics[key] = typed
		case float64:
			metrics[key] = fmt.Sprintf("%g", typed)
		default:
			return profileSummary{}, errInvalidProfileSummary
		}
	}

	return profileSummary{
		BoundType: boundType,
		Metrics:   metrics,
	}, nil
}

func workloadBoundType(value string) (gpuv1alpha1.WorkloadBoundType, bool) {
	switch gpuv1alpha1.WorkloadBoundType(value) {
	case gpuv1alpha1.WorkloadBoundCompute,
		gpuv1alpha1.WorkloadBoundMemory,
		gpuv1alpha1.WorkloadBoundMixed,
		gpuv1alpha1.WorkloadBoundUnknown:
		return gpuv1alpha1.WorkloadBoundType(value), true
	default:
		return "", false
	}
}

func (r *CUDAExperimentReconciler) setExecutionJobCreatedCondition(ctx context.Context, experiment *gpuv1alpha1.CUDAExperiment) error {
	jobName := executionJobName(experiment)
	return r.updateCUDAExperimentStatus(ctx, experiment, jobName, metav1.Condition{
		Type:               executionJobConditionType,
		Status:             metav1.ConditionTrue,
		Reason:             "JobCreated",
		Message:            fmt.Sprintf("Execution Job %q exists", jobName),
		ObservedGeneration: experiment.Generation,
	})
}

func (r *CUDAExperimentReconciler) setProfilingPendingCondition(ctx context.Context, experiment *gpuv1alpha1.CUDAExperiment) error {
	return r.updateCUDAExperimentStatus(ctx, experiment, "", metav1.Condition{
		Type:               profilingPendingConditionType,
		Status:             metav1.ConditionTrue,
		Reason:             "WaitingForProfile",
		Message:            fmt.Sprintf("Profiling Job %q exists and is waiting for WorkloadProfile %q", profilingJobName(experiment), workloadProfileName(experiment)),
		ObservedGeneration: experiment.Generation,
	})
}

func (r *CUDAExperimentReconciler) setProfilingRunningCondition(ctx context.Context, experiment *gpuv1alpha1.CUDAExperiment) error {
	return r.updateCUDAExperimentStatus(ctx, experiment, "", metav1.Condition{
		Type:               profilingRunningConditionType,
		Status:             metav1.ConditionTrue,
		Reason:             "ProfilingJobRunning",
		Message:            fmt.Sprintf("Profiling Job %q is still running", profilingJobName(experiment)),
		ObservedGeneration: experiment.Generation,
	})
}

func (r *CUDAExperimentReconciler) setProfilingCompletedCondition(ctx context.Context, experiment *gpuv1alpha1.CUDAExperiment) error {
	return r.updateCUDAExperimentStatus(ctx, experiment, "", metav1.Condition{
		Type:               profilingCompletedConditionType,
		Status:             metav1.ConditionTrue,
		Reason:             "ProfilingJobCompleted",
		Message:            fmt.Sprintf("Profiling Job %q completed", profilingJobName(experiment)),
		ObservedGeneration: experiment.Generation,
	})
}

func (r *CUDAExperimentReconciler) setFailedCondition(
	ctx context.Context,
	experiment *gpuv1alpha1.CUDAExperiment,
	reason string,
	message string,
) error {
	return r.updateCUDAExperimentStatus(ctx, experiment, "", metav1.Condition{
		Type:               failedConditionType,
		Status:             metav1.ConditionTrue,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: experiment.Generation,
	})
}

func (r *CUDAExperimentReconciler) updateCUDAExperimentStatus(
	ctx context.Context,
	experiment *gpuv1alpha1.CUDAExperiment,
	executionJob string,
	condition metav1.Condition,
) error {
	current := &gpuv1alpha1.CUDAExperiment{}
	if err := r.Get(ctx, types.NamespacedName{Name: experiment.Name, Namespace: experiment.Namespace}, current); err != nil {
		return client.IgnoreNotFound(err)
	}

	existing := meta.FindStatusCondition(current.Status.Conditions, condition.Type)
	if existing != nil &&
		existing.Status == condition.Status &&
		existing.Reason == condition.Reason &&
		existing.ObservedGeneration == current.Generation &&
		(executionJob == "" || current.Status.ExecutionJobName == executionJob) {
		return nil
	}

	if executionJob != "" {
		current.Status.ExecutionJobName = executionJob
	}
	condition.ObservedGeneration = current.Generation
	meta.SetStatusCondition(&current.Status.Conditions, condition)

	if err := r.Status().Update(ctx, current); err != nil {
		return client.IgnoreNotFound(err)
	}
	log := ctrl.LoggerFrom(ctx)
	log.Info("Updated CUDAExperiment status", "condition", condition.Type)
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *CUDAExperimentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&gpuv1alpha1.CUDAExperiment{}).
		Owns(&batchv1.Job{}).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(podToCUDAExperimentRequest)).
		Named("cudaexperiment").
		Complete(r)
}

// podToCUDAExperimentRequest maps a profiling/execution Job's Pod back to
// the CUDAExperiment that owns it, via the gpu.scheduler.io/experiment
// label every such Pod carries (see labelsForExperiment), so a scheduling
// failure on the Pod triggers a reconcile instead of going unnoticed.
func podToCUDAExperimentRequest(_ context.Context, obj client.Object) []reconcile.Request {
	experimentName, ok := obj.GetLabels()["gpu.scheduler.io/experiment"]
	if !ok || experimentName == "" {
		return nil
	}
	return []reconcile.Request{{
		NamespacedName: types.NamespacedName{Name: experimentName, Namespace: obj.GetNamespace()},
	}}
}

func (r *CUDAExperimentReconciler) executionJobForExperiment(experiment *gpuv1alpha1.CUDAExperiment, nodeSelector map[string]string, usedProfile string) batchv1.Job {
	parallelism := max(experiment.Spec.Replicas, 1)
	gpuCount := gpuCountForExperiment(experiment)
	labels := labelsForExperiment(experiment)
	if usedProfile != "" {
		labels = maps.Clone(labels)
		labels[workloadProfileLabel] = usedProfile
	}

	return batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      executionJobName(experiment),
			Namespace: experiment.Namespace,
			Labels:    labels,
		},
		Spec: batchv1.JobSpec{
			Parallelism:  &parallelism,
			Completions:  &parallelism,
			BackoffLimit: ptrTo[int32](0),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: labels,
				},
				Spec: corev1.PodSpec{
					RuntimeClassName: ptrTo(runtimeClassNameForExperiment(experiment)),
					RestartPolicy:    corev1.RestartPolicyNever,
					NodeSelector:     nodeSelector,
					Containers:       []corev1.Container{executionContainerForExperiment(experiment, gpuCount)},
				},
			},
		},
	}
}

func (r *CUDAExperimentReconciler) profilingJobForExperiment(experiment *gpuv1alpha1.CUDAExperiment) batchv1.Job {
	parallelism := max(experiment.Spec.Replicas, 1)
	gpuCount := gpuCountForExperiment(experiment)
	labels := labelsForExperiment(experiment)

	return batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      profilingJobName(experiment),
			Namespace: experiment.Namespace,
			Labels:    labels,
		},
		Spec: batchv1.JobSpec{
			Parallelism:  &parallelism,
			Completions:  &parallelism,
			BackoffLimit: ptrTo[int32](0),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: labels,
				},
				Spec: corev1.PodSpec{
					RuntimeClassName: ptrTo(runtimeClassNameForExperiment(experiment)),
					RestartPolicy:    corev1.RestartPolicyNever,
					InitContainers:   []corev1.Container{workloadStagingInitContainerForExperiment(experiment)},
					Containers:       []corev1.Container{profilingRunnerForExperiment(experiment, gpuCount, r.nsightComputeImage())},
					Volumes:          []corev1.Volume{sharedWorkloadVolume()},
				},
			},
		},
	}
}

func (r *CUDAExperimentReconciler) nsightComputeImage() string {
	if r.NsightComputeImage != "" {
		return r.NsightComputeImage
	}
	return defaultNsightComputeImage
}

func executionContainerForExperiment(experiment *gpuv1alpha1.CUDAExperiment, gpuCount int32) corev1.Container {
	return corev1.Container{
		Name:    "execution",
		Image:   experiment.Spec.Image,
		Command: experiment.Spec.Command,
		Args:    experiment.Spec.Arguments,
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				corev1.ResourceName("nvidia.com/gpu"): *resource.NewQuantity(int64(gpuCount), resource.DecimalSI),
			},
		},
	}
}

func workloadStagingInitContainerForExperiment(experiment *gpuv1alpha1.CUDAExperiment) corev1.Container {
	return corev1.Container{
		Name:    "stage-workload",
		Image:   experiment.Spec.Image,
		Command: []string{"/bin/sh", "-c", workloadStagingScript(workloadExecutablePath(experiment))},
		VolumeMounts: []corev1.VolumeMount{
			{
				Name:      sharedWorkloadVolumeName,
				MountPath: sharedWorkloadMountPath,
			},
		},
	}
}

func profilingRunnerForExperiment(experiment *gpuv1alpha1.CUDAExperiment, gpuCount int32, nsightComputeImage string) corev1.Container {
	return corev1.Container{
		Name:            "profiling-runner",
		Image:           nsightComputeImage,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         []string{"/scripts/profile.sh", sharedWorkloadMountPath + "/workload", profilingReportPath(experiment)},
		Args:            experiment.Spec.Arguments,
		Env: []corev1.EnvVar{
			{
				Name:  "KRATOS_EXPERIMENT_NAME",
				Value: experiment.Name,
			},
			{
				Name:  "KRATOS_EXPERIMENT_NAMESPACE",
				Value: experiment.Namespace,
			},
			{
				Name:  "KRATOS_PROFILE_SUMMARY_CONFIGMAP",
				Value: profileSummaryConfigMapName(experiment),
			},
			{
				Name:  "KRATOS_PROFILE_SUMMARY_KEY",
				Value: profileSummaryConfigMapKey,
			},
		},
		SecurityContext: &corev1.SecurityContext{
			Capabilities: &corev1.Capabilities{
				// SYS_ADMIN alone is not enough on kernels that gate the
				// NVIDIA driver's performance counters behind CAP_PERFMON
				// (split off from SYS_ADMIN since Linux 5.8): without it,
				// ncu fails with "a driver resource was unavailable" even
				// though RmProfilingAdminOnly admits this process.
				Add: []corev1.Capability{"SYS_ADMIN", "PERFMON"},
			},
		},
		VolumeMounts: []corev1.VolumeMount{
			{
				Name:      sharedWorkloadVolumeName,
				MountPath: sharedWorkloadMountPath,
			},
		},
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				corev1.ResourceName("nvidia.com/gpu"): *resource.NewQuantity(int64(gpuCount), resource.DecimalSI),
			},
		},
	}
}

func gpuCountForExperiment(experiment *gpuv1alpha1.CUDAExperiment) int32 {
	gpuCount := experiment.Spec.NumberOfGPUs
	if gpuCount < 1 {
		gpuCount = experiment.Spec.GPURequired
	}
	if gpuCount < 1 {
		return 1
	}
	return gpuCount
}

func labelsForExperiment(experiment *gpuv1alpha1.CUDAExperiment) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":       "kratos",
		"app.kubernetes.io/managed-by": "kratos-controller",
		"gpu.scheduler.io/experiment":  experiment.Name,
	}
}

func sharedWorkloadVolume() corev1.Volume {
	return corev1.Volume{
		Name: sharedWorkloadVolumeName,
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	}
}

func isJobComplete(job *batchv1.Job) bool {
	for _, condition := range job.Status.Conditions {
		if condition.Type == batchv1.JobComplete && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func isJobFailed(job *batchv1.Job) bool {
	for _, condition := range job.Status.Conditions {
		if condition.Type == batchv1.JobFailed && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func workloadExecutablePath(experiment *gpuv1alpha1.CUDAExperiment) string {
	if len(experiment.Spec.Command) > 0 && experiment.Spec.Command[0] != "" {
		return experiment.Spec.Command[0]
	}
	return defaultWorkloadExecutable
}

func workloadStagingScript(workloadPath string) string {
	return fmt.Sprintf(`set -eu
if [ ! -x %[1]s ]; then
  echo "Workload executable %[1]s is not executable; set spec.command[0] to the CUDA executable path for profiling" >&2
  exit 1
fi
cp %[1]s %[2]s/workload
chmod +x %[2]s/workload
echo "Staged workload executable for Nsight Compute profiling runner"
`, shellQuote(workloadPath), sharedWorkloadMountPath)
}

func shellQuote(value string) string {
	var quoted strings.Builder
	quoted.WriteByte('\'')
	for _, r := range value {
		if r == '\'' {
			quoted.WriteString("'\\''")
			continue
		}
		quoted.WriteRune(r)
	}
	quoted.WriteByte('\'')
	return quoted.String()
}

func profilingReportPath(experiment *gpuv1alpha1.CUDAExperiment) string {
	return sharedWorkloadMountPath + "/nsight-compute/" + experiment.Name
}

func runtimeClassNameForExperiment(experiment *gpuv1alpha1.CUDAExperiment) string {
	if experiment.Spec.RuntimeClassName != "" {
		return experiment.Spec.RuntimeClassName
	}
	return defaultRuntimeClassName
}

func ptrTo[T any](value T) *T {
	return &value
}
