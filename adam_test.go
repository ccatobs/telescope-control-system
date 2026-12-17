package main

import (
	"encoding/binary"
	"io"
	"net"
	"testing"
)

// fakeADAM serves Modbus/TCP read & write single coil requests.
func fakeADAM(t *testing.T) (addr string, coils map[uint16]bool) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	coils = map[uint16]bool{}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var hdr [7]byte
			if _, err := io.ReadFull(conn, hdr[:]); err != nil {
				conn.Close()
				continue
			}
			pdu := make([]byte, binary.BigEndian.Uint16(hdr[4:])-1)
			io.ReadFull(conn, pdu)
			a := binary.BigEndian.Uint16(pdu[1:])
			var resp []byte
			switch {
			case pdu[0] == 5 && a < 32:
				coils[a] = pdu[3] == 0xff
				resp = pdu
			case pdu[0] == 1 && a < 32:
				b := byte(0)
				if coils[a] {
					b = 1
				}
				resp = []byte{1, 1, b}
			default:
				resp = []byte{pdu[0] | 0x80, 2} // illegal data address
			}
			binary.BigEndian.PutUint16(hdr[4:], uint16(1+len(resp)))
			conn.Write(append(hdr[:], resp...))
			conn.Close()
		}
	}()
	return ln.Addr().String(), coils
}

func TestADAM(t *testing.T) {
	addr, coils := fakeADAM(t)
	a := NewADAM(addr)

	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	check(a.TriggerEstop())
	if !coils[16] {
		t.Error("estop coil not set")
	}
	triggered, err := a.EstopTriggered()
	check(err)
	if !triggered {
		t.Error("estop not reported triggered")
	}
	check(a.ClearEstop())
	if coils[16] {
		t.Error("estop coil not cleared")
	}

	check(a.PowerOff())
	if !coils[17] {
		t.Error("power off coil not set")
	}
	on, err := a.PowerIsOn()
	check(err)
	if on {
		t.Error("power reported on")
	}
	check(a.PowerOn())
	on, err = a.PowerIsOn()
	check(err)
	if !on {
		t.Error("power reported off")
	}

	if err := a.WriteCoil(100, true); err == nil {
		t.Error("expected modbus exception")
	}
}
