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

package admissionpolicy

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sync"
	"testing"

	"github.com/evanphx/json-patch/v5"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

func TestAdmissionPolicy(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "NFD admission policy")
}

type testManager struct {
	manager.Manager
	mapper   meta.RESTMapper
	api      *objectStore
	recorder *record.FakeRecorder
	runnable manager.Runnable
}

func (m *testManager) GetRESTMapper() meta.RESTMapper                  { return m.mapper }
func (m *testManager) GetAPIReader() client.Reader                     { return m.api }
func (m *testManager) GetClient() client.Client                        { return m.api }
func (m *testManager) GetEventRecorderFor(string) record.EventRecorder { return m.recorder }
func (m *testManager) Add(r manager.Runnable) error {
	m.runnable = r
	return nil
}

type failingMapper struct{ meta.RESTMapper }

func (failingMapper) RESTMapping(schema.GroupKind, ...string) (*meta.RESTMapping, error) {
	return nil, errors.New("discovery failed")
}

// objectStore keeps the policy and binding so tests can apply the merge patch the operator sends.
type objectStore struct {
	client.Client
	mu      sync.Mutex
	items   map[string]client.Object
	writes  []string
	getErr  error
	patchFn func(obj client.Object) error
}

func newObjectStore() *objectStore {
	return &objectStore{items: map[string]client.Object{}}
}

func storeKey(kind, name string) string {
	return kind + "/" + name
}

func (s *objectStore) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	if s.getErr != nil {
		return s.getErr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := s.items[storeKey(obj.GetObjectKind().GroupVersionKind().Kind, key.Name)]
	if !ok {
		return apierrors.NewNotFound(schema.GroupResource{Group: admissionv1.GroupName, Resource: "validatingadmissionpolicies"}, key.Name)
	}
	reflect.ValueOf(obj).Elem().Set(reflect.ValueOf(stored.DeepCopyObject()).Elem())
	return nil
}

func (s *objectStore) Patch(_ context.Context, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
	Expect(obj.GetNamespace()).To(BeEmpty())
	patchOpts := (&client.PatchOptions{}).ApplyOptions(opts)
	Expect(patchOpts.FieldManager).To(Equal(fieldOwner))
	if s.patchFn != nil {
		if err := s.patchFn(obj); err != nil {
			return err
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	key := storeKey(obj.GetObjectKind().GroupVersionKind().Kind, obj.GetName())
	if p.Type() == types.ApplyPatchType {
		Expect(obj.GetResourceVersion()).To(BeEmpty())
		copied := obj.DeepCopyObject().(client.Object)
		copied.SetResourceVersion("1")
		s.items[key] = copied
		s.writes = append(s.writes, obj.GetObjectKind().GroupVersionKind().Kind)
		return nil
	}
	Expect(p.Type()).To(Equal(types.MergePatchType))
	stored, ok := s.items[key]
	Expect(ok).To(BeTrue())
	originalJSON, err := json.Marshal(stored)
	Expect(err).NotTo(HaveOccurred())
	patchBytes, err := p.Data(obj)
	Expect(err).NotTo(HaveOccurred())
	merged, err := jsonpatch.MergePatch(originalJSON, patchBytes)
	Expect(err).NotTo(HaveOccurred())
	updated := reflect.New(reflect.TypeOf(stored).Elem()).Interface().(client.Object)
	Expect(json.Unmarshal(merged, updated)).To(Succeed())
	updated.GetObjectKind().SetGroupVersionKind(obj.GetObjectKind().GroupVersionKind())
	s.items[key] = updated
	s.writes = append(s.writes, obj.GetObjectKind().GroupVersionKind().Kind)
	return nil
}

func (s *objectStore) Delete(_ context.Context, obj client.Object, _ ...client.DeleteOption) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.items, storeKey(obj.GetObjectKind().GroupVersionKind().Kind, obj.GetName()))
	return nil
}

func (s *objectStore) put(obj client.Object) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items[storeKey(obj.GetObjectKind().GroupVersionKind().Kind, obj.GetName())] = obj.DeepCopyObject().(client.Object)
}

