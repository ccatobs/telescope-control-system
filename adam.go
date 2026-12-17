package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// ADAM-6051 digital output coils (0-based Modbus addresses;
// mbpoll's -r flag is 1-based, so these are its -r 17 & -r 18)
const (
	adamEstopCoil    = 16 // 1 = E-stop triggered
	adamPowerOffCoil = 17 // 1 = telescope power off
)

const (
	adamUnitID  = 1
	adamTimeout = 2 * time.Second
)

// ADAM is a minimal Modbus/TCP client for the ADAM-6051 I/O module,
// which can trigger the telescope's E-stop & switch its power.
type ADAM struct {
	addr string
	mu   sync.Mutex // one request at a time
	tid  uint16     // transaction id
}

func NewADAM(addr string) *ADAM {
	return &ADAM{addr: addr}
}

// request sends a Modbus PDU, and returns the response PDU.
func (a *ADAM) request(pdu []byte) ([]byte, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	conn, err := net.DialTimeout("tcp", a.addr, adamTimeout)
	if err != nil {
		return nil, fmt.Errorf("adam: %w", err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(adamTimeout))

	a.tid++
	req := make([]byte, 7, 7+len(pdu))
	binary.BigEndian.PutUint16(req[0:], a.tid)
	binary.BigEndian.PutUint16(req[2:], 0) // protocol id
	binary.BigEndian.PutUint16(req[4:], uint16(1+len(pdu)))
	req[6] = adamUnitID
	req = append(req, pdu...)
	if _, err = conn.Write(req); err != nil {
		return nil, fmt.Errorf("adam: %w", err)
	}

	var hdr [7]byte
	if _, err = io.ReadFull(conn, hdr[:]); err != nil {
		return nil, fmt.Errorf("adam: %w", err)
	}
	if tid := binary.BigEndian.Uint16(hdr[0:]); tid != a.tid {
		return nil, fmt.Errorf("adam: transaction id mismatch (%d != %d)", tid, a.tid)
	}
	n := int(binary.BigEndian.Uint16(hdr[4:]))
	if n < 2 || n > 254 {
		return nil, fmt.Errorf("adam: bad response length %d", n)
	}
	resp := make([]byte, n-1)
	if _, err = io.ReadFull(conn, resp); err != nil {
		return nil, fmt.Errorf("adam: %w", err)
	}
	if resp[0] == pdu[0]|0x80 {
		code := byte(0)
		if len(resp) > 1 {
			code = resp[1]
		}
		return nil, fmt.Errorf("adam: modbus exception %d (function %d)", code, pdu[0])
	}
	if resp[0] != pdu[0] {
		return nil, fmt.Errorf("adam: unexpected function code %d", resp[0])
	}
	return resp, nil
}

// WriteCoil sets a single coil (Modbus function 5).
func (a *ADAM) WriteCoil(addr uint16, on bool) error {
	pdu := []byte{5, 0, 0, 0, 0}
	binary.BigEndian.PutUint16(pdu[1:], addr)
	if on {
		pdu[3] = 0xff
	}
	resp, err := a.request(pdu)
	if err != nil {
		return err
	}
	if len(resp) != len(pdu) || string(resp) != string(pdu) {
		return fmt.Errorf("adam: bad write coil response % x", resp)
	}
	return nil
}

// ReadCoil reads a single coil (Modbus function 1).
func (a *ADAM) ReadCoil(addr uint16) (bool, error) {
	pdu := []byte{1, 0, 0, 0, 1}
	binary.BigEndian.PutUint16(pdu[1:], addr)
	resp, err := a.request(pdu)
	if err != nil {
		return false, err
	}
	if len(resp) != 3 || resp[1] != 1 {
		return false, fmt.Errorf("adam: bad read coil response % x", resp)
	}
	return resp[2]&1 != 0, nil
}

func (a *ADAM) TriggerEstop() error { return a.WriteCoil(adamEstopCoil, true) }
func (a *ADAM) ClearEstop() error   { return a.WriteCoil(adamEstopCoil, false) }
func (a *ADAM) PowerOff() error     { return a.WriteCoil(adamPowerOffCoil, true) }
func (a *ADAM) PowerOn() error      { return a.WriteCoil(adamPowerOffCoil, false) }

func (a *ADAM) EstopTriggered() (bool, error) { return a.ReadCoil(adamEstopCoil) }

func (a *ADAM) PowerIsOn() (bool, error) {
	off, err := a.ReadCoil(adamPowerOffCoil)
	return !off, err
}
