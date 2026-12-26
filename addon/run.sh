#!/usr/bin/with-contenv bashio

# Passed through the environment so the password is not in the process list.
export MQTT_USERNAME="$(bashio::config 'mqtt_user')"
export MQTT_PASSWORD="$(bashio::config 'mqtt_password')"
mqtt_server="$(bashio::config 'mqtt_server')"

# Left-hand drive unless explicitly switched off.
if bashio::config.false 'left_hand_drive'; then
	export LEFT_HAND_DRIVE=false
fi
# Off unless explicitly switched on.
if bashio::config.true 'enable_raw_register_set'; then
	export MQTT_ENABLE_RAW_REGISTER_SET=true
fi

if bashio::config.true 'debug'; then
	echo Debug mode on - sleeping indefinitely
	sleep inf
fi

echo Starting phev2mqtt

# The gateway only needs the network, so it does not run as root.
exec s6-setuidgid nobody /opt/phev2mqtt \
	client \
	mqtt \
	--mqtt_server "tcp://${mqtt_server}/"
