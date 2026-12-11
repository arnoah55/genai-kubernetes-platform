# GenAI Chat Platform on Kubernetes

Production-minded Kubernetes platform deployment for a Go + React/TypeScript GenAI chat application backed by an independently deployed, CPU-capable **Ollama** inference service (`qwen2.5:0.5b`) via an OpenAI-compatible API — requiring **zero paid API keys**.

---

## Architecture

```
Browser / Reviewer (http://localhost:8080)
          │
          ▼  kind NodePort 30080 -> :8080
┌──────────────────────────────────────────────────────────┐
│  Namespace: genai (Helm Release: genai-app)              │
│                                                          │
│  ┌────────────────────────────────────────────────────┐  │
│  │ Deployment: genai-app                              │  │
│  │  • Non-root distroless Go binary + React SPA       │  │
│  │  • Graceful SIGTERM shutdown + preStop drain (-sleep) │
│  │  • Per-IP rate limiting, request timeout, CORS     │  │
│  │  • Env: BASE_URL, MODEL, LOG_LEVEL (ConfigMap)     │  │
│  │         API_KEY (Secret, empty for local Ollama)   │  │
│  │  • NetworkPolicy + automountServiceAccountToken=false │
│  │  • Endpoints: /, /health, /chat, /metrics          │  │
│  └──────────────┬─────────────────────────────────────┘  │
│                 │ OpenAI-compatible /v1/chat/completions │
│                 ▼                                        │
│  ┌────────────────────────────────────────────────────┐  │
│  │ Subchart: ollama (Independent Model Backend)       │  │
│  │  • Non-root + readOnlyRootFilesystem + NetPol      │  │
│  │  • initContainer pulls qwen2.5:0.5b onto 3Gi PVC   │  │
│  │  • Service: ollama.genai.svc.cluster.local:11434   │  │
│  └────────────────────────────────────────────────────┘  │
└───────────────────────────┬──────────────────────────────┘
                            │ Scrapes /metrics + cAdvisor
                            ▼
┌──────────────────────────────────────────────────────────┐
│  Namespace: monitoring (kube-prometheus-stack)           │
│  • ServiceMonitor + PrometheusRule alerts + cAdvisor     │
│  • Prometheus + Auto-Provisioned Grafana Dashboard       │
└──────────────────────────────────────────────────────────┘
```

---

## Repository Structure

```text
genai-kubernetes-platform/
├── app/                         # GenAI Go backend + React/TypeScript frontend
├── Dockerfile                   # 3-stage distroless non-root container image
├── Dockerfile.ollama            # Optional air-gapped Ollama image with qwen2.5:0.5b pre-baked
├── .dockerignore
├── kind-config.yaml             # Local kind cluster with NodePort 30080 -> :8080
├── k8s/
│   └── namespace.yaml           # genai namespace
├── helm/genai-app/              # Unified Helm chart (app + conditional ollama subchart)
│   ├── Chart.yaml
│   ├── values.yaml
│   ├── values-dev.yaml          # Dev overrides (1 replica, NodePort, ollama.enabled=true)
│   ├── values-prod.yaml         # Prod overrides (2+ replicas, GHCR image, HPA, PDB, NetPol, external Secret)
│   ├── charts/ollama/           # Independent Ollama subchart (Deployment, Service, PVC, ConfigMap, NetPol)
│   └── templates/
│       ├── _helpers.tpl
│       ├── configmap.yaml
│       ├── deployment.yaml
│       ├── hpa.yaml
│       ├── networkpolicy.yaml
│       ├── pdb.yaml
│       ├── secret.yaml
│       ├── service.yaml
│       └── tests/test-connection.yaml
├── crd/
│   ├── genaiapp-crd.yaml        # GenAIApp CRD (OpenAPI v3 + CEL validation)
│   ├── example-genaiapp.yaml    # Example GenAIApp Custom Resource
│   └── CONTROLLER_DESIGN.md     # Controller watch/reconcile architecture
├── monitoring/
│   ├── prometheus-values.yaml   # kube-prometheus-stack Helm values
│   ├── servicemonitor.yaml      # ServiceMonitor scraping genai-app /metrics
│   ├── prometheusrule.yaml      # PrometheusRule alerting on error rate, TTFT, readiness
│   └── grafana-dashboard.yaml   # Auto-loaded Grafana dashboard ConfigMap
├── .github/
│   ├── dependabot.yml           # Weekly updates for gomod, npm, docker, github-actions
│   └── workflows/ci.yaml        # GitHub Actions CI, Trivy, Cosign/GHCR & live kind E2E
├── Makefile                     # Single-command lifecycle automation
└── README.md
```

