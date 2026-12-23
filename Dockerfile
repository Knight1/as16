FROM golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
WORKDIR /src
COPY go.mod main.go main_test.go ./
COPY watcher ./watcher
RUN go vet ./... && go test ./... && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /as16 .
RUN mkdir /data

# Only the static binary and the CA certificates: no shell, no package manager.
FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /as16 /as16
COPY --from=build --chown=1000:1000 /data /data
USER 1000:1000
VOLUME /data
ENTRYPOINT ["/as16", "-data", "/data"]
