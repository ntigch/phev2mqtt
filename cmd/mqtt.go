/*
Copyright © 2021 Ben Buxton <bbuxton@gmail.com>
Copyright © 2026 ntigch

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU General Public License as published by
the Free Software Foundation, either version 3 of the License, or
(at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
GNU General Public License for more details.

You should have received a copy of the GNU General Public License
along with this program. If not, see <http://www.gnu.org/licenses/>.
*/
package cmd

import (
	"encoding/hex"
	"fmt"
	"github.com/ntigch/phev2mqtt/client"
	"github.com/ntigch/phev2mqtt/protocol"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	log "github.com/sirupsen/logrus"
)

const defaultWifiRestartCmd = "sudo ip link set wlan0 down && sleep 3 && sudo ip link set wlan0 up"

// mqttCmd represents the mqtt command
var mqttCmd = &cobra.Command{
	Use:   "mqtt",
	Short: "Start an MQTT bridge.",
	Long: `Maintains a connected to the Phev (retry as needed) and also to an MQTT server.

Status data from the car is passed to the MQTT topics, and also some commands from MQTT
are sent to control certain aspects of the car. See the phev2mqtt Github page for
more details on the topics.
`,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		mc := &mqttClient{climate: new(climate), climateDuration: defaultClimateDuration}
		return mc.Run(cmd, args)
	},
}

// Tracks complete climate state as on and mode are separately
// sent by the car.
type climate struct {
	state *protocol.PreACState
	mode  *string
}

func (c *climate) setMode(m string) {
	c.mode = &m
}
func (c *climate) setState(state protocol.PreACState) {
	c.state = &state
}

func (c *climate) mqttStates() map[string]string {
	m := map[string]string{
		"/climate/state":      "off",
		"/climate/cool":       "off",
		"/climate/heat":       "off",
		"/climate/windscreen": "off",
	}
	if c.mode == nil || c.state == nil {
		return m
	}
	switch *c.state {
	case protocol.PreACOn:
		m["/climate/state"] = *c.mode
	case protocol.PreACOff, protocol.PreACOffMY18:
		{
			m["/climate/state"] = "off"
			return m
		}
	case protocol.PreACTerminated:
		{
			m["/climate/state"] = "terminated"
			return m
		}
	default:
		{
			m["/climate/state"] = "unknown"
			return m
		}
	}
	m["/climate/state"] = *c.mode
	switch *c.mode {
	case "cool":
		m["/climate/cool"] = "on"
	case "heat":
		m["/climate/heat"] = "on"
	case "windscreen":
		m["/climate/windscreen"] = "on"
	}
	return m
}

var lastWifiRestart time.Time

func restartWifi(cmd *cobra.Command) error {
	restartRetryTime := viper.GetDuration("wifi_restart_retry_time")

	if time.Now().Sub(lastWifiRestart) < restartRetryTime {
		return nil
	}
	defer func() {
		lastWifiRestart = time.Now()
	}()

	restartCommand := viper.GetString("wifi_restart_command")
	if restartCommand == "" {
		log.Debugf("wifi restart disabled")
		return nil
	}

	log.Debugf("Attempting to restart wifi")

	restartCmd := exec.Command("/bin/sh", "-c", restartCommand)

	stdoutStderr, err := restartCmd.CombinedOutput()
	if len(stdoutStderr) > 0 {
		log.Infof("Output from wifi restart: %s", stdoutStderr)
	}
	return err
}

type mqttClient struct {
	client         mqtt.Client
	options        *mqtt.ClientOptions
	mqttData       map[string]string
	updateInterval time.Duration

	// stateMu guards phev, lastVIN, carConnected, haPublishedDiscovery and
	// enabled, which are shared between the main loop and the MQTT callbacks.
	stateMu      sync.Mutex
	phev         *client.Client
	lastConnect  time.Time
	lastError    error
	lastVIN      string
	carConnected bool

	// Set to 1 while a periodic register update is in progress.
	updateInFlight int32

	prefix string

	haDiscovery          bool
	haDiscoveryPrefix    string
	haPublishedDiscovery bool

	climate *climate
	enabled bool
	// Duration code used when climate is switched on without one
	// (set/climate/duration). Guarded by stateMu.
	climateDuration byte

	// Accept set/register/<reg>, which can write any register of the car.
	rawRegisterSet bool
	// The car has its steering wheel on the left: swaps the positional
	// front_left and front_right door topics.
	leftHandDrive bool

	// Car commands from MQTT, run in order by runCommands so that slow
	// register writes don't block the MQTT client's message handling.
	commands chan carCommand
}

// A carCommand is a queued action to run against the car connection.
type carCommand struct {
	name string
	// The connection the command was received on. A command is never carried
	// over to a later one.
	phev *client.Client
	run  func(phev *client.Client) error
}

// Size of the car command queue. Commands beyond this are dropped.
const commandQueueSize = 16

// Delays between car connection attempts after consecutive failures.
const (
	minRetryDelay = time.Second
	maxRetryDelay = 10 * time.Second
)

func (m *mqttClient) topic(topic string) string {
	return fmt.Sprintf("%s%s", m.prefix, topic)
}

func (m *mqttClient) getPhev() *client.Client {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return m.phev
}

func (m *mqttClient) setPhev(c *client.Client) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.phev = c
}

func (m *mqttClient) isEnabled() bool {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return m.enabled
}

func (m *mqttClient) setEnabled(v bool) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.enabled = v
}

func (m *mqttClient) getClimateDuration() byte {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return m.climateDuration
}