---

## Prerequisites

- Docker (with >= 4 GiB memory allocated for running `kind` + Ollama + Prometheus/Grafana)
- `kind`, `kubectl`, `helm`
- Optional for local CI checks: `go` (`1.26`), `node` (`22+`), `trivy`, `kubeconform`, `govulncheck`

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

# 2. Deploy the GenAI application + Ollama subchart via Helm (dev environment)
kubectl apply -f k8s/namespace.yaml
helm upgrade --install genai-app ./helm/genai-app \
  --namespace genai \
  -f ./helm/genai-app/values-dev.yaml \
  --wait --timeout 1200s

# 3. Install the GenAIApp CRD and example Custom Resource
kubectl apply -f crd/genaiapp-crd.yaml
kubectl apply -f crd/example-genaiapp.yaml

# 4. Install Prometheus, Grafana, ServiceMonitor, PrometheusRule, and Dashboard
helm repo add prometheus-community https://prometheus-community.github.io/helm-charts
helm repo update
helm upgrade --install monitoring prometheus-community/kube-prometheus-stack \
  --namespace monitoring --create-namespace \
  -f monitoring/prometheus-values.yaml --wait
kubectl apply -f monitoring/servicemonitor.yaml
kubectl apply -f monitoring/prometheusrule.yaml
kubectl apply -f monitoring/grafana-dashboard.yaml
```

Open the chat UI in your browser at **http://localhost:8080**.

---

## Application Configuration & Security

The Go backend (`app/main.go`) connects to any OpenAI-compatible `/v1` API controlled via environment variables:

- `BASE_URL`: OpenAI-compatible base URL (in-cluster: `http://ollama.genai.svc.cluster.local:11434/v1/`, normalized for trailing `/` handling and credential-redacted in logs).
- `MODEL`: Model identifier (`qwen2.5:0.5b` for fast CPU inference).
- `API_KEY`: Injected via Kubernetes `Secret` (`genai-app-secret`). Left empty for local unauthenticated Ollama; never hardcoded in code or committed to Git.
- `LOG_LEVEL`, `CORS_ALLOWED_ORIGIN`, `CHAT_TIMEOUT`, `RATE_LIMIT_RPS`, `RATE_LIMIT_BURST`: Operational controls configurable per environment via Helm values.

Hardening & reliability measures:
- **Graceful Shutdown:** Handles `SIGINT`/`SIGTERM` via `srv.Shutdown` (`15s` drain) paired with a `preStop` `-sleep=5s` hook inside the distroless binary and `terminationGracePeriodSeconds: 30`.
- **Pod Security:** Both `genai-app` and `ollama` pods set `automountServiceAccountToken: false`, `runAsNonRoot: true` (`65532:65532`), `allowPrivilegeEscalation: false`, `capabilities.drop: ["ALL"]`, `seccompProfile: RuntimeDefault`, and `readOnlyRootFilesystem: true`.
- **Network Isolation:** `NetworkPolicy` restricts `ollama:11434` ingress exclusively to `genai-app` pods and restricts `genai-app` egress to DNS, Ollama, and HTTPS (`443`).
- **Secret-Safe Logging:** Go `log/slog` JSON logger redacts `api_key`, `apikey`, `authorization`, `secret`, `password`, `token`, and any userinfo embedded in `BASE_URL`.

