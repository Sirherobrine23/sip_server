FROM golang:1.26-bookworm AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY ./ ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/voip-api .

FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app
COPY --from=build /out/voip-api /app/voip-api
COPY templates /app/templates
EXPOSE 8080
ENTRYPOINT ["/app/voip-api"]
