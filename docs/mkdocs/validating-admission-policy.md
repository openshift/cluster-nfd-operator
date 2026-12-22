# NodeFeatureRule ValidatingAdmissionPolicy

The operator installs and maintains a `ValidatingAdmissionPolicy` named `nfd-nodefeaturerule-access`. Creating or updating a namespaced `NodeFeatureRule` in `openshift-nfd` is allowed for any subject who already has RBAC to create or update that object. In every other namespace, the caller must have the custom verb `manage-nfd-nodefeaturerules` on that namespace.

A normal check on the `nodefeaturerules` resource cannot do this outside `openshift-nfd`. The `admin` role already has `*` on namespaced resources, including NodeFeatureRules owned by the operator, so every project admin would pass. The custom verb is on the `Namespace` object instead. `cluster-admin` has `*` on namespaces, so that account still passes. A project admin of any other namespace does not have `manage-nfd-nodefeaturerules` until an administrator grants it.

## What the policy matches

The policy is `admissionregistration.k8s.io/v1`, with `failurePolicy: Fail`. The binding uses validation actions `Deny` and `Audit`.

It matches `CREATE` and `UPDATE` of namespaced `nodefeaturerules` in `nfd.openshift.io` and `nfd.k8s-sigs.io`, every API version. The CEL check is:

```
request.namespace == 'openshift-nfd' || authorizer.group('').resource('namespaces').name(request.namespace).check('manage-nfd-nodefeaturerules').allowed()
```

A denied request returns `Forbidden` and the message `Managing a NodeFeatureRule requires manage-nfd-nodefeaturerules on this namespace.`

Reads, deletes, and status updates are outside the match. An update that only touches a finalizer is still an `UPDATE` of the main object, so it is checked.

## What the operator deploys

On startup, and again every minute, the operator creates the policy and the binding when they are missing, and repairs them when they drift. The field manager is `nfd-operator`. Both objects are labeled `app.kubernetes.io/managed-by=nfd-operator`.

That reconcile runs only when the cluster serves both `ValidatingAdmissionPolicy` and `ValidatingAdmissionPolicyBinding` in `admissionregistration.k8s.io/v1`. OpenShift 5.0 does. If either API is missing, the operator logs a warning, emits `ValidatingAdmissionPolicyUnavailable` on the `nfd-controller-manager` Deployment, and retries once a minute. It does not create the policy.

The operator's own ServiceAccount, `nfd-manager` in `openshift-nfd`, must be allowed to pass the same check. Finalizer updates on NodeFeatureRules are otherwise denied. Deploying the operator from this tree's manifests already includes that permission. It is on the `nfd-manager` ClusterRole in `config/rbac/core/manager_role.yaml` and in both ClusterServiceVersions:

- `manage-nfd-nodefeaturerules` on `namespaces`, with no `resourceNames`, so it applies in every namespace
- `create`, `get`, and `patch` on `validatingadmissionpolicies` and `validatingadmissionpolicybindings` named `nfd-nodefeaturerule-access`

`make deploy` applies that ClusterRole. A bundle built from these manifests puts the same rules in the ClusterServiceVersion `clusterPermissions`. The running operator image must be built from this tree. A published image that does not contain this code never creates the policy, even when the ClusterRole is present.

Do not apply a separate copy of the policy. The operator owns `nfd-nodefeaturerule-access`.

## What an administrator must deploy for a user

`cluster-admin` can already create and update NodeFeatureRules. Any subject who can create or update a NodeFeatureRule in `openshift-nfd` can do so there without a further grant. Anyone writing NodeFeatureRules in another namespace needs an explicit grant of `manage-nfd-nodefeaturerules` on that namespace.

`Namespace` is cluster-scoped, so the grant is a ClusterRole and a ClusterRoleBinding. A Role and a RoleBinding in the project do not satisfy the check.

For a group that may manage NodeFeatureRules only in namespace `team-a`:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: nfd-nodefeaturerules-team-a
rules:
- apiGroups: [""]
  resources: ["namespaces"]
  resourceNames: ["team-a"]
  verbs: ["manage-nfd-nodefeaturerules"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: nfd-nodefeaturerules-team-a
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: nfd-nodefeaturerules-team-a
subjects:
- kind: Group
  apiGroup: rbac.authorization.k8s.io
  name: team-a-nfd-nodefeaturerules
```

Replace the namespace, the ClusterRole name, and the subject with the user, group, or ServiceAccount that should be allowed. Omit `resourceNames` only when that subject should be allowed in every namespace.

Without this binding, `CREATE` and `UPDATE` of a NodeFeatureRule in that namespace are denied. `GET`, `LIST`, `WATCH`, `DELETE`, and status updates are unchanged.
