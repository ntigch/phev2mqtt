package client

import (
	"net"
	"testing"
	"time"

	"github.com/ntigch/phev2mqtt/protocol"
)

func frame(b ...byte) []byte {
	sum := byte(0)
	for _, x := range b {
		sum += x
	}
	return append(b, sum)
}

// A car that repeats its start request must still be served afterwards.
func TestRepeatedStartRequests(t *testing.T) {
	l, connCh := startTestServer(t)
	defer l.Close()
	c, _ := New(AddressOption(l.Addr().String()))
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	go func() {
		for range c.Recv {
		}
	}()
	var car net.Conn = <-connCh
	for i := 0; i < 8; i++ {
		car.Write(frame(protocol.CmdInMy24StartReq, 3, 0, 1))
		time.Sleep(20 * time.Millisecond)
	}
	car.Write(frame(protocol.CmdInResp, 11, 0, protocol.SettingsRegister, 2, 0, 0, 0, 0, 0, 0, 0))
	for deadline := time.Now().Add(2 * time.Second); c.Settings.Dump() == ""; {
		if time.Now().After(deadline) {
			t.Fatal("message handling stopped after repeated start requests")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// SetRegister must time out, not block, when nothing sends its messages.
func TestSetRegisterTimesOutWithoutConnection(t *testing.T) {
	defer func(d time.Duration) { setRegisterTimeout = d }(setRegisterTimeout)
	setRegisterTimeout = 20 * time.Millisecond
	c, _ := New()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < cap(c.Send)+2; i++ {
			c.SetRegister(0xa, []byte{1})
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("SetRegister blocked")
	}
}

func TestSetRegisterRejectsBadValue(t *testing.T) {
	c, _ := New()
	for _, v := range [][]byte{nil, make([]byte, MaxRegisterData+1)} {
		if err := c.SetRegister(0xa, v); err == nil {
			t.Errorf("SetRegister accepted %d bytes", len(v))
		}
	}
}
