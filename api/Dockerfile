FROM golang:1.26-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY ./ ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/voip-api .

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates ffmpeg \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /app
COPY --from=build /out/voip-api /app/voip-api
COPY templates /app/templates
RUN mkdir -p /data/recordings && chown -R 65532:65532 /data/recordings
USER 65532:65532
EXPOSE 8080 9019 5060/udp
ENTRYPOINT ["/app/voip-api"]
