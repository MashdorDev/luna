FROM golang:1.24.3-alpine3.21 AS builder

WORKDIR /app
COPY . /app
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -ldflags "-s -w -X github.com/luna-page/luna/internal/luna.buildVersion=${VERSION}" .

FROM alpine:3.21

# Go prefers /usr/share/zoneinfo over its embedded copy, which still has the old Vancouver rules
RUN apk add --no-cache tzdata

WORKDIR /app
COPY --from=builder /app/luna .

EXPOSE 8080/tcp
ENTRYPOINT ["/app/luna", "--config", "/app/config/luna.yml"]