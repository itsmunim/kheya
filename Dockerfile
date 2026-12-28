FROM --platform=$BUILDPLATFORM golang:1.25 AS build
ARG VERSION=dev
ARG COMMIT=none
ARG TARGETOS=linux
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH:-$(go env GOHOSTARCH)} go build -trimpath \
    -ldflags "-s -w -X github.com/itsmunim/kheya/internal/app.Version=${VERSION} -X github.com/itsmunim/kheya/internal/app.Commit=${COMMIT}" \
    -o /out/kheya ./cmd/kheya \
    && mkdir -p /out/cache \
    && chown 65532:65532 /out/cache

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/kheya /usr/local/bin/kheya
COPY --from=build --chown=65532:65532 /out/cache /var/cache/kheya
EXPOSE 8080
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/kheya"]