var _ = Describe("Setup", func() {
	DescribeTable("warns and continues without installing the policy", func(kinds []string) {
		gv := admissionv1.SchemeGroupVersion
		mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{gv})
		for _, kind := range kinds {
			mapper.Add(gv.WithKind(kind), meta.RESTScopeRoot)
		}
		mgr := &testManager{mapper: mapper, recorder: record.NewFakeRecorder(1)}
		Expect(Setup(context.Background(), mgr, "openshift-nfd")).To(Succeed())
		Expect(mgr.runnable).NotTo(BeNil())
		Expect(mgr.recorder.Events).To(Receive(HavePrefix("Warning ValidatingAdmissionPolicyUnavailable Skipping nfd-nodefeaturerule-access")))
	},
		Entry("when both APIs are missing", []string{}),
		Entry("when only the policy API is served", []string{"ValidatingAdmissionPolicy"}),
		Entry("when only the binding API is served", []string{"ValidatingAdmissionPolicyBinding"}),
	)

	It("reports discovery errors", func() {
		mgr := &testManager{mapper: failingMapper{}, recorder: record.NewFakeRecorder(1)}
		Expect(Setup(context.Background(), mgr, "openshift-nfd")).To(MatchError(ContainSubstring("discovery failed")))
		Expect(mgr.runnable).To(BeNil())
		Expect(mgr.recorder.Events).NotTo(Receive())
	})
})

