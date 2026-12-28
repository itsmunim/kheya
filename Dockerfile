FROM golang:1.25 AS build
ARG VERSION=dev
ARG COMMIT=none
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath \
    -ldflags "-s -w -X github.com/itsmunim/kheya/internal/app.Version=${VERSION} -X github.com/itsmunim/kheya/internal/app.Commit=${COMMIT}" \
    -o /out/kheya ./cmd/kheya

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/kheya /usr/local/bin/kheya
EXPOSE 8080
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/kheya"]
