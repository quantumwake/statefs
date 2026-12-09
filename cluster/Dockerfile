# The directory image from this module alone (pure Go, no CGO). Release
# images come from deploy/docker/Dockerfile.directory.
FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o /out/cluster ./cmd/statefs-node-cluster

# --- cluster service ---
FROM alpine:3 AS cluster
RUN adduser -D -u 10001 app
COPY --from=build /out/cluster /usr/local/bin/cluster
USER app
EXPOSE 9000
ENTRYPOINT ["cluster"]
