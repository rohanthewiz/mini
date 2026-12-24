# syntax=docker/dockerfile:1
FROM golang:1.26-alpine AS builder
WORKDIR /work

# Copy go mod files first for better layer caching
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# Logged at startup (see BuildNumber in main.go)
ARG BUILD_NUMBER="dev"
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w -X main.BuildNumber=${BUILD_NUMBER}" -o app .


# Alternative distroless runtime (smaller, no shell):
# FROM gcr.io/distroless/static-debian12
FROM alpine:3.25

# /data belongs to the app user before it is declared a volume: a new named
# volume takes over the ownership of the directory it is mounted on, and a
# root-owned one would leave the non-root app unable to create its database.
RUN apk add --no-cache ca-certificates && \
    addgroup -g 1001 -S app && \
    adduser -u 1001 -S app -G app && \
    mkdir /data && chown 1001:1001 /data

COPY --from=builder --chmod=0755 --chown=1001:1001 /work/app /app/app

# Keep the database out of the container's own filesystem, which goes away with
# the container. Mount a named volume here to keep it across upgrades.
ENV DB_PATH=/data/mini.db
VOLUME /data

USER 1001:1001
WORKDIR /app

EXPOSE 8000
ENTRYPOINT [ "./app" ]
