# Build stage: run the unit tests, then build a static binary.
FROM golang:1.24-alpine AS build
WORKDIR /src
# Dependencies are vendored: the build needs no network access.
COPY . .
RUN CGO_ENABLED=0 go test -mod=vendor ./internal/... -short -count=1
RUN CGO_ENABLED=0 go build -mod=vendor -trimpath -ldflags="-s -w" -o /out/server ./cmd/server

# Runtime stage: distroless, non-root.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/server /server
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/server"]
