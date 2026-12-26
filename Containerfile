FROM docker.io/library/golang:1.26 AS builder
ENV CGO_ENABLED=0
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN --mount=type=cache,target=/root/.cache/go-build go build -o /out/app/knuckles ./server

# the server reads join.yaml and writes wal.txt in its working directory:
# the link moves only the WAL into /data, which is the volume
RUN cp server/join.yaml /out/app/ \
    && mkdir /out/data \
    && ln -s /data/wal.txt /out/app/wal.txt

FROM scratch
COPY --from=builder --chown=65532:65532 /out/ /
USER 65532:65532
WORKDIR /app
VOLUME /data
ENTRYPOINT ["/app/knuckles"]
CMD ["-h", "127.0.0.1", "-p", "5050"]
