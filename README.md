# GenAI Chat Platform on Kubernetes

Production-minded Kubernetes platform deployment for a Go + React/TypeScript GenAI chat application backed by an independently deployed, CPU-capable **Ollama** inference service (`qwen2.5:0.5b`) via an OpenAI-compatible API — requiring **zero paid API keys**.

---

## Architecture

```
Browser / Reviewer (http://localhost:8080)
          │
          ▼  kind NodePort 30080 -> :8080
┌──────────────────────────────────────────────────────────┐
│  Namespace: genai                                        │
│                                                          │
│  ┌────────────────────────────────────────────────────┐  │
│  │ Deployment: genai-app (Helm-managed)               │  │
│  │  • Non-root distroless Go binary + React SPA       │  │
│  │  • Env: BASE_URL, MODEL, LOG_LEVEL (ConfigMap)     │  │
│  │         API_KEY (Secret, empty for local Ollama)   │  │
│  │  • Endpoints: /, /health, /chat, /metrics          │  │
│  └──────────────┬─────────────────────────────────────┘  │
│                 │ OpenAI-compatible /v1/chat/completions │
│                 ▼                                        │
│  ┌────────────────────────────────────────────────────┐  │
│  │ Deployment: ollama (Independent Model Backend)     │  │
│  │  • Non-root + readOnlyRootFilesystem               │  │
│  │  • initContainer pulls qwen2.5:0.5b onto 3Gi PVC   │  │
│  │  • Service: ollama.genai.svc.cluster.local:11434   │  │
│  └────────────────────────────────────────────────────┘  │
└───────────────────────────┬──────────────────────────────┘
                            │ Scrapes /metrics + cAdvisor
                            ▼
┌──────────────────────────────────────────────────────────┐
│  Namespace: monitoring (kube-prometheus-stack)           │
│  • ServiceMonitor (genai-app) + Kubelet/cAdvisor         │
│  • Prometheus + Auto-Provisioned Grafana Dashboard       │
└──────────────────────────────────────────────────────────┘
```

---

## Repository Structure

```text
genai-kubernetes-platform/
├── app/                         # GenAI Go backend + React/TypeScript frontend
├── Dockerfile                   # 3-stage distroless non-root container image
├── .dockerignore
├── kind-config.yaml             # Local kind cluster with NodePort 30080 -> :8080
├── k8s/
│   ├── namespace.yaml           # genai namespace
│   └── ollama.yaml              # Independent Ollama Deployment, PVC, ConfigMap & Service
├── helm/genai-app/              # Reusable Helm chart
│   ├── Chart.yaml
│   ├── values.yaml
│   ├── values-dev.yaml          # Dev overrides (1 replica, NodePort, debug logs)
│   ├── values-prod.yaml         # Prod overrides (2+ replicas, HPA, PDB, external Secret)
│   └── templates/
│       ├── _helpers.tpl
│       ├── configmap.yaml
│       ├── deployment.yaml
│       ├── hpa.yaml
│       ├── pdb.yaml
│       ├── secret.yaml
│       └── service.yaml
├── crd/
│   ├── genaiapp-crd.yaml        # GenAIApp CRD (OpenAPI v3 + CEL validation)
│   ├── example-genaiapp.yaml    # Example GenAIApp Custom Resource
│   └── CONTROLLER_DESIGN.md     # Controller watch/reconcile architecture
├── monitoring/
│   ├── prometheus-values.yaml   # kube-prometheus-stack Helm values
│   ├── servicemonitor.yaml      # ServiceMonitor scraping genai-app /metrics
│   └── grafana-dashboard.yaml   # Auto-loaded Grafana dashboard ConfigMap
├── .github/workflows/ci.yaml    # GitHub Actions CI, Trivy & kubeconform pipeline
├── Makefile                     # Single-command lifecycle automation
└── README.md
```

---

## Prerequisites

- Docker (with >= 4 GiB memory allocated for running `kind` + Ollama + Prometheus/Grafana)
- `kind`, `kubectl`, `helm`
- Optional for local CI checks: `go` (`1.26`), `node` (`22+`), `trivy`, `kubeconform`

---

## Quick Start (Local Kubernetes via `kind`)

You can deploy the full stack in one command using the `Makefile`, or step-by-step via the CLI commands below:

### Option A: Single-Command Bootstrap

```bash
make up
make verify
```

### Option B: Explicit CLI Commands

