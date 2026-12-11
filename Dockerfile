# pgschema is built from source at a pinned tag, for every target platform.
# renovate: datasource=github-tags depName=pgplex/pgschema
ARG PGSCHEMA_VERSION=v2.0.1

FROM --platform=$BUILDPLATFORM golang:1.27 AS pgschema
ARG TARGETOS TARGETARCH PGSCHEMA_VERSION
RUN git clone --depth 1 --branch "${PGSCHEMA_VERSION}" https://github.com/pgplex/pgschema /src
WORKDIR /src
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH GOTOOLCHAIN=auto \
    go build -trimpath -ldflags "-s -w -X github.com/pgplex/pgschema/cmd.GitCommit=${PGSCHEMA_VERSION}" \
    -o /out/pgschema .

FROM --platform=$BUILDPLATFORM golang:1.27 AS build
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" \
    -o /out/schema-controller ./cmd/service

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=pgschema /out/pgschema /usr/local/bin/pgschema
COPY --from=build /out/schema-controller /schema-controller
ENV PGSCHEMA_BIN=/usr/local/bin/pgschema
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/schema-controller"]
