ARG NODE_VERSION=22.13.0
ARG GO_VERSION=1.26.12-alpine

FROM node:${NODE_VERSION}-alpine AS frontend-build
WORKDIR /frontend

COPY app/frontend/package.json app/frontend/package-lock.json ./
RUN npm ci

COPY app/frontend/ ./
RUN npm run build

FROM golang:${GO_VERSION} AS backend-build
WORKDIR /src

COPY app/go.mod app/go.sum ./
RUN go mod download

COPY app/main.go ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/genai-app .

FROM gcr.io/distroless/static-debian12:nonroot AS runtime
WORKDIR /app

COPY --from=backend-build /out/genai-app /app/genai-app
COPY --from=frontend-build /frontend/dist /app/static

ENV PORT=8080 \
    STATIC_DIR=/app/static

EXPOSE 8080

USER 65532:65532

HEALTHCHECK --interval=15s --timeout=3s --start-period=5s --retries=3 \
    CMD ["/app/genai-app", "-healthcheck"]

ENTRYPOINT ["/app/genai-app"]
