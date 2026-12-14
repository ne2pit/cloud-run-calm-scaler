# syntax=docker/dockerfile:1

# Cross-compiles natively on the build platform; no QEMU needed for arm64.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/scaler ./cmd/scaler

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/scaler /scaler
USER nonroot:nonroot
ENTRYPOINT ["/scaler"]
