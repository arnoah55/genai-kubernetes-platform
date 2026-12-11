CLUSTER_NAME ?= genai-platform
NAMESPACE    ?= genai
MON_NS       ?= monitoring
IMAGE        ?= genai-app:local
ENV          ?= dev

.PHONY: help cluster-up build load deploy-ollama deploy-app deploy-crd deploy-monitoring up verify test scan down

help: ## Show available targets
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2}'

cluster-up: ## Create local kind cluster if it does not exist
	@kind get clusters | grep -qx "$(CLUSTER_NAME)" || kind create cluster --config kind-config.yaml
	@kubectl wait --for=condition=Ready node/$(CLUSTER_NAME)-control-plane --timeout=120s

build: ## Build production container image
	docker build -t $(IMAGE) .

load: ## Load container image into kind cluster
	kind load docker-image $(IMAGE) --name $(CLUSTER_NAME)

deploy-ollama: ## Optional: deploy standalone Ollama subchart (e.g., alongside ENV=prod)
	kubectl apply -f k8s/namespace.yaml
	helm upgrade --install ollama ./helm/genai-app/charts/ollama \
		--namespace $(NAMESPACE) \
		--create-namespace \
		--wait --timeout 1200s

deploy-app: ## Deploy GenAI app (and Ollama subchart when ENV=dev) via Helm
	kubectl apply -f k8s/namespace.yaml
	helm upgrade --install genai-app ./helm/genai-app \
		--namespace $(NAMESPACE) \
		--create-namespace \
		-f ./helm/genai-app/values-$(ENV).yaml \
		--wait --timeout 1200s

deploy-crd: ## Install GenAIApp CRD and example Custom Resource
	kubectl apply -f crd/genaiapp-crd.yaml
	kubectl wait --for=condition=Established crd/genaiapps.platform.genai.io --timeout=30s
	kubectl apply -f crd/example-genaiapp.yaml

deploy-monitoring: ## Install kube-prometheus-stack, ServiceMonitor, PrometheusRule, and Grafana dashboard
	helm repo add prometheus-community https://prometheus-community.github.io/helm-charts --force-update
	helm repo update
	helm upgrade --install monitoring prometheus-community/kube-prometheus-stack \
		--namespace $(MON_NS) \
		--create-namespace \
		-f monitoring/prometheus-values.yaml \
		--wait --timeout 600s
	kubectl apply -f monitoring/servicemonitor.yaml
	kubectl apply -f monitoring/prometheusrule.yaml
	kubectl apply -f monitoring/grafana-dashboard.yaml

up: cluster-up build load deploy-app deploy-crd deploy-monitoring ## Full end-to-end local deployment

verify: ## Run helm test, inspect cluster resources, /health, /metrics, and live /chat
	helm test genai-app -n $(NAMESPACE) --logs
	kubectl -n $(NAMESPACE) get pods,svc,pvc,networkpolicy,genaiapp
	kubectl -n $(MON_NS) get pods,servicemonitor,prometheusrule
	curl -sf http://localhost:8080/health && echo ""
	curl -sf http://localhost:8080/metrics | grep -E "^genai_(http_requests_total|llm_tokens_)" | head -n 10
	curl -sfN -X POST http://localhost:8080/chat \
		-H "Content-Type: application/json" \
		-d '{"messages":[],"message":"Reply in five words or fewer: is the platform healthy?"}' && echo ""

test: ## Run Go vet/tests/govulncheck, frontend lint/build/audit, Helm lint, and strict kubeconform
	cd app && go vet ./... && go test -race -count=1 ./...
	@if command -v govulncheck >/dev/null 2>&1 || [ -x "$$(go env GOPATH)/bin/govulncheck" ]; then \
		(cd app && "$${GOVULNCHECK:-$$(go env GOPATH)/bin/govulncheck}" ./... || true); \
	fi
	cd app/frontend && npm audit --omit=dev --audit-level=high && npm run lint && npm run build
	helm lint ./helm/genai-app -f ./helm/genai-app/values-dev.yaml
	helm lint ./helm/genai-app -f ./helm/genai-app/values-prod.yaml
	helm lint ./helm/genai-app/charts/ollama
	@mkdir -p /tmp/genai-verify/schemas/platform.genai.io && \
		helm template genai-app ./helm/genai-app -n $(NAMESPACE) -f ./helm/genai-app/values-dev.yaml > /tmp/genai-verify/dev.yaml && \
		helm template genai-app ./helm/genai-app -n $(NAMESPACE) -f ./helm/genai-app/values-prod.yaml > /tmp/genai-verify/prod.yaml && \
		python3 -c 'import json,yaml; c=yaml.safe_load(open("crd/genaiapp-crd.yaml")); open("/tmp/genai-verify/schemas/platform.genai.io/genaiapp_v1alpha1.json","w").write(json.dumps(c["spec"]["versions"][0]["schema"]["openAPIV3Schema"]))' && \
		kubeconform -strict -summary \
			-schema-location default \
			-schema-location '/tmp/genai-verify/schemas/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json' \
			-schema-location 'https://raw.githubusercontent.com/datreeio/CRDs-catalog/main/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json' \
			/tmp/genai-verify/dev.yaml /tmp/genai-verify/prod.yaml k8s/namespace.yaml crd/example-genaiapp.yaml monitoring/grafana-dashboard.yaml monitoring/servicemonitor.yaml monitoring/prometheusrule.yaml && \
		rm -rf /tmp/genai-verify

scan: ## Run Trivy repo misconfig/secret/vuln scan and container image vulnerability scan
	trivy fs --scanners misconfig,secret,vuln --severity HIGH,CRITICAL --ignore-unfixed --exit-code 1 .
	@mkdir -p /tmp/genai-scan && \
		helm template genai-app ./helm/genai-app -n $(NAMESPACE) -f ./helm/genai-app/values-dev.yaml > /tmp/genai-scan/dev.yaml && \
		helm template genai-app ./helm/genai-app -n $(NAMESPACE) -f ./helm/genai-app/values-prod.yaml > /tmp/genai-scan/prod.yaml && \
		trivy config --severity HIGH,CRITICAL --exit-code 1 /tmp/genai-scan && \
		rm -rf /tmp/genai-scan
	trivy image --scanners vuln --severity HIGH,CRITICAL --ignore-unfixed --exit-code 1 $(IMAGE)

down: ## Tear down local kind cluster
	kind delete cluster --name $(CLUSTER_NAME)
