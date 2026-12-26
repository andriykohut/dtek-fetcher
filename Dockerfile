FROM golang:1.26-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN mkdir -p /data && chown 65532:65532 /data
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/dtek-fetcher ./cmd/dtek-fetcher

FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=builder /out/dtek-fetcher /usr/local/bin/dtek-fetcher
COPY --from=builder --chown=65532:65532 /data /data

VOLUME ["/data"]
EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/dtek-fetcher"]
