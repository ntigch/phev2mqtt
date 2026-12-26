package cmd

import (
	"testing"

	"github.com/ntigch/phev2mqtt/client"
	"github.com/ntigch/phev2mqtt/protocol"
)

type testMessage struct {
	topic, payload string
	retained       bool
}

func (m testMessage) Duplicate() bool   { return false }
func (m testMessage) Qos() byte         { return 0 }
func (m testMessage) Retained() bool    { return m.retained }
func (m testMessage) Topic() string     { return m.topic }
func (m testMessage) MessageID() uint16 { return 0 }
func (m testMessage) Payload() []byte   { return []byte(m.payload) }
func (m testMessage) Ack()              {}

func TestSetCommandRules(t *testing.T) {
	tests := []struct {
		name  string
		raw   bool
		msg   testMessage
		queue int
	}{
		{"raw writes off by default", false, testMessage{"phev/set/register/15", "01", false}, 0},
		{"raw write when enabled", true, testMessage{"phev/set/register/0b", "01", false}, 1},
		{"empty register", true, testMessage{"phev/set/register/", "01", false}, 0},
		{"long register", true, testMessage{"phev/set/register/0b0b", "01", false}, 0},
		{"empty value", true, testMessage{"phev/set/register/0b", "", false}, 0},
		{"retained command", true, testMessage{"phev/set/headlights", "on", true}, 0},
		{"live command", false, testMessage{"phev/set/headlights", "on", false}, 1},
		{"climate mode mode", false, testMessage{"phev/set/climate/mode", "mode", false}, 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			phev, _ := client.New()
			m := &mqttClient{prefix: "phev", haDiscoveryPrefix: "homeassistant", rawRegisterSet: test.raw,
				climateDuration: defaultClimateDuration, commands: make(chan carCommand, commandQueueSize)}
			m.setPhev(phev)
			m.handleIncomingMqtt(nil, test.msg)
			if got := len(m.commands); got != test.queue {
				t.Errorf("queued %d commands, want %d", got, test.queue)
			}
		})
	}
}

func TestCommandNotCarriedToNextConnection(t *testing.T) {
	m := &mqttClient{commands: make(chan carCommand, commandQueueSize)}
	first, _ := client.New()
	second, _ := client.New()
	m.setPhev(first)
	m.enqueue("test", func(*client.Client) error { t.Error("stale command ran"); return nil })
	m.setPhev(second)
	close(m.commands)
	m.runCommands()
}

func TestMalformedVINRejected(t *testing.T) {
	// The VIN as decoded from a real register must still be accepted.
	reg := &protocol.RegisterVIN{}
	reg.Decode(&protocol.PhevMessage{Register: protocol.VINRegister,
		Data: append(append([]byte{3}, "JMAXDGG2WGZ000000"...), 0, 1)})
	if !validVIN.MatchString(reg.VIN) {
		t.Errorf("rejected decoded VIN %q", reg.VIN)
	}
	for _, vin := range []string{"", `JMAXDGG2WGZ00000"`, "JMAXDGG2WGZ/00000"} {
		if validVIN.MatchString(vin) {
			t.Errorf("accepted VIN %q", vin)
		}
	}
}

func TestDefaultsAreClosed(t *testing.T) {
	if got := mqttCmd.Flags().Lookup("mqtt_enable_raw_register_set").DefValue; got != "false" {
		t.Errorf("mqtt_enable_raw_register_set defaults to %s", got)
	}
}

func TestLeftHandDriveIsDefault(t *testing.T) {
	if got := mqttCmd.Flags().Lookup("left_hand_drive").DefValue; got != "true" {
		t.Errorf("left_hand_drive defaults to %s", got)
	}
}