func (m *mqttClient) setClimateDuration(d byte) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.climateDuration = d
}

func (m *mqttClient) isCarConnected() bool {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return m.carConnected
}

func (m *mqttClient) setCarConnected(v bool) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.carConnected = v
}

func (m *mqttClient) getVIN() string {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return m.lastVIN
}

func (m *mqttClient) setVIN(vin string) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.lastVIN = vin
}

// Forget that discovery was published, so it is sent again.
func (m *mqttClient) resetDiscovery() {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.haPublishedDiscovery = false
}

func (m *mqttClient) Run(cmd *cobra.Command, args []string) error {
	log.Infof("phev2mqtt %s", version())
	m.setEnabled(true) // Default.

	mqttServer := viper.GetString("mqtt_server")
	mqttUsername := viper.GetString("mqtt_username")
	mqttPassword := viper.GetString("mqtt_password")
	mqttDisableSet := viper.GetBool("mqtt_disable_register_set_command")
	m.prefix = viper.GetString("mqtt_topic_prefix")
	m.haDiscovery = viper.GetBool("ha_discovery")
	m.haDiscoveryPrefix = viper.GetString("ha_discovery_prefix")
	m.updateInterval = viper.GetDuration("update_interval")
	wifiRestartTime := viper.GetDuration("wifi_restart_time")
	restartCommand := viper.GetString("wifi_restart_command")
	m.rawRegisterSet = viper.GetBool("mqtt_enable_raw_register_set")
	m.leftHandDrive = viper.GetBool("left_hand_drive")

	if restartCommand == "" {
		log.Infof("WiFi restart disabled")
	}

	m.resetDiscovery()
	m.lastError = nil
	// Count "no connection for this long" from startup.
	m.lastConnect = time.Now()

	if mqttDisableSet {
		log.Info("Setting vechicle registers via MQTT is disabled")
	}
	m.mqttData = map[string]string{}
	m.commands = make(chan carCommand, commandQueueSize)
	go m.runCommands()

	// Subscriptions and retained state must be re-established on every
	// (re)connection - a broker restart silently drops both.
	onConnect := func(mqtt_client mqtt.Client) {
		log.Info("Connected to MQTT broker")
		topics := []string{m.topic("/connection"), m.topic("/settings/#"), m.haDiscoveryPrefix + "/status"}
		if !mqttDisableSet {
			topics = append(topics, m.topic("/set/#"))
		}
		for _, t := range topics {
			if err := subscribeWithRetry(mqtt_client, t); err != nil {
				// Without its subscriptions the gateway can't be controlled.
				// Drop the connection so auto-reconnect runs this handler again.
				log.Errorf("Giving up subscribing to %s: %v; reconnecting", t, err)
				mqtt_client.Disconnect(250)
				return
			}
		}
		availability := "offline"
		if m.isCarConnected() {
			availability = "online"
		}
		mqtt_client.Publish(m.topic("/available"), 0, true, availability)
		mqtt_client.Publish(m.topic("/climate/duration"), 0, true, climateDurationMinutes(m.getClimateDuration()))
		// Earlier versions retained the VIN and Wifi name registers on the
		// broker; remove them.
		for _, r := range []byte{protocol.VINRegister, protocol.WIFISSIDRegister} {
			mqtt_client.Publish(m.topic(fmt.Sprintf("/register/%02x", r)), 0, true, "")
		}
		m.resetDiscovery()
		m.republishDiscovery()
	}

	m.options = mqtt.NewClientOptions().
		AddBroker(mqttServer).
		SetClientID("phev2mqtt").
		SetUsername(mqttUsername).
		SetPassword(mqttPassword).
		SetAutoReconnect(true).
		SetDefaultPublishHandler(m.handleIncomingMqtt).
		SetOnConnectHandler(onConnect).
		SetWill(m.topic("/available"), "offline", 0, true)

	m.client = mqtt.NewClient(m.options)
	if token := m.client.Connect(); token.Wait() && token.Error() != nil {
		return token.Error()
	}

	retryDelay := minRetryDelay
	for {
		delay := minRetryDelay
		if m.isEnabled() {
			lastConnect := m.lastConnect
			if err := m.handlePhev(cmd); err != nil {
				// Do not flood the log with the same messages every second
				if m.lastError == nil || m.lastError.Error() != err.Error() {
					log.Error(err)
					m.lastError = err
				}
			}
			if m.lastConnect != lastConnect {
				// The car was connected for a while; reconnect quickly.
				retryDelay = minRetryDelay
			} else {
				// Back off while the car is unreachable.
				delay = retryDelay
				retryDelay = min(2*retryDelay, maxRetryDelay)
			}
			// Publish as offline if last connection was >30s ago.
			if time.Now().Sub(m.lastConnect) > 30*time.Second {
				m.client.Publish(m.topic("/available"), 0, true, "offline")
			}
			// Restart Wifi interface if > wifi_restart_time.
			if wifiRestartTime > 0 && time.Now().Sub(m.lastConnect) > wifiRestartTime {
				if err := restartWifi(cmd); err != nil {
					log.Errorf("Error restarting wifi: %v", err)
				}
			}
		} else {
			retryDelay = minRetryDelay
		}

		time.Sleep(delay)
	}
}

// Subscribe to a topic, retrying a few times on failure.
func subscribeWithRetry(c mqtt.Client, topic string) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(2 * time.Second)
		}
		token := c.Subscribe(topic, 0, nil)
		if token.Wait() && token.Error() != nil {
			err = token.Error()
			log.Errorf("Error subscribing to %s (attempt %d): %v", topic, attempt+1, err)
			continue
		}
		return nil
	}
	return err
}

