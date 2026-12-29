# Two stages: the first has a compiler, the second only doppel. No shell and no
# package manager in the result: less to patch, and nothing for an intruder.
FROM --platform=$BUILDPLATFORM golang:1.24-bookworm AS build
WORKDIR /src
# Modules first: this layer is reused until go.mod changes.
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH
# CGO off: one static file, which needs no libc in the final image.
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /doppel ./cmd/doppel

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /doppel /doppel
# HOME is where "~" points in the UI. Logs and job history go to the volume.
ENV HOME=/data DOPPEL_LOG_DIR=/data/logs
# A number, not a name: Kubernetes can only check that a number isn't root.
USER 65532:65532
VOLUME /data
EXPOSE 7420 7421
ENTRYPOINT ["/doppel"]
