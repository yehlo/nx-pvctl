# ─── Build stage ──────────────────────────────────────────────────────────────
FROM golang:1.26-alpine AS builder

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown

WORKDIR /build

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=linux go build \
    -ldflags "-w -s \
              -X main.Version=${VERSION} \
              -X main.Commit=${COMMIT} \
              -X main.BuildTime=${BUILD_TIME}" \
    -o nx-pvctl .

# ─── Final stage ──────────────────────────────────────────────────────────────
# Alpine is used (rather than scratch) so that:
#   • ca-certificates are available for TLS to Nutanix APIs
#   • a shell is available for debugging in-container
FROM alpine:3.19

RUN apk add --no-cache ca-certificates

COPY --from=builder /build/nx-pvctl /usr/local/bin/nx-pvctl

# Mount your kubeconfig at /root/.kube/config or pass --kubeconfig explicitly.
# Example:
#   docker run --rm -v ~/.kube:/root/.kube nx-pvctl migrate ...
ENTRYPOINT ["nx-pvctl"]