// Republish Home Assistant discovery, if the VIN is already known.
func (m *mqttClient) republishDiscovery() {
	vin := m.getVIN()
	if vin == "" {
		return
	}
	m.publishHomeAssistantDiscovery(vin, m.prefix, "Phev")
}

// Publish a state topic. State is retained so that Home Assistant shows the
// last known values after it restarts; /available tells it when they are stale.
func (m *mqttClient) publish(topic, payload string) {
	m.client.Publish(m.topic(topic), 0, true, payload)
	m.mqttData[topic] = payload
}

// Queue a command to run against the car. Never blocks: if the queue is
// full the command is dropped.
func (m *mqttClient) enqueue(name string, run func(phev *client.Client) error) {
	select {
	case m.commands <- carCommand{name: name, phev: m.getPhev(), run: run}:
	default:
		log.Warnf("Car command queue full, dropping %s", name)
	}
}

// Run queued car commands one at a time, on the current car connection.
func (m *mqttClient) runCommands() {
	for c := range m.commands {
		if c.phev == nil || c.phev != m.getPhev() {
			log.Warnf("Not connected to the car, dropping %s", c.name)
			continue
		}
		if err := c.run(c.phev); err != nil {
			log.Warnf("Error running %s: %v", c.name, err)
		}
	}
}

// Return a command that sets the given registers in order.
func setRegisters(regs ...regValue) func(*client.Client) error {
	return func(phev *client.Client) error {
		for _, r := range regs {
			if err := phev.SetRegister(r.register, r.value); err != nil {
				return fmt.Errorf("setting register 0x%02x: %w", r.register, err)
			}
		}
		return nil
	}
}

func (m *mqttClient) handleIncomingMqtt(mqtt_client mqtt.Client, msg mqtt.Message) {
	log.Debugf("Topic: [%s] Payload: [%s]", msg.Topic(), msg.Payload())

	// A retained command would run again on every reconnect to the broker.
	// Only the climate duration is a setting that is meant to be retained.
	if msg.Retained() && strings.HasPrefix(msg.Topic(), m.topic("/set/")) && msg.Topic() != m.topic("/set/climate/duration") {
		log.Warnf("Ignoring retained command on [%s]", msg.Topic())
		return
	}
	if msg.Topic() == m.topic("/set/climate/duration") {
		// Handled without the car: it only changes a setting, and the
		// retained value arrives at startup before the car is connected.
		d, err := parseClimateDuration(strings.ToLower(strings.TrimSpace(string(msg.Payload()))))
		if err != nil {
			log.Errorf("%v", err)
			return
		}
		m.setClimateDuration(d)
		m.client.Publish(m.topic("/climate/duration"), 0, true, climateDurationMinutes(d))
		return
	}
	phev := m.getPhev()
	needsCar := msg.Topic() != m.haDiscoveryPrefix+"/status" && msg.Topic() != m.topic("/connection")
	if phev == nil && needsCar {
		log.Warnf("Not yet connected to the car, ignoring message on [%s]", msg.Topic())
		return
	}
	if msg.Topic() == m.haDiscoveryPrefix+"/status" {
		// Home Assistant birth message - it has restarted, so needs
		// the discovery configs and availability republished.
		if strings.ToLower(string(msg.Payload())) == "online" {
			m.resetDiscovery()
			m.republishDiscovery()
			if m.isCarConnected() {
				m.client.Publish(m.topic("/available"), 0, true, "online")
			}
		}
	} else if strings.HasPrefix(msg.Topic(), m.topic("/set/register/")) {
		if !m.rawRegisterSet {
			log.Warnf("Ignoring [%s]: raw register writes are off (--mqtt_enable_raw_register_set)", msg.Topic())
			return
		}
		reg, err := parseRegisterSet(strings.TrimPrefix(msg.Topic(), m.topic("/set/register/")), string(msg.Payload()))
		if err != nil {
			log.Warnf("Bad register command on [%s]: %v", msg.Topic(), err)
			return
		}
		m.enqueue(msg.Topic(), setRegisters(reg))
	} else if msg.Topic() == m.topic("/connection") {
		payload := strings.ToLower(string(msg.Payload()))
		closeCar := func() {
			if phev := m.getPhev(); phev != nil {
				phev.Close()
			}
		}
		switch payload {
		case "off":
			// Disable first: handlePhev checks this after publishing its client.
			m.setEnabled(false)
			closeCar()
			m.client.Publish(m.topic("/available"), 0, true, "offline")
		case "on":
			m.setEnabled(true)
		case "restart":
			m.setEnabled(true)
			m.client.Publish(m.topic("/available"), 0, true, "offline")
			closeCar()
		}
	} else if msg.Topic() == m.topic("/set/parkinglights") {
		values := map[string]byte{"on": 0x1, "off": 0x2}
		if v, ok := values[strings.ToLower(string(msg.Payload()))]; ok {
			m.enqueue(msg.Topic(), setRegisters(regValue{0xb, []byte{v}}))
		}
	} else if msg.Topic() == m.topic("/set/headlights") {
		values := map[string]byte{"on": 0x1, "off": 0x2}
		if v, ok := values[strings.ToLower(string(msg.Payload()))]; ok {
			m.enqueue(msg.Topic(), setRegisters(regValue{0xa, []byte{v}}))
		}
	} else if msg.Topic() == m.topic("/set/cancelchargetimer") {
		m.enqueue(msg.Topic(), setRegisters(
			regValue{0x17, []byte{0x1}},
			regValue{0x17, []byte{0x11}},
		))
	} else if strings.HasPrefix(msg.Topic(), m.topic("/set/climate/state")) {
		payload := strings.ToLower(string(msg.Payload()))
		if payload == "reset" {
			m.enqueue("Pre-AC termination ack", setRegisters(regValue{protocol.SetAckPreACTermRegister, []byte{0x1}}))
		}
	} else if strings.HasPrefix(msg.Topic(), m.topic("/set/climate/")) {
		topic := msg.Topic()
		payload := strings.ToLower(string(msg.Payload()))

		parts := strings.Split(topic, "/")
		mode, duration, err := parseClimate(parts[len(parts)-1], payload, m.getClimateDuration())
		if err != nil {
			log.Errorf("%v", err)
			return
		}

		m.enqueue(topic, func(phev *client.Client) error {
			switch year := phev.ModelYear(); year {
			case client.ModelYear14:
				// Set the AC mode first, then enable/disable the AC.
				acEnabled := byte(0x02)
				if mode == 0x0 {
					acEnabled = 0x01
				}
				return setRegisters(
					regValue{protocol.SetACModeRegisterMY14, climatePayloadMY14(mode, duration)},
					regValue{protocol.SetACEnabledRegisterMY14, []byte{acEnabled}},
				)(phev)
			case client.ModelYear18, client.ModelYear24:
				return setRegisters(regValue{protocol.SetACModeRegisterMY18, climatePayloadMY18(mode, duration)})(phev)
			default:
				return fmt.Errorf("model year not known yet")
			}
		})
	} else if msg.Topic() == m.topic("/settings/dump") {
		log.Infof("CURRENT_SETTINGS:")
		log.Infof("\n%s", phev.Settings.Dump())
		phev.Settings.Clear()
	} else {
		log.Errorf("Unknown topic from mqtt: %s", msg.Topic())
	}
}

