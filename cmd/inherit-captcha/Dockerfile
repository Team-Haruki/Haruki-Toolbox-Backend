# syntax=docker/dockerfile:1
# Build context: this directory (cmd/inherit-captcha).
FROM golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS build
ARG GOPROXY=https://proxy.golang.org,direct
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
RUN CGO_ENABLED=0 GOFLAGS=-buildvcs=false go build -trimpath -ldflags="-s -w" -o /inherit-captcha .

# Chromium 159. The pinned chromedp/cdproto pair in go.mod is what was
# validated against this build; move the two together.
FROM chromedp/headless-shell@sha256:5bb2432d550896f4cb4266c367c48d82e6e2ed61f71ced68687bb175d62ce312
RUN apt-get update \
 && apt-get install -y --no-install-recommends fonts-noto-cjk fontconfig ca-certificates wget \
 && fc-cache -f && rm -rf /var/lib/apt/lists/*
COPY --from=build /inherit-captcha /usr/local/bin/inherit-captcha
COPY entrypoint.sh /entrypoint.sh
# Chromium runs without its sandbox here (--no-sandbox), so not as root. A
# directory mounted over /shots must be writable by this user.
RUN useradd --system --uid 10001 --user-group --no-create-home --home-dir /tmp --shell /usr/sbin/nologin captcha \
 && mkdir -p /shots && chown 10001:10001 /shots
ENV HOME=/tmp LISTEN=:8900 SERVER=jp SHOTS_DIR=/shots
USER 10001:10001
EXPOSE 8900
HEALTHCHECK --interval=30s --timeout=5s --start-period=30s --retries=3 \
  CMD wget -qO- http://127.0.0.1:8900/health >/dev/null || exit 1
ENTRYPOINT ["/entrypoint.sh"]
