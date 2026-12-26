# Versions are pinned here; Dependabot proposes updates.
FROM golang:1.27.5-alpine AS builder

RUN apk add --no-cache git

# The commit of this fork to build. It changes with every add-on version, which
# also keeps Docker from reusing an old checkout.
ARG PHEV2MQTT_REF=6cdb89b179e82954755d2e5260d20d153030711b
WORKDIR /tmp
RUN git clone https://github.com/ntigch/phev2mqtt.git && \
    git -C phev2mqtt checkout ${PHEV2MQTT_REF}

# Static build without the pcap decoder, so no C toolchain or libpcap needed
WORKDIR /tmp/phev2mqtt
RUN CGO_ENABLED=0 go build -trimpath

FROM ghcr.io/home-assistant/base:3.24-2026.11.1

COPY --from=builder /tmp/phev2mqtt/phev2mqtt /opt/phev2mqtt

COPY run.sh /opt
RUN chmod a+x /opt/run.sh

CMD [ "/opt/run.sh" ]