// parseRegisterSet parses the register from the topic and the value from the
// payload of a set/register command, both in hex.
func parseRegisterSet(register, value string) (regValue, error) {
	reg, err := hex.DecodeString(register)
	if err != nil || len(reg) != 1 {
		return regValue{}, fmt.Errorf("register must be one hex byte")
	}
	data, err := hex.DecodeString(value)
	if err != nil || len(data) == 0 || len(data) > client.MaxRegisterData {
		return regValue{}, fmt.Errorf("value must be 1 to %d hex bytes", client.MaxRegisterData)
	}
	return regValue{reg[0], data}, nil
}

func (m *mqttClient) handlePhev(cmd *cobra.Command) error {
	address := viper.GetString("address")
	phev, err := client.New(client.AddressOption(address))
	if err != nil {
		return err
	}
	if err := phev.Connect(); err != nil {
		return err
	}
	// A connection that outlives this attempt keeps pinging the car and
	// occupies its single client slot, blocking all future reconnects.
	defer phev.Close()

	if err := phev.Start(); err != nil {
		return err
	}
	// Commands are accepted only while this session runs.
	m.setPhev(phev)
	defer m.setPhev(nil)
	if !m.isEnabled() {
		return nil // Switched off while connecting.
	}
	m.setCarConnected(true)
	m.client.Publish(m.topic("/available"), 0, true, "online")

	m.lastError = nil

	defer func() {
		m.setCarConnected(false)
		m.lastConnect = time.Now()
	}()

	var encodingErrorCount = 0
	var lastEncodingError time.Time

	updaterTicker := time.NewTicker(m.updateInterval)
	// A session whose security keys have drifted out of sync keeps the TCP
	// connection alive (the car answers every ping with BAD ENCODING) but
	// never sends valid register data again. Reconnect if that happens. A
	// healthy car answers our periodic update request, so valid data arrives
	// at least once per update interval.
	staleAfter := m.updateInterval + time.Minute
	if staleAfter < 2*time.Minute {
		staleAfter = 2 * time.Minute
	}
	lastData := time.Now()
	watchdog := time.NewTicker(10 * time.Second)
	defer watchdog.Stop()
	for {
		select {
		case <-watchdog.C:
			if time.Since(lastData) > staleAfter {
				updaterTicker.Stop()
				return fmt.Errorf("No valid data from the car for %v; reconnecting", staleAfter)
			}
		case <-updaterTicker.C:
			// Run in the background: waiting for the ack here would stall
			// the Recv loop. Skip the tick if the last update is still going.
			if atomic.CompareAndSwapInt32(&m.updateInFlight, 0, 1) {
				go func() {
					defer atomic.StoreInt32(&m.updateInFlight, 0)
					if err := phev.SetRegister(0x6, []byte{0x3}); err != nil {
						log.Debugf("Error requesting register update: %v", err)
					}
				}()
			}
		case msg, ok := <-phev.Recv:
			if !ok {
				log.Infof("Connection closed.")
				updaterTicker.Stop()
				return fmt.Errorf("Connection closed.")
			}
			switch msg.Type {
			case protocol.CmdInBadEncoding:
				if time.Now().Sub(lastEncodingError) > 15*time.Second {
					encodingErrorCount = 0
				}
				if encodingErrorCount > 50 {
					updaterTicker.Stop()
					return fmt.Errorf("Disconnecting due to too many errors")
				}
				encodingErrorCount += 1
				lastEncodingError = time.Now()
			case protocol.CmdInResp:
				lastData = time.Now()
				if msg.Ack != protocol.Request {
					break
				}
				m.publishRegister(msg)
				if err := phev.Ack(msg); err != nil {
					updaterTicker.Stop()
					return err
				}
			}
		}
	}
}

