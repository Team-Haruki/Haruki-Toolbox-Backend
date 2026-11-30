# syntax=docker/dockerfile:1
FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
RUN CGO_ENABLED=0 GOFLAGS=-buildvcs=false go build -trimpath -o /inherit-captcha .

FROM chromedp/headless-shell:latest
RUN apt-get update \
 && apt-get install -y --no-install-recommends fonts-noto-cjk fontconfig ca-certificates wget \
 && fc-cache -f && rm -rf /var/lib/apt/lists/*
COPY --from=build /inherit-captcha /usr/local/bin/inherit-captcha
COPY entrypoint.sh /entrypoint.sh
ENV LISTEN=:8900 REDIS_ADDR=127.0.0.1:6379 SERVER=jp SHOTS_DIR=/shots TOKEN_TTL=45s
EXPOSE 8900
ENTRYPOINT ["/entrypoint.sh"]
