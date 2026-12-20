/*
Copyright 2024 The Kubernetes Authors.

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

package new_controllers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	securityv1 "github.com/openshift/api/security/v1"
	nfdv1 "github.com/openshift/cluster-nfd-operator/api/v1"
	"github.com/openshift/cluster-nfd-operator/internal/configmap"
	"github.com/openshift/cluster-nfd-operator/internal/daemonset"
	"github.com/openshift/cluster-nfd-operator/internal/deployment"
	"github.com/openshift/cluster-nfd-operator/internal/job"
	"github.com/openshift/cluster-nfd-operator/internal/networkpolicy"
	"github.com/openshift/cluster-nfd-operator/internal/scc"
	"github.com/openshift/cluster-nfd-operator/internal/status"
)

const finalizerLabel = "nfd-finalizer"

// NodeFeatureDiscoveryReconciler reconciles a NodeFeatureDiscovery object
type nodeFeatureDiscoveryReconciler struct {
	helper nodeFeatureDiscoveryHelperAPI
}

func NewNodeFeatureDiscoveryReconciler(client client.Client, deploymentAPI deployment.DeploymentAPI, daemonsetAPI daemonset.DaemonsetAPI,
	configmapAPI configmap.ConfigMapAPI, jobAPI job.JobAPI, sccAPI scc.SccAPI, networkPolicyAPI networkpolicy.NetworkPolicyAPI,
	statusAPI status.StatusAPI, scheme *runtime.Scheme, recorder record.EventRecorder) *nodeFeatureDiscoveryReconciler {
	helper := newNodeFeatureDiscoveryHelperAPI(client, deploymentAPI, daemonsetAPI, configmapAPI, jobAPI, sccAPI, networkPolicyAPI, statusAPI, scheme, recorder)
	return &nodeFeatureDiscoveryReconciler{
		helper: helper,
	}
}

// SetupWithManager sets up the controller with a specified manager responsible for
// initializing shared dependencies (like caches and clients)
func (r *nodeFeatureDiscoveryReconciler) SetupWithManager(mgr ctrl.Manager) error {
	p := getPredicates()

	// watch for all events on NodeFeatureDiscovery and for
	// update and delete events for the resource created by operator
	return ctrl.NewControllerManagedBy(mgr).
		For(&nfdv1.NodeFeatureDiscovery{}).
		Owns(&appsv1.Deployment{}, builder.WithPredicates(p)).
		Owns(&appsv1.DaemonSet{}, builder.WithPredicates(p)).
		Owns(&corev1.ConfigMap{}, builder.WithPredicates(p)).
		Owns(&batchv1.Job{}, builder.WithPredicates(p)).
		Owns(&networkingv1.NetworkPolicy{}, builder.WithPredicates(p)).
		Complete(reconcile.AsReconciler[*nfdv1.NodeFeatureDiscovery](mgr.GetClient(), r))
}

func getPredicates() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return isControlledByNFD(e.ObjectNew)
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return isControlledByNFD(e.Object)
		},
	}
}

func isControlledByNFD(obj client.Object) bool {
	controller := metav1.GetControllerOf(obj)
	if controller == nil {
		return false
	}
	nfdKind := reflect.TypeOf(nfdv1.NodeFeatureDiscovery{}).Name()
	return controller.Kind == nfdKind
}

func getOperandImage(nfdInstance *nfdv1.NodeFeatureDiscovery) string {
	if nfdInstance.Spec.Operand.Image == "" {
		return os.Getenv("NODE_FEATURE_DISCOVERY_IMAGE")
	}
	return nfdInstance.Spec.Operand.Image
}

// +kubebuilder:rbac:groups=apps,resources=daemonsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core,resources=configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=nfd.k8s-sigs.io,resources=nodefeaturerules,verbs=get;list;watch
// +kubebuilder:rbac:groups=nfd.kubernetes.io,resources=nodefeaturediscoveries,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=nfd.kubernetes.io,resources=nodefeaturediscoveries/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=nfd.kubernetes.io,resources=nodefeaturediscoveries/finalizers,verbs=update
// +kubebuilder:rbac:groups=security.openshift.io,resources=securitycontextconstraints,verbs=get;list;watch;create;update;patch;delete

// Reconcile moves the current state of the cluster closer to the desired state.
// It creates/pataches the NFD components ( master, worker, topology, prune, GC) in accordance with
// NFD CR Spec. In addition, it also updates the Status of the NFD CR
func (r *nodeFeatureDiscoveryReconciler) Reconcile(ctx context.Context, nfdInstance *nfdv1.NodeFeatureDiscovery) (ctrl.Result, error) {
	res := ctrl.Result{}
	logger := ctrl.LoggerFrom(ctx).WithValues("instance namespace", nfdInstance.Namespace, "instance name", nfdInstance.Name)
	operandImage := getOperandImage(nfdInstance)

	if nfdInstance.DeletionTimestamp != nil {
		// NFD CR is being deleted
		err := r.helper.finalizeComponents(ctx, nfdInstance)
		if err != nil {
			return res, fmt.Errorf("failed to finalize components for %s/%s: %w", nfdInstance.Namespace, nfdInstance.Name, err)
		}
		done, err := r.helper.handlePrune(ctx, nfdInstance, operandImage)
		if err != nil {
			return res, fmt.Errorf("failed to handle pruning for %s/%s: %w", nfdInstance.Namespace, nfdInstance.Name, err)
		}
		if !done {
			// reconcile will be called again when prune job has been completed
			return res, nil
		}
		return res, r.helper.removeFinalizer(ctx, nfdInstance)
	}

	// setting the topology flag to false, in order to skip the generation of Topology deployment
	// this code can be removed once it is decided that NFD should be responsible for topology deployment
	nfdInstance.Spec.TopologyUpdater = false

	// If the finalizer doesn't exist, add it.
	if !r.helper.hasFinalizer(nfdInstance) {
		return res, r.helper.setFinalizer(ctx, nfdInstance)
	}

	errs := make([]error, 0, 10)

	logger.Info("reconciling SCCs")
	err := r.helper.handleSCCs(ctx, nfdInstance)
	errs = append(errs, err)

	logger.Info("reconciling master component")
	err = r.helper.handleMaster(ctx, nfdInstance, operandImage)
	errs = append(errs, err)

	logger.Info("reconciling worker component")
	err = r.helper.handleWorker(ctx, nfdInstance, operandImage)
	errs = append(errs, err)

	logger.Info("reconciling topology components")
	err = r.helper.handleTopology(ctx, nfdInstance, operandImage)
	errs = append(errs, err)

	logger.Info("reconciling garbage collector")
	err = r.helper.handleGC(ctx, nfdInstance, operandImage)
	errs = append(errs, err)

	logger.Info("reconciling network policies")
	err = r.helper.handleNetworkPolicies(ctx, nfdInstance)
	errs = append(errs, err)

	logger.Info("reconciling NFD status")
	err = r.helper.handleStatus(ctx, nfdInstance)
	errs = append(errs, err)
	return res, errors.Join(errs...)
}

//go:generate mockgen -source=nodefeaturediscovery_reconciler.go -package=new_controllers -destination=mock_nodefeaturediscovery_reconciler.go nodeFeatureDiscoveryHelperAPI

type nodeFeatureDiscoveryHelperAPI interface {
	finalizeComponents(ctx context.Context, nfdInstance *nfdv1.NodeFeatureDiscovery) error
	hasFinalizer(nfdInstance *nfdv1.NodeFeatureDiscovery) bool
	setFinalizer(ctx context.Context, instance *nfdv1.NodeFeatureDiscovery) error
	removeFinalizer(ctx context.Context, instance *nfdv1.NodeFeatureDiscovery) error
	handleSCCs(ctx context.Context, nfdInstance *nfdv1.NodeFeatureDiscovery) error
	handleMaster(ctx context.Context, nfdInstance *nfdv1.NodeFeatureDiscovery, operandImage string) error
	handleWorker(ctx context.Context, nfdInstance *nfdv1.NodeFeatureDiscovery, operandImage string) error
	handleTopology(ctx context.Context, nfdInstance *nfdv1.NodeFeatureDiscovery, operandImage string) error
	handleGC(ctx context.Context, nfdInstance *nfdv1.NodeFeatureDiscovery, operandImage string) error
	handleNetworkPolicies(ctx context.Context, nfdInstance *nfdv1.NodeFeatureDiscovery) error
	handlePrune(ctx context.Context, nfdInstance *nfdv1.NodeFeatureDiscovery, operandImage string) (bool, error)
	handleStatus(ctx context.Context, nfdInstance *nfdv1.NodeFeatureDiscovery) error
}

type nodeFeatureDiscoveryHelper struct {
	client           client.Client
	deploymentAPI    deployment.DeploymentAPI
	daemonsetAPI     daemonset.DaemonsetAPI
	configmapAPI     configmap.ConfigMapAPI
	jobAPI           job.JobAPI
	sccAPI           scc.SccAPI
	networkPolicyAPI networkpolicy.NetworkPolicyAPI
	statusAPI        status.StatusAPI
	scheme           *runtime.Scheme
	recorder         record.EventRecorder
}

func newNodeFeatureDiscoveryHelperAPI(client client.Client, deploymentAPI deployment.DeploymentAPI, daemonsetAPI daemonset.DaemonsetAPI,
	configmapAPI configmap.ConfigMapAPI, jobAPI job.JobAPI, sccAPI scc.SccAPI, networkPolicyAPI networkpolicy.NetworkPolicyAPI,
	statusAPI status.StatusAPI, scheme *runtime.Scheme, recorder record.EventRecorder) nodeFeatureDiscoveryHelperAPI {
	return &nodeFeatureDiscoveryHelper{
		client:           client,
		deploymentAPI:    deploymentAPI,
		daemonsetAPI:     daemonsetAPI,
		configmapAPI:     configmapAPI,
		jobAPI:           jobAPI,
		sccAPI:           sccAPI,
		networkPolicyAPI: networkPolicyAPI,
		statusAPI:        statusAPI,
		scheme:           scheme,
		recorder:         recorder,
	}
}

func (nfdh *nodeFeatureDiscoveryHelper) finalizeComponents(ctx context.Context, nfdInstance *nfdv1.NodeFeatureDiscovery) error {
	err := nfdh.daemonsetAPI.DeleteDaemonSet(ctx, nfdInstance.Namespace, "nfd-worker")
	if err != nil {
		return fmt.Errorf("failed to delete worker daemonset: %w", err)
	}

	err = nfdh.configmapAPI.DeleteConfigMap(ctx, nfdInstance.Namespace, "nfd-worker")
	if err != nil {
		return fmt.Errorf("failed to delete worker config map: %w", err)
	}

	if nfdInstance.Spec.TopologyUpdater {
		err = nfdh.daemonsetAPI.DeleteDaemonSet(ctx, nfdInstance.Namespace, "nfd-topology-updater")
		if err != nil {
			return fmt.Errorf("failed to delete topology-updater daemonset: %w", err)
		}
	}
	err = nfdh.deploymentAPI.DeleteDeployment(ctx, nfdInstance.Namespace, "nfd-master")
	if err != nil {
		return fmt.Errorf("failed to delete master deployment: %w", err)
	}

	err = nfdh.configmapAPI.DeleteConfigMap(ctx, nfdInstance.Namespace, "nfd-master")
	if err != nil {
		return fmt.Errorf("failed to delete master config map: %w", err)
	}

	err = nfdh.deploymentAPI.DeleteDeployment(ctx, nfdInstance.Namespace, "nfd-gc")
	if err != nil {
		return fmt.Errorf("failed to delete nfd-gc deployment: %w", err)
	}

	for _, name := range []string{"nfd-master", "nfd-worker", "nfd-gc"} {
		err = nfdh.networkPolicyAPI.DeleteNetworkPolicy(ctx, nfdInstance.Namespace, name)
		if err != nil {
			return fmt.Errorf("failed to delete %s NetworkPolicy: %w", name, err)
		}
	}

	err = nfdh.sccAPI.DeleteSCC(ctx, "nfd-worker")
	if err != nil {
		return fmt.Errorf("failed to delete nfd-worker scc: %w", err)
	}

	return nfdh.sccAPI.DeleteSCC(ctx, "nfd-topology-updater")
}

func (nfdh *nodeFeatureDiscoveryHelper) hasFinalizer(nfdInstance *nfdv1.NodeFeatureDiscovery) bool {
	return controllerutil.ContainsFinalizer(nfdInstance, finalizerLabel)
}

func (nfdh *nodeFeatureDiscoveryHelper) setFinalizer(ctx context.Context, instance *nfdv1.NodeFeatureDiscovery) error {
	instance.Finalizers = append(instance.Finalizers, finalizerLabel)
	return nfdh.client.Update(ctx, instance)
}

func (nfdh *nodeFeatureDiscoveryHelper) removeFinalizer(ctx context.Context, instance *nfdv1.NodeFeatureDiscovery) error {
	updated := controllerutil.RemoveFinalizer(instance, finalizerLabel)
	if updated {
		return nfdh.client.Update(ctx, instance)
	}
	return nil
}

func (nfdh *nodeFeatureDiscoveryHelper) handleSCCs(ctx context.Context, nfdInstance *nfdv1.NodeFeatureDiscovery) error {
	logger := ctrl.LoggerFrom(ctx)

	workerSCC := securityv1.SecurityContextConstraints{
		ObjectMeta: metav1.ObjectMeta{Name: "nfd-worker"},
	}

	workerRes, err := controllerutil.CreateOrPatch(ctx, nfdh.client, &workerSCC, func() error {
		return nfdh.sccAPI.SetWorkerSCCAsDesired(ctx, nfdInstance, &workerSCC)
	})
	if err != nil {
		return fmt.Errorf("failed to reconcile nfd-worker SCC: %w", err)
	}
	logger.Info("reconciled nfd-worker SCC", "result", workerRes)

	topologySCC := securityv1.SecurityContextConstraints{
		ObjectMeta: metav1.ObjectMeta{Name: "nfd-topology-updater"},
	}

	topologyRes, err := controllerutil.CreateOrPatch(ctx, nfdh.client, &topologySCC, func() error {
		return nfdh.sccAPI.SetTopologySCCAsDesired(ctx, nfdInstance, &topologySCC)
	})
	if err != nil {
		return fmt.Errorf("failed to reconcile nfd-topology-updater SCC: %w", err)
	}

	logger.Info("reconciled nfd-topology-updater SCC", "result", topologyRes)

	return nil
}

func (nfdh *nodeFeatureDiscoveryHelper) handleMaster(ctx context.Context, nfdInstance *nfdv1.NodeFeatureDiscovery, operandImage string) error {
	logger := ctrl.LoggerFrom(ctx)

	masterCM := corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "nfd-master", Namespace: nfdInstance.Namespace},
	}
	cmRes, err := controllerutil.CreateOrPatch(ctx, nfdh.client, &masterCM, func() error {
		return nfdh.configmapAPI.SetMasterConfigMapAsDesired(ctx, nfdInstance, &masterCM)
	})
	if err != nil {
		return fmt.Errorf("failed to reconcile master configmap %s/%s: %w", nfdInstance.Namespace, nfdInstance.Name, err)
	}
	logger.Info("reconciled master ConfigMap", "namespace", nfdInstance.Namespace, "name", nfdInstance.Name, "result", cmRes)

	masterDep := appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "nfd-master", Namespace: nfdInstance.Namespace},
	}
	opRes, err := controllerutil.CreateOrPatch(ctx, nfdh.client, &masterDep, func() error {
		return nfdh.deploymentAPI.SetMasterDeploymentAsDesired(nfdInstance, &masterDep, operandImage)
	})

	if err != nil {
		return fmt.Errorf("failed to reconcile master deployment %s/%s: %w", nfdInstance.Namespace, nfdInstance.Name, err)
	}
	logger.Info("reconciled master deployment", "namespace", nfdInstance.Namespace, "name", nfdInstance.Name, "result", opRes)
	return nil
}

func (nfdh *nodeFeatureDiscoveryHelper) handleWorker(ctx context.Context, nfdInstance *nfdv1.NodeFeatureDiscovery, operandImage string) error {
	logger := ctrl.LoggerFrom(ctx)

	workerCM := corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "nfd-worker", Namespace: nfdInstance.Namespace},
	}
	cmRes, err := controllerutil.CreateOrPatch(ctx, nfdh.client, &workerCM, func() error {
		return nfdh.configmapAPI.SetWorkerConfigMapAsDesired(ctx, nfdInstance, &workerCM)
	})
	if err != nil {
		return fmt.Errorf("failed to reconcile worker configmap %s/%s: %w", nfdInstance.Namespace, nfdInstance.Name, err)
	}
	logger.Info("reconciled worker ConfigMap", "namespace", nfdInstance.Namespace, "name", nfdInstance.Name, "result", cmRes)

	workerDS := appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: "nfd-worker", Namespace: nfdInstance.Namespace},
	}
	opRes, err := controllerutil.CreateOrPatch(ctx, nfdh.client, &workerDS, func() error {
		return nfdh.daemonsetAPI.SetWorkerDaemonsetAsDesired(ctx, nfdInstance, &workerDS, operandImage)
	})
	if err != nil {
		return fmt.Errorf("failed to reconcile worker DaemonSet %s/%s: %w", nfdInstance.Namespace, nfdInstance.Name, err)
	}

	logger.Info("reconciled worker DaemonSet", "namespace", nfdInstance.Namespace, "name", nfdInstance.Name, "result", opRes)

	return nil
}

func (nfdh *nodeFeatureDiscoveryHelper) handleTopology(ctx context.Context, nfdInstance *nfdv1.NodeFeatureDiscovery, operandImage string) error {

	if !nfdInstance.Spec.TopologyUpdater {
		return nil
	}
	topologyDS := appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: "nfd-topology-updater", Namespace: nfdInstance.Namespace},
	}
	opRes, err := controllerutil.CreateOrPatch(ctx, nfdh.client, &topologyDS, func() error {
		return nfdh.daemonsetAPI.SetTopologyDaemonsetAsDesired(ctx, nfdInstance, &topologyDS, operandImage)
	})

	if err != nil {
		return fmt.Errorf("failed to reconcile topology daemonset %s/%s: %w", nfdInstance.Namespace, nfdInstance.Name, err)
	}
	ctrl.LoggerFrom(ctx).Info("reconciled topoplogy daemonset", "namespace", nfdInstance.Namespace, "name", nfdInstance.Name, "result", opRes)
	return nil
}

func (nfdh *nodeFeatureDiscoveryHelper) handleNetworkPolicies(ctx context.Context, nfdInstance *nfdv1.NodeFeatureDiscovery) error {
	logger := ctrl.LoggerFrom(ctx)

	masterNP := networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "nfd-master", Namespace: nfdInstance.Namespace},
	}
	masterRes, err := controllerutil.CreateOrPatch(ctx, nfdh.client, &masterNP, func() error {
		return nfdh.networkPolicyAPI.SetMasterNetworkPolicyAsDesired(nfdInstance, &masterNP)
	})
	if err != nil {
		return fmt.Errorf("failed to reconcile nfd-master NetworkPolicy %s/%s: %w", nfdInstance.Namespace, nfdInstance.Name, err)
	}
	logger.Info("reconciled nfd-master NetworkPolicy", "namespace", nfdInstance.Namespace, "result", masterRes)

	workerNP := networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "nfd-worker", Namespace: nfdInstance.Namespace},
	}
	workerRes, err := controllerutil.CreateOrPatch(ctx, nfdh.client, &workerNP, func() error {
		return nfdh.networkPolicyAPI.SetWorkerNetworkPolicyAsDesired(nfdInstance, &workerNP)
	})
	if err != nil {
		return fmt.Errorf("failed to reconcile nfd-worker NetworkPolicy %s/%s: %w", nfdInstance.Namespace, nfdInstance.Name, err)
	}
	logger.Info("reconciled nfd-worker NetworkPolicy", "namespace", nfdInstance.Namespace, "result", workerRes)

	gcNP := networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "nfd-gc", Namespace: nfdInstance.Namespace},
	}
	gcRes, err := controllerutil.CreateOrPatch(ctx, nfdh.client, &gcNP, func() error {
		return nfdh.networkPolicyAPI.SetGCNetworkPolicyAsDesired(nfdInstance, &gcNP)
	})
	if err != nil {
		return fmt.Errorf("failed to reconcile nfd-gc NetworkPolicy %s/%s: %w", nfdInstance.Namespace, nfdInstance.Name, err)
	}
	logger.Info("reconciled nfd-gc NetworkPolicy", "namespace", nfdInstance.Namespace, "result", gcRes)

	return nil
}

func (nfdh *nodeFeatureDiscoveryHelper) handleGC(ctx context.Context, nfdInstance *nfdv1.NodeFeatureDiscovery, operandImage string) error {
	gcDep := appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "nfd-gc", Namespace: nfdInstance.Namespace},
	}
	opRes, err := controllerutil.CreateOrPatch(ctx, nfdh.client, &gcDep, func() error {
		return nfdh.deploymentAPI.SetGCDeploymentAsDesired(nfdInstance, &gcDep, operandImage)
	})

	if err != nil {
		return fmt.Errorf("failed to reconcile nfd-gc deployment %s/%s: %w", nfdInstance.Namespace, nfdInstance.Name, err)
	}
	ctrl.LoggerFrom(ctx).Info("reconciled nfd-gc deployment", "namespace", nfdInstance.Namespace, "name", nfdInstance.Name, "result", opRes)
	return nil
}

func (nfdh *nodeFeatureDiscoveryHelper) handlePrune(ctx context.Context, nfdInstance *nfdv1.NodeFeatureDiscovery, operandImage string) (bool, error) {
	if !nfdInstance.Spec.PruneOnDelete {
		return true, nil
	}

	pruneJob, err := nfdh.jobAPI.GetJob(ctx, nfdInstance.Namespace, "nfd-prune")
	if err != nil {
		if k8serrors.IsNotFound(err) {
			err = nfdh.jobAPI.CreatePruneJob(ctx, nfdInstance, operandImage)
			if err != nil {
				return false, fmt.Errorf("failed to create nfd-prune job: %w", err)
			}
			return false, nil
		}
		return false, fmt.Errorf("failed to get nfd-prune job: %w", err)
	}

	var returnErr error
	done := false
	if pruneJob.Status.Succeeded > 0 {
		done = true
	}
	if pruneJob.Status.Failed > 0 {
		returnErr = fmt.Errorf("prune job's pod has failed")
	}

	// no need to explicitly delete Prune job,
	// it will be deleted by K8S scheduler once NFD CR is deleted from etcd
	return done, returnErr
}

func (nfdh *nodeFeatureDiscoveryHelper) handleStatus(ctx context.Context, nfdInstance *nfdv1.NodeFeatureDiscovery) error {
	conditions := nfdh.statusAPI.GetConditions(ctx, nfdInstance)
	if nfdh.statusAPI.AreConditionsEqual(nfdInstance.Status.Conditions, conditions) {
		return nil
	}
	oldConditions := nfdInstance.Status.Conditions
	unmodifiedCR := nfdInstance.DeepCopy()
	nfdInstance.Status.Conditions = conditions
	if err := nfdh.client.Status().Patch(ctx, nfdInstance, client.MergeFrom(unmodifiedCR)); err != nil {
		return err
	}
	// Only emit the event once the new conditions have actually persisted, so a failed/retried
	// patch can't cause the event to fire without a corresponding status update (or fire twice).
	nfdh.recordOperandImagePinnedEvent(nfdInstance, oldConditions, conditions)
	return nil
}

// recordOperandImagePinnedEvent emits a Warning event the first time spec.operand.image becomes
// pinned, so it shows up in `oc get events -n <namespace>` without needing to inspect
// status.conditions directly. It only fires on the False->True transition (not every reconcile).
func (nfdh *nodeFeatureDiscoveryHelper) recordOperandImagePinnedEvent(nfdInstance *nfdv1.NodeFeatureDiscovery, oldConditions, newConditions []metav1.Condition) {
	if nfdh.recorder == nil {
		return
	}
	newCond := meta.FindStatusCondition(newConditions, status.ConditionOperandImagePinned)
	if newCond == nil || newCond.Status != metav1.ConditionTrue {
		return
	}
	if oldCond := meta.FindStatusCondition(oldConditions, status.ConditionOperandImagePinned); oldCond != nil && oldCond.Status == metav1.ConditionTrue {
		return
	}
	nfdh.recorder.Event(nfdInstance, corev1.EventTypeWarning, newCond.Reason, newCond.Message)
}