---

## Multi-Environment Helm Usage

Environment differences are isolated in values files with **zero template changes**:

| Setting | Development (`values-dev.yaml`) | Production (`values-prod.yaml`) |
| :--- | :--- | :--- |
| `image` | `genai-app:local` (`pullPolicy: Never`) | `ghcr.io/arnoah55/genai-app:main` |
| `replicaCount` | `1` | `2` (with pod anti-affinity) |
| `service.type` | `NodePort` (`30080`) | `ClusterIP` |
| `secret` | Chart-managed empty dev Secret | `create: false`, binds `existingSecret` |
| `config` | `debug` logs, `CORS="*"`, `10 RPS` | `info` logs, explicit origin, `20 RPS` |
| `ollama.enabled` | `true` (deploys CPU subchart) | `false` (expects dedicated GPU inference service) |
| `autoscaling` / `pdb` | Disabled | HPA (`2-5` replicas) + PDB (`minAvailable: 1`) |

To deploy Ollama standalone alongside `values-prod.yaml`, run `make deploy-ollama` (or point `config.baseUrl` to your external inference endpoint). To run completely air-gapped without downloading weights at pod startup, build the pre-baked model image with `docker build -f Dockerfile.ollama -t ollama-qwen:0.9.6 .` and deploy with `--set ollama.modelPuller.enabled=false --set ollama.persistence.enabled=false --set ollama.image.repository=ollama-qwen --set ollama.image.tag=0.9.6`.

For I/O-bound SSE streaming, [hpa.yaml](helm/genai-app/templates/hpa.yaml) also supports scaling on `genai_llm_in_flight_requests` (`--set autoscaling.targetInFlightRequests=4`) in clusters with `prometheus-adapter` or KEDA.

---

## Custom Resource Definition (`GenAIApp`) & Controller Design

`crd/genaiapp-crd.yaml` defines `genaiapps.platform.genai.io` (`v1alpha1`), enabling application teams to request GenAI chatbot deployments declaratively without authoring Deployments, Services, ConfigMaps, NetworkPolicies, HPAs, or PDBs.

- **Schema & Guardrails:** Uses OpenAPI v3 types (`x-kubernetes-int-or-string: true` for flexible CPU/memory quantities like `0.5`, `500m`, `512M`, `1.5Gi`), enums (`environment: dev|staging|prod`), `baseUrl` HTTP(S) regex, `apiKeySecretRef`, plus CEL rules (`prod` requires `replicas >= 2`; `autoscaling.maxReplicas >= minReplicas`).
- **Controller Reconciliation Design:** See [crd/CONTROLLER_DESIGN.md](crd/CONTROLLER_DESIGN.md) for the full watch, validation, Server-Side Apply reconciliation, `OwnerReference` drift-correction, and `/status` update workflow.

---

## Observability (Prometheus, Grafana & Structured Logs)

> **Note on Model Backend Metrics:** Ollama (`0.9.6`) does not expose a native Prometheus `/metrics` endpoint (`/metrics` returns `404`). Therefore, **LLM request health, latency, Time-To-First-Token, and token throughput** are instrumented from the `genai-app` client side (`genai_llm_*`), while **Ollama CPU and memory utilization** are collected from Kubernetes kubelet cAdvisor (`container_cpu_usage_seconds_total`, `container_memory_working_set_bytes`).

- **Chatbot & LLM Metrics (`/metrics`):**
  - `genai_http_requests_total`, `genai_http_request_duration_seconds`
  - `genai_llm_requests_total`, `genai_llm_request_duration_seconds`, `genai_llm_first_token_duration_seconds`, `genai_llm_in_flight_requests`
  - `genai_llm_tokens_total` (`prompt`, `completion`), `genai_llm_tokens_per_second` (via OpenAI `stream_options.include_usage`)
  - `go_*` and `process_*` runtime metrics
