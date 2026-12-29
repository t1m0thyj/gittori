FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY templates ./templates
COPY static ./static
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /gittori .
RUN mkdir /licenses && cp /usr/local/go/LICENSE /licenses/go && \
    cp "$(go list -m -f '{{.Dir}}' github.com/robfig/cron/v3)/LICENSE" /licenses/cron && \
    cp "$(go list -m -f '{{.Dir}}' github.com/yuin/goldmark)/LICENSE" /licenses/goldmark

FROM alpine:3.25
RUN apk add --no-cache ca-certificates git tini tzdata
COPY --from=build /gittori /usr/local/bin/gittori
COPY --from=build /licenses /usr/share/licenses/gittori
COPY LICENSE NOTICE /usr/share/licenses/gittori/
# GOGC trades a little CPU for less memory
ENV HOME=/tmp GOGC=50
USER 1000:1000
EXPOSE 8080
HEALTHCHECK --interval=1m --timeout=5s --start-period=10s CMD wget -qO /dev/null http://127.0.0.1:8080/healthz
# tini cleans up after git's child processes
ENTRYPOINT ["tini", "--", "gittori"]
