# Static cap proxy image. Mount secrets/ (keys.json) and data/ (usage.db) as volumes.
#   docker build -t cap .
#   docker run -p 8484:8484 -v $PWD/secrets:/app/secrets -v $PWD/data:/app/data cap
FROM golang:1.27.4-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/cap ./cmd/cap

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/cap /app/bin/cap
ENV CAP_HOME=/app CAP_ADDR=0.0.0.0:8484 CAP_ALLOW_REMOTE=1
VOLUME ["/app/data", "/app/secrets"]
EXPOSE 8484
ENTRYPOINT ["/app/bin/cap", "serve"]