- **Alerting (`monitoring/prometheusrule.yaml` + Alertmanager):** Alertmanager is enabled in [prometheus-values.yaml](monitoring/prometheus-values.yaml) alongside rules for `/chat` 5xx error ratio (`> 5%`), elevated TTFT latency (`P95 > 5s`), and unready `genai-app` or `ollama` pods.
- **Grafana Access:**

```bash
kubectl -n monitoring get secret monitoring-grafana -o jsonpath="{.data.admin-password}" | base64 -d; echo
kubectl -n monitoring port-forward svc/monitoring-grafana 3001:80
```

Open **Dashboards -> GenAI Platform - App & Ollama Observability**.

---

## CI/CD & Security Pipeline

All GitHub Actions in [.github/workflows/ci.yaml](.github/workflows/ci.yaml) are pinned by full commit SHA (with weekly updates configured in [.github/dependabot.yml](.github/dependabot.yml)):

1. **`validate-app`:** `go vet`, `go test -race`, `govulncheck`, `npm audit --omit=dev --audit-level=high`, ESLint, and TypeScript/Vite build.
2. **`validate-manifests`:** `helm lint` (`dev`, `prod`, `charts/ollama`), strict `kubeconform` validation of all resources (using the extracted `GenAIApp` OpenAPI schema + Datree `CRDs-catalog` for `ServiceMonitor`/`PrometheusRule`), `trivy fs` (`misconfig,secret,vuln`), `trivy config` on rendered `dev`/`prod` YAML, and `trivy image` audit of `ollama/ollama:0.9.6`.
3. **`build-and-scan`:** Builds the distroless image, gates on `trivy image` (`HIGH,CRITICAL`), runs a container smoke test (`/health`, `/metrics`, `/`, `-healthcheck`, `-sleep`), and on `main` pushes to `ghcr.io/arnoah55/genai-app` with SBOM (`sbom: true`), SLSA provenance (`provenance: mode=max`), and keyless **Cosign** signing.
4. **`kind-e2e`:** Spins up a live `kind` cluster in CI, installs Prometheus Operator CRDs + monitoring manifests, deploys `genai-app` + `ollama` subchart via Helm, executes `helm test`, applies `GenAIApp` CRD + runs positive/negative `--dry-run=server` CEL validation, sends a live `/chat` request to in-cluster Ollama (`qwen2.5:0.5b`), and verifies `/metrics` counters and token telemetry incremented.

---

## Production-Readiness Gaps & Next Steps

In line with the assignment scope, the following items remain for a full enterprise production rollout:

1. **Implement the `GenAIApp` Operator Controller:** The CRD schema, example CR, and reconciliation design are complete; the next step is implementing the Go controller using `controller-runtime`/Kubebuilder to reconcile child resources and populate `.status.conditions`.
2. **External Secrets Management:** Production `values-prod.yaml` delegates credentials to `existingSecret`; integrate External Secrets Operator (Vault / cloud secret manager) for automated rotation.
3. **Immutable Model Artifacts & GPU Scheduling:** For air-gapped or strictly reproducible production inference, replace runtime `ollama pull` with pre-baked model images or pre-seeded `ReadOnlyMany` PVCs on GPU-enabled vLLM/TGI node pools.
4. **Concurrency-Based Autoscaling & Distributed Tracing:** Pair the HPA with KEDA or `prometheus-adapter` scaling on `genai_llm_in_flight_requests` rather than CPU alone for I/O-bound SSE streams, and export OpenTelemetry traces (`traceparent`) across React -> Go -> inference backend.
5. **Ingress TLS & Multi-Namespace Network Hardening:** Deploy an Ingress/Gateway with TLS termination and enforce strict cross-namespace `NetworkPolicy` in production with Cilium or Calico (note: recent `kind` `kindnet` versions such as `v0.33.0` enforce `NetworkPolicy` blocking unauthorized pod-to-Ollama traffic, whereas older `kind` versions did not).