var _ = Describe("handlePolicy", func() {
	ctx := context.Background()
	var store *objectStore

	BeforeEach(func() {
		store = newObjectStore()
	})

	It("warns once, then installs the policy and binding when the APIs become available", func() {
		gv := admissionv1.SchemeGroupVersion
		mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{gv})
		mgr := &testManager{mapper: mapper, api: store, recorder: record.NewFakeRecorder(2)}
		r := &reconciler{mgr: mgr, operatorNamespace: "openshift-nfd"}
		Expect(r.reconcile(ctx)).To(Succeed())
		Expect(mgr.recorder.Events).To(Receive())
		Expect(r.reconcile(ctx)).To(Succeed())
		Expect(mgr.recorder.Events).NotTo(Receive())
		Expect(store.writes).To(BeEmpty())

		mapper.Add(gv.WithKind("ValidatingAdmissionPolicy"), meta.RESTScopeRoot)
		mapper.Add(gv.WithKind("ValidatingAdmissionPolicyBinding"), meta.RESTScopeRoot)
		Expect(r.reconcile(ctx)).To(Succeed())
		Expect(r.reconcile(ctx)).To(Succeed())
		Expect(mgr.recorder.Events).NotTo(Receive())
		Expect(store.writes).To(Equal([]string{"ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding"}))

		policy := &admissionv1.ValidatingAdmissionPolicy{}
		policy.SetGroupVersionKind(gv.WithKind("ValidatingAdmissionPolicy"))
		Expect(store.Get(ctx, client.ObjectKey{Name: policyName}, policy)).To(Succeed())
		Expect(policy.GetLabels()).To(HaveKeyWithValue(managedByLabel, fieldOwner))
		Expect(policy.Spec.FailurePolicy).To(HaveValue(Equal(admissionv1.Fail)))
		Expect(policy.Spec.MatchConstraints.ResourceRules).To(HaveLen(1))
		rule := policy.Spec.MatchConstraints.ResourceRules[0]
		Expect(rule.APIGroups).To(ConsistOf("nfd.openshift.io", "nfd.k8s-sigs.io"))
		Expect(rule.APIVersions).To(ConsistOf("*"))
		Expect(rule.Resources).To(ConsistOf("nodefeaturerules"))
		Expect(rule.Operations).To(ConsistOf(admissionv1.Create, admissionv1.Update))
		Expect(rule.Scope).To(HaveValue(Equal(admissionv1.NamespacedScope)))
		Expect(policy.Spec.Validations).To(HaveLen(1))
		Expect(policy.Spec.Validations[0].Reason).To(HaveValue(Equal(metav1.StatusReasonForbidden)))
		Expect(policy.Spec.Validations[0].Message).To(Equal(validationMessage))
		Expect(policy.Spec.Validations[0].Expression).To(Equal("request.namespace == 'openshift-nfd' || authorizer.group('').resource('namespaces').name(request.namespace).check('manage-nfd-nodefeaturerules').allowed()"))

		binding := &admissionv1.ValidatingAdmissionPolicyBinding{}
		binding.SetGroupVersionKind(gv.WithKind("ValidatingAdmissionPolicyBinding"))
		Expect(store.Get(ctx, client.ObjectKey{Name: policyName}, binding)).To(Succeed())
		Expect(binding.Spec.PolicyName).To(Equal(policyName))
		Expect(binding.Spec.ValidationActions).To(ConsistOf(admissionv1.Deny, admissionv1.Audit))

		Expect(store.Delete(ctx, binding)).To(Succeed())
		Expect(handlePolicy(ctx, store, store)).To(Succeed())
		Expect(store.Get(ctx, client.ObjectKey{Name: policyName}, binding)).To(Succeed())
	})

	It("adopts customer objects in place and restores coverage of all namespaces", func() {
		gv := admissionv1.SchemeGroupVersion
		policy := &admissionv1.ValidatingAdmissionPolicy{
			TypeMeta: metav1.TypeMeta{APIVersion: gv.String(), Kind: "ValidatingAdmissionPolicy"},
			ObjectMeta: metav1.ObjectMeta{
				Name:            policyName,
				UID:             "original-policy",
				ResourceVersion: "1",
				Labels:          map[string]string{"team": "platform"},
			},
			Spec: admissionv1.ValidatingAdmissionPolicySpec{
				MatchConditions: []admissionv1.MatchCondition{{Name: "disabled", Expression: "false"}},
			},
		}
		store.put(policy)

		binding := &admissionv1.ValidatingAdmissionPolicyBinding{
			TypeMeta: metav1.TypeMeta{APIVersion: gv.String(), Kind: "ValidatingAdmissionPolicyBinding"},
			ObjectMeta: metav1.ObjectMeta{
				Name:            policyName,
				UID:             "original-binding",
				ResourceVersion: "1",
				Annotations:     map[string]string{"note": "keep"},
			},
			Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
				PolicyName:        policyName,
				ValidationActions: []admissionv1.ValidationAction{admissionv1.Warn, admissionv1.Audit},
				MatchResources: &admissionv1.MatchResources{
					NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "one"}},
				},
			},
		}
		store.put(binding)

		Expect(handlePolicy(ctx, store, store)).To(Succeed())

		Expect(store.Get(ctx, client.ObjectKey{Name: policyName}, policy)).To(Succeed())
		Expect(policy.GetUID()).To(Equal(types.UID("original-policy")))
		Expect(policy.GetLabels()).To(HaveKeyWithValue("team", "platform"))
		Expect(policy.GetLabels()).To(HaveKeyWithValue(managedByLabel, fieldOwner))
		Expect(policy.Spec.MatchConditions).To(BeEmpty())
		Expect(policy.Spec.Validations).To(HaveLen(1))

		Expect(store.Get(ctx, client.ObjectKey{Name: policyName}, binding)).To(Succeed())
		Expect(binding.GetUID()).To(Equal(types.UID("original-binding")))
		Expect(binding.GetAnnotations()).To(HaveKeyWithValue("note", "keep"))
		Expect(binding.Spec.MatchResources).To(BeNil())
		Expect(binding.Spec.ValidationActions).To(ConsistOf(admissionv1.Deny, admissionv1.Audit))
	})

	It("propagates read errors without trying to create either object", func() {
		store.getErr = errors.New("read failed")
		Expect(handlePolicy(ctx, store, store)).To(MatchError(ContainSubstring("read failed")))
		Expect(store.writes).To(BeEmpty())
	})

	It("does not bind a policy that failed to install", func() {
		store.patchFn = func(obj client.Object) error {
			Expect(obj.GetObjectKind().GroupVersionKind().Kind).To(Equal("ValidatingAdmissionPolicy"))
			return errors.New("write failed")
		}
		Expect(handlePolicy(ctx, store, store)).To(MatchError(ContainSubstring("write failed")))
		Expect(store.writes).To(BeEmpty())
	})
})
