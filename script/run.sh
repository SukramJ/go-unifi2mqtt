#!/usr/bin/with-contenv bashio
# SPDX-License-Identifier: MIT
# Copyright (C) 2026 The go-unifi2mqtt Authors.
# Home Assistant add-on entrypoint for go-unifi2mqtt.
#
# Reads the user's add-on options (/data/options.json) via bashio, maps them
# onto the daemon's UNIFI_* environment variables, wires up Ingress, and
# finally exec's the binary so it becomes PID 1 and receives signals directly.
# The daemon ships no config file in the add-on image — every setting is
# supplied through UNIFI_* env here (main.go falls back to env-only when no
# config.yaml is found).
set -e

bashio::log.info "Starting go-unifi2mqtt add-on..."

# --- UniFi console (Network Integration API) ---
UNIFI_HOST="$(bashio::config 'unifi_host')"
export UNIFI_HOST
UNIFI_PORT="$(bashio::config 'unifi_port')"
export UNIFI_PORT
UNIFI_API_KEY="$(bashio::config 'unifi_api_key')"
export UNIFI_API_KEY
UNIFI_SITE="$(bashio::config 'unifi_site')"
export UNIFI_SITE
UNIFI_VERIFY_TLS="$(bashio::config 'unifi_verify_tls')"
export UNIFI_VERIFY_TLS
# A CA file turns verification on by itself, whatever unifi_verify_tls says.
if bashio::config.has_value 'unifi_ca_file'; then
  UNIFI_CA_FILE="$(bashio::config 'unifi_ca_file')"
  export UNIFI_CA_FILE
fi

# --- Classic API fallback (optional; needed for site health, client
#     blocking and WLAN toggles the official API does not expose) ---
UNIFI_CLASSIC_ENABLE="$(bashio::config 'classic_enable')"
export UNIFI_CLASSIC_ENABLE
if bashio::config.has_value 'classic_username'; then
  UNIFI_CLASSIC_USERNAME="$(bashio::config 'classic_username')"
  export UNIFI_CLASSIC_USERNAME
  UNIFI_CLASSIC_PASSWORD="$(bashio::config 'classic_password')"
  export UNIFI_CLASSIC_PASSWORD
fi

# --- MQTT ---
# TLS first, so the service branch below can switch it on when the
# Supervisor's broker announces TLS. mqtt_tls_ca / mqtt_tls_insecure apply
# to whichever broker is used, including the auto-discovered one.
UNIFI_MQTT_TLS="$(bashio::config 'mqtt_tls')"
export UNIFI_MQTT_TLS
UNIFI_MQTT_TLS_INSECURE="$(bashio::config 'mqtt_tls_insecure')"
export UNIFI_MQTT_TLS_INSECURE
if bashio::config.has_value 'mqtt_tls_ca'; then
  UNIFI_MQTT_TLS_CA="$(bashio::config 'mqtt_tls_ca')"
  export UNIFI_MQTT_TLS_CA
fi
# Zero-config: when mqtt_server is left empty, borrow the broker the
# Supervisor already knows about (the HA MQTT integration / core-mosquitto
# add-on) via the mqtt service. An explicit mqtt_server always wins.
# Until the service is offered the add-on waits.
if bashio::config.has_value 'mqtt_server'; then
  UNIFI_MQTT_SERVER="$(bashio::config 'mqtt_server')"
  export UNIFI_MQTT_SERVER
  UNIFI_MQTT_PORT="$(bashio::config 'mqtt_port')"
  export UNIFI_MQTT_PORT
  UNIFI_MQTT_LOGIN="$(bashio::config 'mqtt_login')"
  export UNIFI_MQTT_LOGIN
  UNIFI_MQTT_PASSWORD="$(bashio::config 'mqtt_password')"
  export UNIFI_MQTT_PASSWORD
else
  # After a power cut this add-on can start before the broker's.
  waited=0
  until bashio::services.available 'mqtt'; do
    if [ $((waited % 60)) -eq 0 ]; then
      bashio::log.warning "mqtt_server is empty and Home Assistant offers no MQTT service yet; waiting for it. For a broker of your own set mqtt_server."
    fi
    waited=$((waited + 5))
    sleep 5
  done
  bashio::log.info "mqtt_server empty; using the Home Assistant MQTT service."
  UNIFI_MQTT_SERVER="$(bashio::services 'mqtt' 'host')"
  export UNIFI_MQTT_SERVER
  UNIFI_MQTT_PORT="$(bashio::services 'mqtt' 'port')"
  export UNIFI_MQTT_PORT
  UNIFI_MQTT_LOGIN="$(bashio::services 'mqtt' 'username')"
  export UNIFI_MQTT_LOGIN
  UNIFI_MQTT_PASSWORD="$(bashio::services 'mqtt' 'password')"
  export UNIFI_MQTT_PASSWORD
  # The service's port is a TLS listener when it says ssl; dialling it in
  # plaintext would only fail. It never switches an explicit mqtt_tls off.
  if bashio::var.true "$(bashio::services 'mqtt' 'ssl')"; then
    export UNIFI_MQTT_TLS="true"
    mqtt_port_speaks_tls=1
  fi
