FROM golang:1.27-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN mkdir -p /data && chown 65532:65532 /data
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/outages-fetcher ./cmd/outages-fetcher

FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=builder /out/outages-fetcher /usr/local/bin/outages-fetcher
COPY --from=builder --chown=65532:65532 /data /data

VOLUME ["/data"]
EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/outages-fetcher"]
