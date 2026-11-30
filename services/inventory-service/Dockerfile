FROM golang:1.26-bookworm AS build

WORKDIR /src

# Cache dependency downloads separately from application source changes.
# The worker has no dependencies and therefore no go.sum.
COPY go.* ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /app .

FROM scratch

# Keep HTTPS and TLS database connections working in the minimal image.
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /app /app

USER 65532:65532
EXPOSE 8082

ENTRYPOINT ["/app"]
