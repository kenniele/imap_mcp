FROM golang:1.27.5-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY third_party/go-imap ./third_party/go-imap
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/mail-mcp ./cmd/server

FROM debian:trixie-slim AS runtime
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates poppler-utils util-linux fonts-liberation \
    && rm -rf /var/lib/apt/lists/* \
    && command -v prlimit
USER 65532:65532
COPY --from=build /out/mail-mcp /mail-mcp
EXPOSE 8080
ENTRYPOINT ["/mail-mcp"]
CMD ["serve"]
