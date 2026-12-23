FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod main.go main_test.go ./
COPY watcher ./watcher
RUN go vet ./... && go test ./... && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /as16 .

FROM alpine:3
RUN apk add --no-cache ca-certificates && mkdir /data && chown 1000:1000 /data
COPY --from=build /as16 /usr/local/bin/as16
USER 1000:1000
VOLUME /data
ENTRYPOINT ["as16", "-data", "/data"]
