# Wird vom Supervisor auf dem HA-Gerät gebaut. Go kompiliert auf der Build-Plattform
# direkt für die Zielarchitektur (schnell, keine Emulation nötig).
FROM --platform=$BUILDPLATFORM golang:1.23-alpine AS build
ARG TARGETARCH
WORKDIR /src
COPY app/go.mod app/go.sum ./
RUN go mod download
COPY app/ ./
RUN CGO_ENABLED=0 GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /bt-label-printer .

# Multi-Arch-Basisimage von Home Assistant (amd64, aarch64)
FROM ghcr.io/home-assistant/base:3.24
# pdftoppm rastert PDFs (bewusste Ausnahme vom reinen Go-Binary: nur so lassen sich
# Versandlabels sauber zuschneiden und ihre Codes neu zeichnen)
RUN apk add --no-cache poppler-utils
COPY --from=build /bt-label-printer /usr/bin/bt-label-printer
# BlueZ des Hosts über host_dbus (nur für die automatische Druckersuche)
ENV DBUS_SYSTEM_BUS_ADDRESS=unix:path=/run/dbus/system_bus_socket
# s6-overlay umgehen: /init leert sonst die Umgebung (SUPERVISOR_TOKEN fehlt)
ENTRYPOINT ["/usr/bin/bt-label-printer"]
CMD []