```bash
# 1. Create kind cluster, build production image, and load into cluster
kind create cluster --config kind-config.yaml
docker build -t genai-app:local .
kind load docker-image genai-app:local --name genai-platform

# 2. Deploy the independent Ollama backend (pulls CPU model qwen2.5:0.5b on startup)
kubectl apply -f k8s/namespace.yaml
kubectl apply -f k8s/ollama.yaml
kubectl -n genai rollout status deployment/ollama --timeout=1200s

# 3. Deploy the GenAI application using Helm (dev environment)
helm upgrade --install genai-app ./helm/genai-app \
  --namespace genai \
  -f ./helm/genai-app/values-dev.yaml \
  --wait

# 4. Install the GenAIApp CRD and example Custom Resource
kubectl apply -f crd/genaiapp-crd.yaml
kubectl apply -f crd/example-genaiapp.yaml

# 5. Install Prometheus, Grafana, ServiceMonitor, and Dashboard
helm repo add prometheus-community https://prometheus-community.github.io/helm-charts
helm repo update
helm upgrade --install monitoring prometheus-community/kube-prometheus-stack \
  --namespace monitoring --create-namespace \
  -f monitoring/prometheus-values.yaml --wait
kubectl apply -f monitoring/servicemonitor.yaml
kubectl apply -f monitoring/grafana-dashboard.yaml
```

Open the chat UI in your browser at **http://localhost:8080**.

---

## Application Configuration & Security

The Go backend (`app/main.go`) connects to any OpenAI-compatible `/v1` API controlled strictly via environment variables:

- `BASE_URL`: OpenAI-compatible base URL (in-cluster: `http://ollama.genai.svc.cluster.local:11434/v1/`, normalized for trailing `/` handling).
- `MODEL`: Model identifier (`qwen2.5:0.5b` for fast CPU inference).
- `API_KEY`: Injected via Kubernetes `Secret` (`genai-app-secret`). Left empty for local unauthenticated Ollama; never hardcoded in code or committed to Git.
- `LOG_LEVEL`: Structured JSON log verbosity (`debug`, `info`, `warn`, `error`).

Both `genai-app` and `ollama` pods run hardened:
- `runAsNonRoot: true` (`65532:65532`), `allowPrivilegeEscalation: false`, `capabilities.drop: ["ALL"]`, `seccompProfile: RuntimeDefault`, and `readOnlyRootFilesystem: true`.
- `app/main.go` uses Go `log/slog` JSON logging with `ReplaceAttr` redaction for `api_key`, `apikey`, `authorization`, `secret`, `password`, and `token`.

---

## Multi-Environment Helm Usage

Environment differences are isolated in values files with **zero template changes**:

| Setting | Development (`values-dev.yaml`) | Production (`values-prod.yaml`) |
| :--- | :--- | :--- |
| `replicaCount` | `1` | `2` (with pod anti-affinity) |
| `service.type` | `NodePort` (`30080`) | `ClusterIP` |
| `secret` | Chart-managed empty dev Secret | `create: false`, binds `existingSecret` |
| `config.logLevel` | `debug` | `info` |
| `autoscaling` / `pdb` | Disabled | HPA (`2-5` replicas) + PDB (`minAvailable: 1`) |

To deploy with an externally supplied API key or production values:

```bash
# Override dev API_KEY at deploy time without storing in Git:
helm upgrade --install genai-app ./helm/genai-app -n genai \
  -f ./helm/genai-app/values-dev.yaml \
  --set secret.apiKey="$OPENAI_API_KEY"

# Render production manifests (requires pre-created genai-app-api-credentials Secret):
helm template genai-app ./helm/genai-app -n genai -f ./helm/genai-app/values-prod.yaml
```

---

## Custom Resource Definition (`GenAIApp`) & Controller Design

`crd/genaiapp-crd.yaml` defines `genaiapps.platform.genai.io` (`v1alpha1`), enabling application teams to request GenAI chatbot deployments declaratively without authoring Deployments, Services, ConfigMaps, HPAs, or PDBs.

- **Schema & Guardrails:** Enforces OpenAPI v3 types, enums (`environment: dev|staging|prod`), `baseUrl` HTTP(S) regex, `apiKeySecretRef`, resource patterns, plus CEL rules (`prod` requires `replicas >= 2`; `autoscaling.maxReplicas >= minReplicas`).
- **Controller Reconciliation Design:** See [crd/CONTROLLER_DESIGN.md](crd/CONTROLLER_DESIGN.md) for the full watch, validation, Server-Side Apply reconciliation, `OwnerReference` drift-correction, and `/status` update workflow.

