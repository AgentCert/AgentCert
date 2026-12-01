# BUILD STAGE
# Base images: upstream names by default (plain `docker build` works anywhere).
# scripts/build-and-push.sh, setup.sh and prepare-images.sh pass the copy from
# IMAGE_REGISTRY / the frozen agentcert/ Docker Hub copies (scripts/lib/registry.sh).
ARG GOLANG_IMAGE=golang:1.24
ARG UBI_MINIMAL_IMAGE=registry.access.redhat.com/ubi9/ubi-minimal:9.6
FROM ${GOLANG_IMAGE} AS builder

LABEL maintainer="LitmusChaos"

ARG TARGETOS=linux
ARG TARGETARCH

COPY . /gql-server
WORKDIR /gql-server/server

ENV GOOS=${TARGETOS} \
    GOARCH=${TARGETARCH}

RUN go env
RUN go mod download
RUN go mod tidy

# Use the committed generated files — the resolver implementation has diverged from
# what gqlgen can regenerate cleanly, so we skip the delete-and-regenerate cycle.
RUN echo "=== Checking generated files ===" \
    && ls -lh graph/generated/ \
    && test -s graph/generated/generated.go \
    && echo "Generated GraphQL code is present"

RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o /output/server
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o /output/runlog-bootstrap ./cmd/runlog-bootstrap

# DEPLOY STAGE
# Use Red Hat UBI minimal image as base
FROM ${UBI_MINIMAL_IMAGE}

LABEL maintainer="LitmusChaos"

ENV APP_DIR="/litmus"

# Install helm CLI for agent deployments
RUN microdnf -y update \
    && microdnf -y install curl-minimal tar gzip \
    && curl -fsSL https://get.helm.sh/helm-v3.14.4-linux-amd64.tar.gz -o /tmp/helm.tar.gz \
    && tar -xzf /tmp/helm.tar.gz -C /tmp \
    && mv /tmp/linux-amd64/helm /usr/local/bin/helm \
    && chmod +x /usr/local/bin/helm \
    && rm -rf /tmp/helm.tar.gz /tmp/linux-amd64 \
    && curl -fsSL https://dl.k8s.io/release/v1.29.0/bin/linux/amd64/kubectl -o /usr/local/bin/kubectl \
    && chmod +x /usr/local/bin/kubectl \
    && microdnf clean all

COPY --from=builder /output/server $APP_DIR/
COPY --from=builder /output/runlog-bootstrap $APP_DIR/
COPY server/manifests/. $APP_DIR/manifests

RUN chown -R 65534:0 $APP_DIR/manifests && chmod -R 755 $APP_DIR/manifests
RUN chown 65534:0 $APP_DIR/server $APP_DIR/runlog-bootstrap && chmod 755 $APP_DIR/server $APP_DIR/runlog-bootstrap

WORKDIR $APP_DIR
USER 65534

CMD ["./server"]

EXPOSE 8080
