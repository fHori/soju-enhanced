# syntax=docker/dockerfile:1

ARG GO_VERSION=1.26
FROM golang:${GO_VERSION}-alpine AS build

RUN apk add --no-cache gcc musl-dev ca-certificates tzdata mailcap

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=1 go build \
	-ldflags="-s -w -linkmode external -extldflags '-static' -X 'codeberg.org/emersion/soju/config.DefaultPath=/etc/soju/config' -X 'codeberg.org/emersion/soju/config.DefaultUnixAdminPath=/run/soju/admin'" \
	-o /out/ \
	./cmd/soju ./cmd/sojuctl ./cmd/sojudb

FROM scratch

COPY --from=build /usr/share/zoneinfo /usr/share/zoneinfo
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /etc/mime.types /etc/mime.types
COPY --from=build /out/soju /out/sojuctl /out/sojudb /

ENV PATH=/
ENTRYPOINT ["soju"]
HEALTHCHECK CMD ["sojuctl", "help"]

LABEL org.opencontainers.image.description="soju IRC bouncer with modular extensions and native seedpool/enhanced support"
LABEL org.opencontainers.image.licenses="AGPL-3.0-only"