Verify schema validation against the cluster:

```bash
kubectl -n genai get genaiapp
```

---

## Observability (Prometheus, Grafana & Structured Logs)

- **Chatbot & LLM Metrics (`/metrics`):**
  - `genai_http_requests_total` (request health / HTTP status breakdown)
  - `genai_http_request_duration_seconds` (request latency histogram)
  - `genai_llm_requests_total`, `genai_llm_request_duration_seconds`, `genai_llm_first_token_duration_seconds`, `genai_llm_in_flight_requests` (model backend request health, inference latency, and TTFT)
  - `go_*` and `process_*` runtime metrics
- **Resource Utilization Metrics:**
  - Prometheus scrapes kubelet cAdvisor (`container_cpu_usage_seconds_total`, `container_memory_working_set_bytes`) and `kube-state-metrics` for both `genai-app` and `ollama` containers.
- **Grafana Access:**

```bash
# Print generated Grafana admin password
kubectl -n monitoring get secret monitoring-grafana -o jsonpath="{.data.admin-password}" | base64 -d; echo

# Port-forward Grafana UI to http://localhost:3001
kubectl -n monitoring port-forward svc/monitoring-grafana 3001:80
```

Open **Dashboards -> GenAI Platform - App & Ollama Observability**.

---

## CI/CD & Security Pipeline

`.github/workflows/ci.yaml` runs on pushes and pull requests to `main`:
1. **`validate-app`:** `go vet`, `go test -race`, ESLint, and Vite/TypeScript production build.
2. **`validate-manifests`:** `helm lint` (`dev` & `prod`), `kubeconform` schema validation, Trivy IaC misconfiguration + secret scan (`HIGH,CRITICAL`), and artifact upload.
3. **`build-and-scan`:** Docker image build, Trivy image vulnerability scan (`HIGH,CRITICAL`, `ignore-unfixed`), and live container artifact smoke test (`/health`, `/metrics`, `/`, `-healthcheck`).

Run the same checks locally:

```bash
make test
make scan
```

---

## Verification Commands

```bash
# Check workloads & CRD
kubectl -n genai get pods,svc,pvc,genaiapp
kubectl -n monitoring get pods,servicemonitor

# Test health, Prometheus metrics, and live inference
curl -s http://localhost:8080/health
curl -s http://localhost:8080/metrics | grep '^genai_'
curl -sN -X POST http://localhost:8080/chat \
  -H "Content-Type: application/json" \
  -d '{"messages":[],"message":"Explain Kubernetes in one sentence."}'

# Inspect structured JSON logs (no secrets leaked)
kubectl -n genai logs deployment/genai-app --tail=20
```

---

## Production-Readiness Gaps & Next Steps

In line with the 2.5–4 hour assignment scope, the following items are intentionally left for a full production rollout:

1. **Implement the `GenAIApp` Operator Controller:** The CRD schema, example CR, and reconciliation design are complete; the next step is implementing the Go controller using `controller-runtime`/Kubebuilder so `GenAIApp` objects actively reconcile child `Deployment`/`Service`/`ConfigMap`/`HPA` resources and populate `.status.conditions`.
2. **External Secrets Management:** Production `values-prod.yaml` already delegates to `existingSecret`, and the next step is integrating External Secrets Operator (Vault / AWS Secrets Manager / GCP Secret Manager) so API keys are rotated automatically without manual `kubectl create secret`.
3. **Zero-Trust `NetworkPolicy` & Ingress TLS:** Add default-deny `NetworkPolicy` rules restricting `ollama:11434` ingress exclusively to `genai-app` pods, and terminate TLS at a Gateway/Ingress controller with rate limiting and authentication in front of `/chat`.
4. **OpenTelemetry Tracing & SLO Alerting:** Export OTel traces across React -> Go -> Ollama to correlate slow prompts end-to-end, and configure Alertmanager PrometheusRules for `/chat` 5xx error budgets and elevated Time-To-First-Token latency.
5. **Production Inference Scaling:** Replace single-replica CPU Ollama with GPU-scheduled node pools running vLLM/TGI or distributed Ollama replicas with model-caching PVCs (`ReadOnlyMany`/baked model images) and queue-depth autoscaling.
