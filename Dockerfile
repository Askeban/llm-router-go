FROM golang:1.26-alpine AS builder
WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o /app/llm-router ./cmd/llm-router

FROM gcr.io/distroless/static-debian12
WORKDIR /app
COPY --from=builder /app/llm-router /app/llm-router
COPY --from=builder /app/configs/router.example.yaml /app/config.yaml

EXPOSE 8090
ENTRYPOINT ["/app/llm-router", "--config", "/app/config.yaml"]
