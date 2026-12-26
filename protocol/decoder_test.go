package protocol

import (
	"strings"
	"testing"
)

// frame appends the checksum to an unencrypted message.
func frame(b ...byte) []byte {
	sum := byte(0)
	for _, x := range b {
		sum += x
	}
	return append(b, sum)
}

// Malformed messages with a valid checksum must not crash the process.
func TestDecodeMalformed(t *testing.T) {
	tests := map[string][]byte{
		"length byte 0":        {0x00, 0x00, 0x00, 0x00, 0x00, 0x00},
		"length byte 2":        frame(CmdInResp, 2, 0),
		"length byte 255":      frame(CmdInResp, 255, 0, 1, 2),
		"frame over 255 bytes": frame(append([]byte{CmdInResp, 254, 0, 1}, make([]byte, 251)...)...),
		"bad encoding, empty":  frame(CmdInBadEncoding, 3, 0, 1),
		"short settings":       frame(CmdInResp, 4, 0, SettingsRegister, 1),
		"short VIN":            frame(CmdInResp, 4, 0, VINRegister, 1),
		"unknown message type": frame(0x11, 4, 0, 1, 1),
	}
	for name, data := range tests {
		t.Run(name, func(t *testing.T) {
			for _, m := range NewFromBytes(data, &SecurityKey{}) {
				_ = m.ShortForm()
			}
		})
	}
}

// A register of the wrong length must not read as "all closed, unlocked".
func TestDecodeWrongLengthIsGeneric(t *testing.T) {
	msgs := NewFromBytes(frame(CmdInResp, 4, 0, DoorStatusRegister, 1), &SecurityKey{})
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	if _, ok := msgs[0].Reg.(*RegisterGeneric); !ok {
		t.Errorf("Reg = %T, want *RegisterGeneric", msgs[0].Reg)
	}
}

func TestDecoderStream(t *testing.T) {
	ping := frame(CmdInPingResp, 4, 1, 0xa, 0)
	d, key := &Decoder{}, &SecurityKey{}
	for split := 1; split < len(ping); split++ {
		if got := len(d.Decode(ping[:split], key)); got != 0 {
			t.Fatalf("split %d: got %d messages from a partial frame", split, got)
		}
		if got := len(d.Decode(ping[split:], key)); got != 1 {
			t.Errorf("split %d: got %d messages, want 1", split, got)
		}
	}
}

func TestDecodeAfterNoise(t *testing.T) {
	ping := frame(CmdInPingResp, 4, 1, 0xa, 0)
	for n := 1; n < 8; n++ {
		data := append(make([]byte, n), ping...)
		if got := len(NewFromBytes(data, &SecurityKey{})); got != 1 {
			t.Errorf("%d noise bytes: got %d messages, want 1", n, got)
		}
	}
}

// The VIN and Wifi name must not end up in logs.
func TestShortFormRedacted(t *testing.T) {
	data := append([]byte{CmdInResp, 23, 0, VINRegister, 3}, []byte("JMAXDGG2WGZ000000")...)
	data = frame(append(data, 0, 1)...)
	msgs := NewFromBytes(data, &SecurityKey{})
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	s := msgs[0].ShortForm()
	if strings.Contains(s, "JMAX") || strings.Contains(s, "4a4d4158") || !strings.Contains(s, "redacted") {
		t.Errorf("ShortForm() leaks the VIN: %s", s)
	}
}

func FuzzDecoder(f *testing.F) {
	f.Add(frame(CmdInResp, 4, 0, 0x1d, 50), 3)
	f.Add(frame(CmdInBadEncoding, 3, 0, 1), 0)
	f.Fuzz(func(t *testing.T, data []byte, split int) {
		d, key := &Decoder{}, &SecurityKey{}
		if split < 0 || split > len(data) {
			split = 0
		}
		for _, part := range [][]byte{data[:split], data[split:]} {
			for _, m := range d.Decode(part, key) {
				_ = m.ShortForm()
			}
			if len(d.buf) >= maxFrameLength {
				t.Fatalf("decoder buffers %d bytes", len(d.buf))
			}
		}
	})
}
