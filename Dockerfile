FROM golang:1.27-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go schema.sql dashboard.html dashboard.js dashboard.css ./
COPY docs/mascot.png ./docs/
RUN CGO_ENABLED=0 go build -trimpath -o /doov .

FROM docker:28.5.2-cli AS cli
FROM debian:bookworm-slim AS broker
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates && rm -rf /var/lib/apt/lists/*
COPY --from=cli /usr/local/bin/docker /usr/local/bin/docker
COPY --from=build /doov /usr/local/bin/doov
WORKDIR /app
ENTRYPOINT ["doov"]

FROM broker AS app
COPY doov.yaml .
USER 10001:10001
EXPOSE 8080

