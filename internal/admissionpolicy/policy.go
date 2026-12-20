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

// Package admissionpolicy manages the NodeFeatureRule access policy
// (admissionregistration.k8s.io/v1 ValidatingAdmissionPolicy).
package admissionpolicy

import (
	"context"
	"fmt"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

const (
	// policyName matches the customer-installed NodeFeatureRule access policy.
	policyName               = "nfd-nodefeaturerule-access"
	fieldOwner               = "nfd-operator"
	managedByLabel           = "app.kubernetes.io/managed-by"
	operatorDeploymentName   = "nfd-controller-manager"
	namespaceVerb            = "manage-nfd-nodefeaturerules"
	operatorProjectNamespace = "openshift-nfd"
	validationMessage        = "Managing a NodeFeatureRule requires manage-nfd-nodefeaturerules on this namespace."
)

type reconciler struct {
	mgr               manager.Manager
	operatorNamespace string
	warned            bool
}

func apisAvailable(mapper meta.RESTMapper) (bool, error) {
	for _, kind := range []string{"ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding"} {
		gvk := admissionv1.SchemeGroupVersion.WithKind(kind)
		if _, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
			if meta.IsNoMatchError(err) {
				return false, nil
			}
			return false, fmt.Errorf("discover %s: %w", kind, err)
		}
	}
	return true, nil
}

// Setup installs protection before the controllers start. The leader also
// repairs deletions and drift without needing list/watch on cluster-wide policies.
func Setup(ctx context.Context, mgr manager.Manager, operatorNamespace string) error {
	r := &reconciler{mgr: mgr, operatorNamespace: operatorNamespace}
	if err := r.reconcile(ctx); err != nil {
		return err
	}
	return mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				if err := r.reconcile(ctx); err != nil {
					log.FromContext(ctx).Error(err, "Failed to reconcile NodeFeatureRule access policy")
				}
			}
		}
	}))
}

func (r *reconciler) reconcile(ctx context.Context) error {
	supported, err := apisAvailable(r.mgr.GetRESTMapper())
	if err != nil {
		return err
	}
	if supported {
		r.warned = false
		return handlePolicy(ctx, r.mgr.GetAPIReader(), r.mgr.GetClient())
	}

	// Keep checking for a cluster upgrade without emitting a warning every minute.
	if !r.warned {
		const message = "Skipping " + policyName + " because the cluster does not serve both " +
			"ValidatingAdmissionPolicy and ValidatingAdmissionPolicyBinding in admissionregistration.k8s.io/v1. " +
			"NFD will not enforce the additional namespace permission for NodeFeatureRule writes."
		klog.Warning(message)
		deployment := &corev1.ObjectReference{
			APIVersion: "apps/v1",
			Kind:       "Deployment",
			Namespace:  r.operatorNamespace,
			Name:       operatorDeploymentName,
		}
		r.mgr.GetEventRecorderFor("nfd").Event(deployment, corev1.EventTypeWarning, "ValidatingAdmissionPolicyUnavailable", message)
		r.warned = true
	}
	return nil
}

func handlePolicy(ctx context.Context, reader client.Reader, writer client.Writer) error {
	policy := &admissionv1.ValidatingAdmissionPolicy{
		TypeMeta: metav1.TypeMeta{APIVersion: admissionv1.SchemeGroupVersion.String(), Kind: "ValidatingAdmissionPolicy"},
	}
	if err := handle(ctx, reader, writer, policy, func() {
		policy.Spec = policySpec()
	}); err != nil {
		return fmt.Errorf("handle ValidatingAdmissionPolicy %s: %w", policyName, err)
	}

	binding := &admissionv1.ValidatingAdmissionPolicyBinding{
		TypeMeta: metav1.TypeMeta{APIVersion: admissionv1.SchemeGroupVersion.String(), Kind: "ValidatingAdmissionPolicyBinding"},
	}
	if err := handle(ctx, reader, writer, binding, func() {
		binding.Spec = admissionv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        policyName,
			ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny, admissionv1.Audit},
		}
	}); err != nil {
		return fmt.Errorf("handle ValidatingAdmissionPolicyBinding %s: %w", policyName, err)
	}
	return nil
}

func policySpec() admissionv1.ValidatingAdmissionPolicySpec {
	return admissionv1.ValidatingAdmissionPolicySpec{
		FailurePolicy: ptr.To(admissionv1.Fail),
		// Include API defaults so a second reconciliation is a no-op.
		MatchConstraints: &admissionv1.MatchResources{
			MatchPolicy:       ptr.To(admissionv1.Equivalent),
			NamespaceSelector: &metav1.LabelSelector{},
			ObjectSelector:    &metav1.LabelSelector{},
			ResourceRules: []admissionv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionv1.RuleWithOperations{
					Operations: []admissionv1.OperationType{admissionv1.Create, admissionv1.Update},
					Rule: admissionv1.Rule{
						APIGroups:   []string{"nfd.openshift.io", "nfd.k8s-sigs.io"},
						APIVersions: []string{"*"},
						Resources:   []string{"nodefeaturerules"},
						Scope:       ptr.To(admissionv1.NamespacedScope),
					},
				},
			}},
		},
		Validations: []admissionv1.Validation{{
			// openshift-nfd is left to ordinary RBAC. Every other namespace requires the custom verb.
			Expression: fmt.Sprintf("request.namespace == '%s' || authorizer.group('').resource('namespaces').name(request.namespace).check('%s').allowed()", operatorProjectNamespace, namespaceVerb),
			Message:    validationMessage,
			Reason:     ptr.To(metav1.StatusReasonForbidden),
		}},
	}
}

func handle(ctx context.Context, reader client.Reader, writer client.Writer, obj client.Object, setSpec func()) error {
	gvk := obj.GetObjectKind().GroupVersionKind()
	err := reader.Get(ctx, client.ObjectKey{Name: policyName}, obj)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	before := obj.DeepCopyObject().(client.Object)
	obj.GetObjectKind().SetGroupVersionKind(gvk)
	obj.SetName(policyName)
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[managedByLabel] = fieldOwner
	obj.SetLabels(labels)
	setSpec()

	if apierrors.IsNotFound(err) {
		// A named apply allows RBAC to restrict creation to this one object.
		return writer.Patch(ctx, obj, client.Apply, client.FieldOwner(fieldOwner))
	}
	if equality.Semantic.DeepEqual(before, obj) {
		return nil
	}
	// Replace a Warn binding's actions in place. Applying a set would merge
	// Warn with Deny, which Kubernetes rejects. Keep unrelated metadata.
	patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
	return writer.Patch(ctx, obj, patch, client.FieldOwner(fieldOwner))
}
