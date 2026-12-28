FROM golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS tools
WORKDIR /src
RUN apt-get update && apt-get install -y --no-install-recommends jq unzip && rm -rf /var/lib/apt/lists/*
COPY deploy/tools.lock.json deploy/
COPY scripts/install-tools.sh scripts/
RUN sh scripts/install-tools.sh

FROM tools AS build
ENV GOMAXPROCS=2 PATH="/out:$PATH"
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY internal internal
COPY cmd cmd
COPY config.example.toml ./

FROM build AS test
RUN test -z "$(gofmt -l cmd internal)" && go vet ./... && go test -race -count=1 ./...

FROM build AS binary
RUN go build -trimpath -ldflags='-s -w' -o /out/ghbackup ./cmd/ghbackup

FROM debian:bookworm-slim@sha256:8fc23199a66929a35c183c2592c022cd5a99f07fd512fc0e1b9cee4b7329fe2c
ENV LANG=C.UTF-8 HOME=/var/lib/ghbackup TZ=Asia/Shanghai
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates tzdata \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd -g 10001 ghbackup && useradd -u 10001 -g ghbackup -d /var/lib/ghbackup ghbackup
COPY --from=binary /out/ /usr/local/bin/
COPY config.example.toml /app/config.example.toml
USER ghbackup
ENTRYPOINT ["ghbackup"]
CMD ["scheduler"]