// Only letters and digits; RegisterVIN yields up to 17 of them.
var validVIN = regexp.MustCompile(`^[A-Za-z0-9]{1,17}$`)

var boolOnOff = map[bool]string{
	false: "off",
	true:  "on",
}
var boolOpen = map[bool]string{
	false: "closed",
	true:  "open",
}

func (m *mqttClient) publishRegister(msg *protocol.PhevMessage) {
	// The VIN and Wifi name are not published as raw registers.
	if !msg.Sensitive() {
		m.publish(fmt.Sprintf("/register/%02x", msg.Register), hex.EncodeToString(msg.Data))
	}
	switch reg := msg.Reg.(type) {
	case *protocol.RegisterVIN:
		// The VIN ends up in topics and JSON, so only accept a well formed one.
		if !validVIN.MatchString(reg.VIN) {
			log.Warnf("Ignoring malformed VIN from the car")
			return
		}
		m.setVIN(reg.VIN)
		m.publish("/vin", reg.VIN)
		m.publishHomeAssistantDiscovery(reg.VIN, m.prefix, "Phev")
		m.publish("/registrations", fmt.Sprintf("%d", reg.Registrations))
	case *protocol.RegisterECUVersion:
		m.publish("/ecuversion", reg.Version)
	case *protocol.RegisterACMode:
		m.climate.setMode(reg.Mode)
		for t, p := range m.climate.mqttStates() {
			m.publish(t, p)
		}
	case *protocol.RegisterPreACState:
		m.climate.setState(reg.State)
		for t, p := range m.climate.mqttStates() {
			m.publish(t, p)
		}
	case *protocol.RegisterChargeStatus:
		m.publish("/charge/charging", boolOnOff[reg.Charging])
		if reg.Remaining < 1000 {
			m.publish("/charge/remaining", fmt.Sprintf("%d", reg.Remaining))
		} else {
			log.Debugf("Ignoring charge remanining reading: %v", reg.Remaining)
			if cache := m.mqttData["/charge/remaining"]; cache != "" {
				m.publish("/charge/remaining", cache)
				log.Debugf("Publishing last best known charge remaining reading: %v", cache)
			}
		}
	case *protocol.RegisterDoorStatus:
		m.publish("/door/locked", boolOpen[!reg.Locked])
		m.publish("/door/rear_left", boolOpen[reg.RearLeft])
		m.publish("/door/rear_right", boolOpen[reg.RearRight])
		left, right := reg.FrontPassenger, reg.Driver
		if m.leftHandDrive {
			left, right = right, left
		}
		m.publish("/door/front_left", boolOpen[left])
		m.publish("/door/front_right", boolOpen[right])
		m.publish("/door/driver", boolOpen[reg.Driver])
		m.publish("/door/front_passenger", boolOpen[reg.FrontPassenger])
		m.publish("/door/bonnet", boolOpen[reg.Bonnet])
		m.publish("/door/boot", boolOpen[reg.Boot])
		m.publish("/lights/head", boolOnOff[reg.Headlights])
	case *protocol.RegisterBatteryLevel:
		if (reg.Level > 1) && (reg.Level < 255) {
			m.publish("/battery/level", fmt.Sprintf("%d", reg.Level))
		} else {
			if cache := m.mqttData["/battery/level"]; cache != "" {
				m.publish("/battery/level", cache)
				log.Debugf("Ignoring battery level reading: %v, publishing last best known: %v", reg.Level, cache)
			}
		}
		m.publish("/lights/parking", boolOnOff[reg.ParkingLights])
	case *protocol.RegisterLightStatus:
		m.publish("/lights/interior", boolOnOff[reg.Interior])
		m.publish("/lights/hazard", boolOnOff[reg.Hazard])
	case *protocol.RegisterChargePlug:
		if reg.Connected {
			m.publish("/charge/plug", "connected")
		} else {
			m.publish("/charge/plug", "unplugged")
		}
	}
}

// Publish home assistant discovery message.
// Uses the vehicle VIN, so sent after VIN discovery.
func (m *mqttClient) publishHomeAssistantDiscovery(vin, topic, name string) {

	if !m.haDiscovery {
		return
	}
	m.stateMu.Lock()
	already := m.haPublishedDiscovery
	m.haPublishedDiscovery = true
	m.stateMu.Unlock()
	if already {
		return
	}
	for topic, d := range discoveryConfigs(m.haDiscoveryPrefix, vin, topic, name) {
		if token := m.client.Publish(topic, 0, true, d); token.Wait() && token.Error() != nil {
			log.Error(token.Error())
		}
	}
	// Remove entities that are no longer provided, so they disappear from
	// Home Assistant instead of lingering from an earlier retained config.
	for _, topic := range obsoleteDiscoveryTopics(m.haDiscoveryPrefix, vin) {
		if token := m.client.Publish(topic, 0, true, ""); token.Wait() && token.Error() != nil {
			log.Error(token.Error())
		}
	}
}

// obsoleteDiscoveryTopics lists discovery topics of removed entities. An
// empty retained payload on them makes Home Assistant delete the entity.
func obsoleteDiscoveryTopics(discoveryPrefix, vin string) []string {
	return []string{
		// "Restart Wifi connection" button: it only dropped the car session,
		// which reconnects by itself, and never restarted the Wifi.
		fmt.Sprintf("%s/button/%s_reconnect_wifi/config", discoveryPrefix, vin),
	}
}

