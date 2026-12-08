# GenAIApp Controller Reconciliation Design

This document explains how a Kubernetes operator/controller (e.g., built with Go + `controller-runtime` / Kubebuilder) manages the lifecycle of `GenAIApp` (`platform.genai.io/v1alpha1`) custom resources.

## Reconciliation Loop

```
  [Watch Events: GenAIApp + Owned Deployment/Service/ConfigMap/HPA]
                                |
                                v
                   1. Fetch & Validate GenAIApp
                                |
                                v
                 2. Compute Desired Child Resources
                                |
                                v
           3. Server-Side Apply / CreateOrUpdate Resources
              (with OwnerReferences for GC & Drift Watch)
                                |
                                v
          4. Observe Actual Status & Update .status Subresource
```

### 1. Watch for `GenAIApp` Custom Resources
- The controller registers a `SharedInformer` (via `controller-runtime` `Builder.For(&GenAIApp{})`) that watches `Add`, `Update`, and `Delete` events on `GenAIApp` objects via the Kubernetes API Server list/watch stream.
- Using `Owns(&appsv1.Deployment{})`, `Owns(&corev1.Service{})`, `Owns(&corev1.ConfigMap{})`, and `Owns(&autoscalingv2.HorizontalPodAutoscaler{})`, it also watches child objects carrying an `OwnerReference` back to the parent `GenAIApp` so manual edits or crashes re-queue reconciliation automatically.

### 2. Read and Validate the Requested Configuration
- Upon receiving a `Reconcile(ctx, req)` trigger, the controller fetches the `GenAIApp` from its informer cache. If `NotFound`, it exits cleanly (Kubernetes garbage collection removes owned resources via `OwnerReferences`).
- Schema-level constraints (required fields, enums, resource regexes, `https?://` `baseUrl`, `prod` replica floors, `maxReplicas >= minReplicas`) are enforced upfront by the CRD OpenAPI v3 + CEL validation rules.
- At runtime, the controller performs cross-resource validation that OpenAPI cannot check—most importantly verifying that the Secret referenced by `spec.model.apiKeySecretRef.name` exists in the same namespace and contains the expected key. If missing, it records `Ready=False` (`Reason=MissingSecret`) in `.status.conditions` and requeues with exponential backoff.

### 3. Reconcile the Desired State
- The controller translates the high-level `GenAIApp` spec into concrete Kubernetes objects derived deterministically from `spec`:
  - `ConfigMap`: `BASE_URL`, `MODEL`, `LOG_LEVEL`, `PORT`, `STATIC_DIR`, plus a SHA-256 hash annotation on the Pod template to trigger rolling restarts on config changes.
  - `Deployment`: hardened non-root Pod spec (`runAsNonRoot: true`, `readOnlyRootFilesystem: true`), `/health` probes, resource requests/limits, and `envFrom` referencing the `ConfigMap` and `apiKeySecretRef`.
  - `Service`: `ClusterIP` / `NodePort` / `LoadBalancer` targeting the `Deployment` selector.
  - `HorizontalPodAutoscaler` (and `PodDisruptionBudget` for `prod`): created if `spec.autoscaling.enabled` is `true`, or deleted if switched back to `false`.

### 4. Create or Update the Required Kubernetes Resources
- Each child object is given a `controllerutil.SetControllerReference(genAIApp, child, scheme)` owner reference and applied idempotently using **Server-Side Apply** or `controllerutil.CreateOrUpdate`.
- Existing fields are diffed against the desired spec and patched only when drifted, preventing unnecessary Pod restarts or API Server churn.

### 5. Maintain Actual Cluster State According to Desired State
- The controller reads the child `Deployment` status (`ReadyReplicas`, `AvailableReplicas`, `Conditions`) and updates only the `/status` subresource (`status.phase`, `status.readyReplicas`, `status.observedGeneration`, `status.endpoint`, `status.conditions`).
- Because `status` is a separate subresource, status updates do not increment `metadata.generation`, preventing infinite reconcile loops while giving application teams clear status visibility via `kubectl get genaiapp`.
- Because owned children trigger reconcile events via `Owns(...)`, any out-of-band drift (e.g., someone manually modifying replicas, image tag, or deleting the Service) is immediately detected and corrected back to the declared `GenAIApp` desired state.
