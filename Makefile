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

deploy-ollama: ## Deploy independent Ollama model backend (CPU model)
	kubectl apply -f k8s/namespace.yaml
	kubectl apply -f k8s/ollama.yaml
	kubectl -n $(NAMESPACE) rollout status deployment/ollama --timeout=1200s

deploy-app: ## Deploy GenAI app via Helm (ENV=dev|prod)
	kubectl apply -f k8s/namespace.yaml
	helm upgrade --install genai-app ./helm/genai-app \
		--namespace $(NAMESPACE) \
		-f ./helm/genai-app/values-$(ENV).yaml \
		--wait --timeout 180s

deploy-crd: ## Install GenAIApp CRD and example Custom Resource
	kubectl apply -f crd/genaiapp-crd.yaml
	kubectl wait --for=condition=Established crd/genaiapps.platform.genai.io --timeout=30s
	kubectl apply -f crd/example-genaiapp.yaml

deploy-monitoring: ## Install kube-prometheus-stack, ServiceMonitor, and Grafana dashboard
	helm repo add prometheus-community https://prometheus-community.github.io/helm-charts --force-update
	helm repo update
	helm upgrade --install monitoring prometheus-community/kube-prometheus-stack \
		--namespace $(MON_NS) \
		--create-namespace \
		-f monitoring/prometheus-values.yaml \
		--wait --timeout 600s
	kubectl apply -f monitoring/servicemonitor.yaml
	kubectl apply -f monitoring/grafana-dashboard.yaml

up: cluster-up build load deploy-ollama deploy-app deploy-crd deploy-monitoring ## Full end-to-end local deployment

verify: ## Verify pods, CRD, /health, /metrics, and live /chat inference
	kubectl -n $(NAMESPACE) get pods,svc,pvc,genaiapp
	kubectl -n $(MON_NS) get pods,servicemonitor
	curl -sf http://localhost:8080/health && echo ""
	curl -sf http://localhost:8080/metrics | grep -E "^genai_http_requests_total" | head -n 5
	curl -sfN -X POST http://localhost:8080/chat \
		-H "Content-Type: application/json" \
		-d '{"messages":[],"message":"Reply in five words or fewer: is the platform healthy?"}' && echo ""

test: ## Run Go unit tests, frontend lint/build, Helm lint, and kubeconform
	cd app && go vet ./... && go test -race -count=1 ./...
	cd app/frontend && npm run lint && npm run build
	helm lint ./helm/genai-app -f ./helm/genai-app/values-dev.yaml
	helm lint ./helm/genai-app -f ./helm/genai-app/values-prod.yaml
	@mkdir -p /tmp/genai-verify && \
		helm template genai-app ./helm/genai-app -n $(NAMESPACE) -f ./helm/genai-app/values-dev.yaml > /tmp/genai-verify/dev.yaml && \
		helm template genai-app ./helm/genai-app -n $(NAMESPACE) -f ./helm/genai-app/values-prod.yaml > /tmp/genai-verify/prod.yaml && \
		kubeconform -strict -summary /tmp/genai-verify/dev.yaml /tmp/genai-verify/prod.yaml k8s/namespace.yaml k8s/ollama.yaml monitoring/grafana-dashboard.yaml && \
		kubeconform -summary -ignore-missing-schemas crd/genaiapp-crd.yaml crd/example-genaiapp.yaml monitoring/servicemonitor.yaml && \
		rm -rf /tmp/genai-verify

scan: ## Run Trivy filesystem and container image security scans
	trivy fs --scanners misconfig,secret --severity HIGH,CRITICAL --exit-code 1 .
	trivy image --scanners vuln --severity HIGH,CRITICAL --ignore-unfixed --exit-code 1 $(IMAGE)

down: ## Tear down local kind cluster
	kind delete cluster --name $(CLUSTER_NAME)