// discoveryConfigs returns the Home Assistant discovery config payloads,
// keyed by their discovery topic.
func discoveryConfigs(discoveryPrefix, vin, topic, name string) map[string]string {
	discoveryData := map[string]string{
		// Doors.
		"%s/binary_sensor/%s_door_locked/config": `{
		"device_class": "lock",
		"name": "__NAME__ Locked",
		"state_topic": "~/door/locked",
		"payload_off": "closed",
		"payload_on": "open",
		"avty_t": "~/available",
		"unique_id": "__VIN___door_locked",
		"device": {
			"name": "PHEV __VIN__",
			"identifiers": ["phev-__VIN__"],
			"manufacturer": "Mitsubishi",
			"model": "Outlander PHEV"},
		"~": "__TOPIC__"}`,
		"%s/binary_sensor/%s_door_bonnet/config": `{
		"device_class": "door",
		"name": "__NAME__ Bonnet",
		"state_topic": "~/door/bonnet",
		"payload_off": "closed",
		"payload_on": "open",
		"avty_t": "~/available",
		"unique_id": "__VIN___door_bonnet",
		"device": {
			"name": "PHEV __VIN__",
			"identifiers": ["phev-__VIN__"],
			"manufacturer": "Mitsubishi",
			"model": "Outlander PHEV"},
		"~": "__TOPIC__"}`,
		"%s/binary_sensor/%s_door_boot/config": `{
		"device_class": "door",
		"name": "__NAME__ Boot",
		"state_topic": "~/door/boot",
		"payload_off": "closed",
		"payload_on": "open",
		"avty_t": "~/available",
		"unique_id": "__VIN___door_boot",
		"dev": {
			"name": "PHEV __VIN__",
			"identifiers": ["phev-__VIN__"],
			"manufacturer": "Mitsubishi",
			"model": "Outlander PHEV"
		},
		"~": "__TOPIC__"}`,
		"%s/binary_sensor/%s_door_front_passenger/config": `{
		"device_class": "door",
		"name": "__NAME__ Front Passenger Door",
		"state_topic": "~/door/front_passenger",
		"payload_off": "closed",
		"payload_on": "open",
		"avty_t": "~/available",
		"unique_id": "__VIN___door_front_passenger",
		"dev": {
			"name": "PHEV __VIN__",
			"identifiers": ["phev-__VIN__"],
			"manufacturer": "Mitsubishi",
			"model": "Outlander PHEV"
		},
		"~": "__TOPIC__"}`,
		"%s/binary_sensor/%s_door_driver/config": `{
		"device_class": "door",
		"name": "__NAME__ Driver Door",
		"state_topic": "~/door/driver",
		"payload_off": "closed",
		"payload_on": "open",
		"avty_t": "~/available",
		"unique_id": "__VIN___door_driver",
		"dev": {
			"name": "PHEV __VIN__",
			"identifiers": ["phev-__VIN__"],
			"manufacturer": "Mitsubishi",
			"model": "Outlander PHEV"
		},
		"~": "__TOPIC__"}`,
		"%s/binary_sensor/%s_door_rear_left/config": `{
		"device_class": "door",
		"name": "__NAME__ Rear Left Door",
		"state_topic": "~/door/rear_left",
		"payload_off": "closed",
		"payload_on": "open",
		"avty_t": "~/available",
		"unique_id": "__VIN___door_rear_left",
		"dev": {
			"name": "PHEV __VIN__",
			"identifiers": ["phev-__VIN__"],
			"manufacturer": "Mitsubishi",
			"model": "Outlander PHEV"
		},
		"~": "__TOPIC__"}`,
		"%s/binary_sensor/%s_door_rear_right/config": `{
		"device_class": "door",
		"name": "__NAME__ Rear Right Door",
		"state_topic": "~/door/rear_right",
		"payload_off": "closed",
		"payload_on": "open",
		"avty_t": "~/available",
		"unique_id": "__VIN___door_rear_right",
		"dev": {
			"name": "PHEV __VIN__",
			"identifiers": ["phev-__VIN__"],
			"manufacturer": "Mitsubishi",
			"model": "Outlander PHEV"
		},
		"~": "__TOPIC__"}`,

		// Battery and charging
		"%s/sensor/%s_battery_level/config": `{
		"device_class": "battery",
		"name": "__NAME__ Battery",
		"state_topic": "~/battery/level",
		"state_class": "measurement",
		"unit_of_measurement": "%",
		"avty_t": "~/available",
		"unique_id": "__VIN___battery_level",
		"dev": {
			"name": "PHEV __VIN__",
			"identifiers": ["phev-__VIN__"],
			"manufacturer": "Mitsubishi",
			"model": "Outlander PHEV"
		},
		"~": "__TOPIC__"}`,
		"%s/sensor/%s_battery_charge_remaining/config": `{
		"name": "__NAME__ Charge Remaining",
		"state_topic": "~/charge/remaining",
		"unit_of_measurement": "min",
		"avty_t": "~/available",
		"unique_id": "__VIN___battery_charge_remaining",
		"dev": {
			"name": "PHEV __VIN__",
			"identifiers": ["phev-__VIN__"],
			"manufacturer": "Mitsubishi",
			"model": "Outlander PHEV"
		},
		"~": "__TOPIC__"}`,
		"%s/binary_sensor/%s_charger_connected/config": `{
		"device_class": "plug",
		"name": "__NAME__ Charger Connected",
		"state_topic": "~/charge/plug",
		"payload_on": "connected",
		"payload_off": "unplugged",
		"avty_t": "~/available",
		"unique_id": "__VIN___charger_connected",
		"dev": {
			"name": "PHEV __VIN__",
			"identifiers": ["phev-__VIN__"],
			"manufacturer": "Mitsubishi",
			"model": "Outlander PHEV"
		},
		"~": "__TOPIC__"}`,
		"%s/binary_sensor/%s_battery_charging/config": `{
		"device_class": "battery_charging",
		"name": "__NAME__ Charging",
		"state_topic": "~/charge/charging",
		"payload_on": "on",
		"payload_off": "off",
		"avty_t": "~/available",
		"unique_id": "__VIN___battery_charging",
		"dev": {
			"name": "PHEV __VIN__",
			"identifiers": ["phev-__VIN__"],
			"manufacturer": "Mitsubishi",
			"model": "Outlander PHEV"
		},
		"~": "__TOPIC__"}`,
		"%s/switch/%s_cancel_charge_timer/config": `{
		"name": "__NAME__ Disable Charge Timer",
		"icon": "mdi:timer-off",
		"state_topic": "~/charge/charging",
		"command_topic": "~/set/cancelchargetimer",
		"payload_on": "on",
		"payload_off": "off",
		"avty_t": "~/available",
		"unique_id": "__VIN___cancel_charge_timer",
		"dev": {
			"name": "PHEV __VIN__",
			"identifiers": ["phev-__VIN__"],
			"manufacturer": "Mitsubishi",
			"model": "Outlander PHEV"
		},
		"~": "__TOPIC__"}`,
		// Climate
		"%s/switch/%s_climate_heat/config": `{
		"name": "__NAME__ Heat",
		"icon": "mdi:weather-sunny",
		"state_topic": "~/climate/heat",
		"command_topic": "~/set/climate/heat",
		"payload_off": "off",
		"payload_on": "on",
		"avty_t": "~/available",
		"unique_id": "__VIN___climate_heat",
		"dev": {
			"name": "PHEV __VIN__",
			"identifiers": ["phev-__VIN__"],
			"manufacturer": "Mitsubishi",
			"model": "Outlander PHEV"
		},
		"~": "__TOPIC__"}`,
		"%s/switch/%s_climate_cool/config": `{
		"name": "__NAME__ cool",
		"icon": "mdi:air-conditioner",
		"state_topic": "~/climate/cool",
		"command_topic": "~/set/climate/cool",
		"payload_off": "off",
		"payload_on": "on",
		"avty_t": "~/available",
		"unique_id": "__VIN___climate_cool",
		"dev": {
			"name": "PHEV __VIN__",
			"identifiers": ["phev-__VIN__"],
			"manufacturer": "Mitsubishi",
			"model": "Outlander PHEV"
		},
		"~": "__TOPIC__"}`,
		"%s/switch/%s_climate_windscreen/config": `{
		"name": "__NAME__ windscreen",
		"state_topic": "~/climate/windscreen",
		"command_topic": "~/set/climate/windscreen",
		"payload_off": "off",
		"payload_on": "on",
		"avty_t": "~/available",
		"unique_id": "__VIN___climate_windscreen",
		"dev": {
			"name": "PHEV __VIN__",
			"identifiers": ["phev-__VIN__"],
			"manufacturer": "Mitsubishi",
			"model": "Outlander PHEV"
		},
		"icon": "mdi:car-defrost-front",
		"~": "__TOPIC__"}`,
		"%s/select/%s_climate_on/config": `{
				"name": "__NAME__ climate state",
				"state_topic": "~/climate/state",
				"command_topic": "~/set/climate/mode",
				"options": [ "off", "heat", "cool", "windscreen"],
				"value_template": "{{ value if value in ['off', 'heat', 'cool', 'windscreen'] else 'off' }}",
				"avty_t": "~/available",
				"unique_id": "__VIN___climate_on",
		"dev": {
			"name": "PHEV __VIN__",
			"identifiers": ["phev-__VIN__"],
			"manufacturer": "Mitsubishi",
			"model": "Outlander PHEV"
		},
				"icon": "mdi:car-seat-heater",
				"~": "__TOPIC__"}`,
		"%s/sensor/%s_climate_status/config": `{
		"name": "__NAME__ climate status",
		"icon": "mdi:car-seat-heater",
		"state_topic": "~/climate/state",
		"avty_t": "~/available",
		"unique_id": "__VIN___climate_status",
		"dev": {
			"name": "PHEV __VIN__",
			"identifiers": ["phev-__VIN__"],
			"manufacturer": "Mitsubishi",
			"model": "Outlander PHEV"
		},
		"~": "__TOPIC__"}`,
		"%s/select/%s_climate_duration/config": `{
		"name": "__NAME__ climate duration",
		"icon": "mdi:timer-outline",
		"state_topic": "~/climate/duration",
		"command_topic": "~/set/climate/duration",
		"options": ["10", "20", "30"],
		"retain": true,
		"unique_id": "__VIN___climate_duration",
		"dev": {
			"name": "PHEV __VIN__",
			"identifiers": ["phev-__VIN__"],
			"manufacturer": "Mitsubishi",
			"model": "Outlander PHEV"
		},
		"~": "__TOPIC__"}`,
		// Lights.
		"%s/light/%s_parkinglights/config": `{
		"name": "__NAME__ Park Lights",
		"icon": "mdi:car-parking-lights",
		"state_topic": "~/lights/parking",
		"command_topic": "~/set/parkinglights",
		"payload_off": "off",
		"payload_on": "on",
		"avty_t": "~/available",
		"unique_id": "__VIN___parkinglights",
		"dev": {
			"name": "PHEV __VIN__",
			"identifiers": ["phev-__VIN__"],
			"manufacturer": "Mitsubishi",
			"model": "Outlander PHEV"
		},
		"~": "__TOPIC__"}`,
		"%s/light/%s_headlights/config": `{
		"name": "__NAME__ Head Lights",
		"icon": "mdi:car-light-dimmed",
		"state_topic": "~/lights/head",
		"command_topic": "~/set/headlights",
		"payload_off": "off",
		"payload_on": "on",
		"avty_t": "~/available",
		"unique_id": "__VIN___headlights",
		"dev": {
			"name": "PHEV __VIN__",
			"identifiers": ["phev-__VIN__"],
			"manufacturer": "Mitsubishi",
			"model": "Outlander PHEV"
		},
		"~": "__TOPIC__"}`,
		"%s/binary_sensor/%s_interiorlights/config": `{
		"device_class": "light",
		"name": "__NAME__ Interior Lights",
		"icon": "mdi:lightbulb",
		"state_topic": "~/lights/interior",
		"payload_off": "off",
		"payload_on": "on",
		"avty_t": "~/available",
		"unique_id": "__VIN___interiorlights",
		"dev": {
			"name": "PHEV __VIN__",
			"identifiers": ["phev-__VIN__"],
			"manufacturer": "Mitsubishi",
			"model": "Outlander PHEV"
		},
		"~": "__TOPIC__"}`,
		"%s/binary_sensor/%s_hazardlights/config": `{
		"device_class": "light",
		"name": "__NAME__ Hazard Lights",
		"icon": "mdi:hazard-lights",
		"state_topic": "~/lights/hazard",
		"payload_off": "off",
		"payload_on": "on",
		"avty_t": "~/available",
		"unique_id": "__VIN___hazardlights",
		"dev": {
			"name": "PHEV __VIN__",
			"identifiers": ["phev-__VIN__"],
			"manufacturer": "Mitsubishi",
			"model": "Outlander PHEV"
		},
		"~": "__TOPIC__"}`,
	}
	mappings := map[string]string{
		"__NAME__":  name,
		"__VIN__":   vin,
		"__TOPIC__": topic,
	}
	configs := make(map[string]string, len(discoveryData))
	for t, d := range discoveryData {
		for in, out := range mappings {
			d = strings.ReplaceAll(d, in, out)
		}
		configs[fmt.Sprintf(t, discoveryPrefix, vin)] = d
	}
	return configs
}

