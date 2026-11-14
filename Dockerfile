# Multi-stage build. The runtime images contain only the static binary, run as a non-root numeric
# user, and have no shell. Base: scratch. The distroless base named in the plan could not be pulled
# from this environment (gcr.io unreachable). Deviation recorded in docs/verification.md.
FROM golang:1.26.11 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/api ./cmd/api \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/migrate ./cmd/migrate \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/reconcile ./cmd/reconcile

FROM scratch AS api
COPY --from=build /out/api /app/api
USER 65532:65532
ENTRYPOINT ["/app/api"]

FROM scratch AS migrate
COPY --from=build /out/migrate /app/migrate
USER 65532:65532
ENTRYPOINT ["/app/migrate"]

FROM scratch AS reconcile
COPY --from=build /out/reconcile /app/reconcile
USER 65532:65532
ENTRYPOINT ["/app/reconcile"]