fi
# With TLS switched on by hand, 1883 is the form's default (or the plain
# port of the borrowed broker) and not a choice: leave the port out, and
# the daemon takes 8883.
if [ "${UNIFI_MQTT_TLS}" = "true" ] && [ "${UNIFI_MQTT_PORT}" = "1883" ] && [ -z "${mqtt_port_speaks_tls:-}" ]; then
  unset UNIFI_MQTT_PORT
fi
UNIFI_MQTT_TOPIC="$(bashio::config 'mqtt_topic')"
export UNIFI_MQTT_TOPIC
UNIFI_MQTT_CLIENT_ID="$(bashio::config 'mqtt_client_id')"
export UNIFI_MQTT_CLIENT_ID
UNIFI_MQTT_MAINTENANCE="$(bashio::config 'mqtt_maintenance')"
export UNIFI_MQTT_MAINTENANCE
UNIFI_MQTT_STATS_INTERVAL="$(bashio::config 'mqtt_stats_interval')"
export UNIFI_MQTT_STATS_INTERVAL
# The maintenance restart is a graceful exit 0 that relies on something
# starting the process again. For an add-on that is only the
# Supervisor's per-add-on Watchdog switch: it reanimates a container that
# stopped (current Supervisor also on a clean exit), but it is off by
# default, the operator sets it in the UI, and this script cannot see it
# (no hassio_api). With the switch off a restart would be a stop, and
# /.dockerenv would otherwise make the daemon believe it is supervised —
# so the daemon refuses the MQTT restart at warn. Restart the add-on from
# Home Assistant instead.
export UNIFI_SUPERVISED=0
# The diagnostic reports (web UI → Diagnostics) live on the add-on's /data
# volume, so they survive a restart.
export UNIFI_DATA_DIR="/data"

# --- Home Assistant discovery ---
UNIFI_HASS_ENABLE="$(bashio::config 'hass_enable')"
export UNIFI_HASS_ENABLE
UNIFI_HASS_BASE_TOPIC="$(bashio::config 'hass_base_topic')"
export UNIFI_HASS_BASE_TOPIC
if bashio::config.has_value 'hass_birth_topic'; then
  UNIFI_HASS_BIRTH_TOPIC="$(bashio::config 'hass_birth_topic')"
  export UNIFI_HASS_BIRTH_TOPIC
fi
UNIFI_HASS_CLEANUP="$(bashio::config 'hass_cleanup')"
export UNIFI_HASS_CLEANUP

# --- Polling cadences (seconds) ---
UNIFI_REFRESH_DEVICES="$(bashio::config 'refresh_devices')"
export UNIFI_REFRESH_DEVICES
UNIFI_REFRESH_CLIENTS="$(bashio::config 'refresh_clients')"
export UNIFI_REFRESH_CLIENTS
UNIFI_REFRESH_HEALTH="$(bashio::config 'refresh_health')"
export UNIFI_REFRESH_HEALTH
UNIFI_REFRESH_STATIC="$(bashio::config 'refresh_static')"
export UNIFI_REFRESH_STATIC

