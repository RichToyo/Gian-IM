FROM golang:1.26-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
COPY server/go.mod server/go.sum ./server/
WORKDIR /src/server
RUN go mod download

COPY pkg /src/pkg
COPY server .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -o /out/gian-im-server ./cmd/gian-im-server \
 && CGO_ENABLED=0 GOOS=linux go build -trimpath -o /out/gian-im-admin ./cmd/gian-im-admin

FROM alpine:3.21

RUN apk add --no-cache ca-certificates tzdata
WORKDIR /app
COPY --from=builder /out/gian-im-server /usr/local/bin/gian-im-server
COPY --from=builder /out/gian-im-admin /usr/local/bin/gian-im-admin

EXPOSE 8080
USER 65532:65532

ENTRYPOINT ["/usr/local/bin/gian-im-server"]
