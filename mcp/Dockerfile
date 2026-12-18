# GO_VERSION should be overridden by the build script via --build-arg GO_VERSION=$value.
# The fallback keeps a bare `docker build` working. Renovate bumps it together with
# .harvest.env (see renovate.json); a manual Go bump must update both.
ARG GO_VERSION
FROM golang:${GO_VERSION:-1.27.4} AS builder

SHELL ["/bin/bash", "-c"]

ARG INSTALL_DIR=/opt/harvest-mcp
ARG BUILD_DIR=/opt/home
ARG VERSION=1.0.0
ARG RELEASE=nightly
ARG COMMIT

WORKDIR $BUILD_DIR

RUN mkdir -p $INSTALL_DIR

COPY mcp/ ./mcp/
COPY go.mod go.sum ./
COPY pkg/ ./pkg/
COPY .golangci.yml ./
COPY .harvest.env ./

WORKDIR $BUILD_DIR/mcp

# .git is not copied into the image, so the commit comes from a build arg when the caller provides one.
RUN make build VERSION=$VERSION RELEASE=$RELEASE ${COMMIT:+COMMIT=$COMMIT}

RUN mkdir -p $INSTALL_DIR/bin
RUN cp -a $BUILD_DIR/mcp/bin/harvest-mcp $INSTALL_DIR/bin/

RUN mkdir -p $INSTALL_DIR/metadata
RUN cp -a $BUILD_DIR/mcp/metadata/*.json $INSTALL_DIR/metadata/ 2>/dev/null || true

RUN mkdir -p $INSTALL_DIR/prompts
RUN cp -a $BUILD_DIR/mcp/prompts/* $INSTALL_DIR/prompts/ 2>/dev/null || true

FROM gcr.io/distroless/static-debian13:debug

ARG INSTALL_DIR=/opt/harvest-mcp

COPY --from=builder $INSTALL_DIR $INSTALL_DIR

WORKDIR $INSTALL_DIR

ENTRYPOINT ["./bin/harvest-mcp", "start"]
