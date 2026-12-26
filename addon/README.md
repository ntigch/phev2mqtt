# PHEV Home Assistant add-on

Runs the `phev2mqtt client mqtt` gateway as a local Home Assistant add-on. It builds
phev2mqtt from this fork (`ntigch/phev2mqtt`, at a fixed commit). The car
appears in Home Assistant via MQTT discovery.

## Before you start

 * The Home Assistant host must already be connected to the car's Wifi, and its MAC
   address registered with the car (see the main [README](../README.md)). Check that
   you can ping `192.168.8.46` from the host.
 * You need an MQTT broker, e.g. the Mosquitto broker add-on, with MQTT set up in Home
   Assistant.

## Install

Copy the files in this directory into a directory (e.g. `phev`) in your local add-ons:

| How you connect | Path |
|---|---|
| SSH into the main OS | `/usr/share/hassio/addons/local/phev` |
| Terminal add-on | `/addons/phev` (or the symlink `/root/addons/phev`) |
| `hassio_supervisor` docker container | `/data/addons/local/phev` |

Then refresh the add-on store, install **PHEV** from the local add-ons, and set the
options below before starting it. More about local add-ons:
https://developers.home-assistant.io/docs/add-ons/tutorial/

The `Dockerfile` builds the commit in its `PHEV2MQTT_REF` build arg, which changes with
each add-on version. To build something else, set it to a tag or commit.

The add-on runs on `aarch64` and `amd64`; Home Assistant no longer supports 32-bit systems.

## Options

| Option | Description |
|---|---|
| `mqtt_server` | Broker as `host:port`, without `tcp://`. On a docker install with the Mosquitto add-on this is often `172.30.32.1:1883` (it can differ per install). |
| `mqtt_user` / `mqtt_password` | MQTT login |
| `left_hand_drive` | On by default. Turn off if the car has its steering wheel on the right; it sets which side the `front_left` and `front_right` door topics report |
| `enable_raw_register_set` | Allow `phev/set/register/...`, which can write any register of the car. Off by default |
| `debug` | If on, the container just starts and sleeps, so you can open a shell in it and run `/opt/phev2mqtt` by hand, e.g. `/opt/phev2mqtt client watch` |

## Notes

 * MQTT state is retained, so entities keep their last known values when Home
   Assistant restarts. They show as unavailable while the car isn't connected.
 * The image contains a static build without the pcap decoder, so `decode pcap` is
   not available inside the add-on.

See [CHANGELOG.md](CHANGELOG.md) for changes between versions.
