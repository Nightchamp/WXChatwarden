# The bot image with the Go bot as its entry point. Build from the repository
# root: docker build -f bot/go/Dockerfile .
# The Python tree stays in the image: the Go bot runs bot/pybridge.py for
# SILK voice, desktop (AT-SPI) sinks and deployment hooks, and the gateway
# service still runs gateway/server.py from the same image.
FROM golang:1.26-bookworm AS build
WORKDIR /src
COPY bot/go/go.mod bot/go/go.sum ./
RUN go mod download
COPY bot/go ./
RUN CGO_ENABLED=0 go build -trimpath -o /chatwarden-bot ./cmd/chatwarden-bot

FROM python:3.12-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends ffmpeg \
 && rm -rf /var/lib/apt/lists/*
RUN pip install --no-cache-dir silk-python zstandard
COPY bot /opt/chatwarden/bot
COPY gateway /opt/chatwarden/gateway
COPY tools /opt/chatwarden/tools
COPY examples /opt/chatwarden/examples
COPY tests /opt/chatwarden/tests
COPY --from=build /chatwarden-bot /opt/chatwarden/bin/chatwarden-bot
WORKDIR /opt/chatwarden
ENV PYTHONUNBUFFERED=1 PYTHONDONTWRITEBYTECODE=1 CW_BOT_DIR=/opt/chatwarden/bot
CMD ["/opt/chatwarden/bin/chatwarden-bot"]
