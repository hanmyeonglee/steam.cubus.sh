# syntax=docker/dockerfile:1
FROM golang:1.27.5-trixie AS build

ENV GOTOOLCHAIN=local

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download && go mod verify

COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/steam ./cmd/steam

FROM debian:trixie-slim AS runtime

RUN apt-get update \
    && apt-get upgrade -y --no-install-recommends \
    && apt-get install -y --no-install-recommends ca-certificates ffmpeg \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --system --gid 10001 steam \
    && useradd --system --uid 10001 --gid 10001 --no-create-home --shell /usr/sbin/nologin steam

ENV TMPDIR=/tmp
ENV GOMEMLIMIT=768MiB

COPY --from=build /out/steam /steam

USER 10001:10001
EXPOSE 8000
EXPOSE 9090
ENTRYPOINT ["/steam"]