# --- Client publication + filtering ---
# Off by default in the add-on schema: a busy network can otherwise create
# hundreds of Home Assistant entities on first start. The include/exclude
# lists below narrow it down to the clients an automation actually cares
# about. Empty lists mean "no restriction on this dimension".
UNIFI_CLIENTS_ENABLE="$(bashio::config 'clients_enable')"
export UNIFI_CLIENTS_ENABLE
UNIFI_CLIENTS_TYPES="$(bashio::config 'clients_types | join(",")')"
export UNIFI_CLIENTS_TYPES
UNIFI_CLIENTS_NETWORKS="$(bashio::config 'clients_networks | join(",")')"
export UNIFI_CLIENTS_NETWORKS
UNIFI_CLIENTS_VLANS="$(bashio::config 'clients_vlans | join(",")')"
export UNIFI_CLIENTS_VLANS
UNIFI_CLIENTS_SSIDS="$(bashio::config 'clients_ssids | join(",")')"
export UNIFI_CLIENTS_SSIDS
UNIFI_CLIENTS_INCLUDE_MACS="$(bashio::config 'clients_include_macs | join(",")')"
export UNIFI_CLIENTS_INCLUDE_MACS
UNIFI_CLIENTS_EXCLUDE_MACS="$(bashio::config 'clients_exclude_macs | join(",")')"
export UNIFI_CLIENTS_EXCLUDE_MACS
UNIFI_CLIENTS_EXCLUDE_GUESTS="$(bashio::config 'clients_exclude_guests')"
export UNIFI_CLIENTS_EXCLUDE_GUESTS
UNIFI_CLIENTS_MAX="$(bashio::config 'clients_max')"
export UNIFI_CLIENTS_MAX
UNIFI_CLIENTS_AWAY_TIMEOUT="$(bashio::config 'clients_away_timeout')"
export UNIFI_CLIENTS_AWAY_TIMEOUT
UNIFI_CLIENTS_SIGNAL_SENSOR="$(bashio::config 'clients_signal_sensor')"
export UNIFI_CLIENTS_SIGNAL_SENSOR

# --- Controls (write-back from Home Assistant) ---
# The master switch gates all of them; each one below then decides
# individually. The last three need the classic layer, and the daemon
# refuses to start if they are on without it.
UNIFI_CONTROLS_ENABLE="$(bashio::config 'controls_enable')"
export UNIFI_CONTROLS_ENABLE
UNIFI_CONTROLS_DEVICE_RESTART="$(bashio::config 'controls_device_restart')"
export UNIFI_CONTROLS_DEVICE_RESTART
UNIFI_CONTROLS_PORT_POWER_CYCLE="$(bashio::config 'controls_port_power_cycle')"
export UNIFI_CONTROLS_PORT_POWER_CYCLE
UNIFI_CONTROLS_GUEST_AUTHORIZE="$(bashio::config 'controls_guest_authorize')"
export UNIFI_CONTROLS_GUEST_AUTHORIZE
UNIFI_CONTROLS_DEVICE_LOCATE="$(bashio::config 'controls_device_locate')"
export UNIFI_CONTROLS_DEVICE_LOCATE
UNIFI_CONTROLS_CLIENT_BLOCK="$(bashio::config 'controls_client_block')"
export UNIFI_CONTROLS_CLIENT_BLOCK
UNIFI_CONTROLS_WLAN_ENABLE="$(bashio::config 'controls_wlan_enable')"
export UNIFI_CONTROLS_WLAN_ENABLE

# --- Misc ---
UNIFI_LANGUAGE="$(bashio::config 'language')"
export UNIFI_LANGUAGE
UNIFI_DEBUG="$(bashio::config 'debug')"
export UNIFI_DEBUG

# --- Diagnostic web UI / Ingress ---
# Bind to all interfaces on 8080 so the Supervisor's Ingress proxy can reach
# the UI (the daemon's 127.0.0.1 default is unreachable from the proxy). The
# SPA uses relative URLs, so it works behind the ingress path prefix.
UNIFI_WEB_ENABLE="$(bashio::config 'web_enable')"
export UNIFI_WEB_ENABLE
export UNIFI_WEB_BIND="0.0.0.0:8080"
# Ingress connects from the Supervisor's address and passes on the name Home
# Assistant is opened by, so the page answers any name from there.
export UNIFI_WEB_TRUSTED_PROXIES="172.30.32.2/32"
if bashio::config.has_value 'web_user'; then
  UNIFI_WEB_USER="$(bashio::config 'web_user')"
  export UNIFI_WEB_USER
fi
# Without a password the page serves Ingress only, also when a host port is
# mapped. The daemon refuses a user without a password and the reverse.
if bashio::config.has_value 'web_password'; then
  UNIFI_WEB_PASSWORD="$(bashio::config 'web_password')"
  export UNIFI_WEB_PASSWORD
else
  export UNIFI_WEB_ALLOWED_PEERS="172.30.32.2/32"
fi

bashio::log.info "Configuration prepared; UniFi: ${UNIFI_HOST}:${UNIFI_PORT}, MQTT: ${UNIFI_MQTT_SERVER}:${UNIFI_MQTT_PORT:-8883} (TLS: ${UNIFI_MQTT_TLS})"
bashio::log.info "Web UI bound to ${UNIFI_WEB_BIND} (served via Ingress)."

# Hand off to the daemon (becomes PID 1).
exec /usr/bin/unifi2mqtt