func init() {
	clientCmd.AddCommand(mqttCmd)

	mqttCmd.Flags().String("mqtt_server", "tcp://127.0.0.1:1883", "Address of MQTT server")
	mqttCmd.Flags().String("mqtt_username", "", "Username to login to MQTT server")
	mqttCmd.Flags().String("mqtt_password", "", "Password to login to MQTT server")
	mqttCmd.Flags().String("mqtt_topic_prefix", "phev", "Prefix for MQTT topics")
	mqttCmd.Flags().Bool("mqtt_disable_register_set_command", false, "Disable vechicle register setting via MQTT")
	mqttCmd.Flags().Bool("mqtt_enable_raw_register_set", false, "Allow writing any car register via set/register/<register>")
	mqttCmd.Flags().Bool("left_hand_drive", true, "Car has its steering wheel on the left (for the front_left/front_right door topics); set false for right-hand drive")
	mqttCmd.Flags().Bool("ha_discovery", true, "Enable Home Assistant MQTT discovery")
	mqttCmd.Flags().String("ha_discovery_prefix", "homeassistant", "Prefix for Home Assistant MQTT discovery")
	mqttCmd.Flags().Duration("update_interval", 5*time.Minute, "How often to request force updates")
	mqttCmd.Flags().Duration("wifi_restart_time", 0, "Attempt to restart Wifi if no connection for this long")
	mqttCmd.Flags().Duration("wifi_restart_retry_time", 2*time.Minute, "Interval to attempt Wifi restart")
	mqttCmd.Flags().String("wifi_restart_command", defaultWifiRestartCmd, "Command to restart Wifi connection to Phev")

	viper.BindPFlag("mqtt_server", mqttCmd.Flags().Lookup("mqtt_server"))
	viper.BindPFlag("mqtt_username", mqttCmd.Flags().Lookup("mqtt_username"))
	viper.BindPFlag("mqtt_password", mqttCmd.Flags().Lookup("mqtt_password"))
	viper.BindPFlag("mqtt_topic_prefix", mqttCmd.Flags().Lookup("mqtt_topic_prefix"))
	viper.BindPFlag("mqtt_disable_register_set_command", mqttCmd.Flags().Lookup("mqtt_disable_register_set_command"))
	viper.BindPFlag("mqtt_enable_raw_register_set", mqttCmd.Flags().Lookup("mqtt_enable_raw_register_set"))
	viper.BindPFlag("left_hand_drive", mqttCmd.Flags().Lookup("left_hand_drive"))
	viper.BindPFlag("ha_discovery", mqttCmd.Flags().Lookup("ha_discovery"))
	viper.BindPFlag("ha_discovery_prefix", mqttCmd.Flags().Lookup("ha_discovery_prefix"))
	viper.BindPFlag("update_interval", mqttCmd.Flags().Lookup("update_interval"))
	viper.BindPFlag("wifi_restart_time", mqttCmd.Flags().Lookup("wifi_restart_time"))
	viper.BindPFlag("wifi_restart_retry_time", mqttCmd.Flags().Lookup("wifi_restart_retry_time"))
	viper.BindPFlag("wifi_restart_command", mqttCmd.Flags().Lookup("wifi_restart_command"))
}
