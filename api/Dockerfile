# ---- сборка ----
FROM golang:1.24-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# CGO нужен драйверу SQLite (mattn/go-sqlite3)
RUN CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /out/api .

# ---- рантайм ----
FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates tzdata \
    && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/api /usr/local/bin/api
VOLUME ["/data"]
HEALTHCHECK --interval=15s --timeout=3s --start-period=10s --retries=3 CMD ["api", "healthcheck"]
ENTRYPOINT ["api"]
CMD ["serve"]
