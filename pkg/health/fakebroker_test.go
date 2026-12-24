package health

import (
	"encoding/binary"
	"io"
	"net"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
)

// dialFakeBroker returns a live *amqp.Connection to an in-process server that speaks just
// the connection handshake and acknowledges connection.close, so a test can close it.
func dialFakeBroker(t *testing.T) *amqp.Connection {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		serveHandshake(c)
	}()
	conn, err := amqp.Dial("amqp://" + ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

// methodFrame encodes a method frame on channel 0 for the given class, method and arguments.
func methodFrame(class, method uint16, args []byte) []byte {
	payload := binary.BigEndian.AppendUint16(nil, class)
	payload = binary.BigEndian.AppendUint16(payload, method)
	payload = append(payload, args...)
	frame := []byte{1, 0, 0}
	frame = binary.BigEndian.AppendUint32(frame, uint32(len(payload)))
	frame = append(frame, payload...)
	return append(frame, 0xCE)
}

func readFrame(r io.Reader) error {
	hdr := make([]byte, 7)
	if _, err := io.ReadFull(r, hdr); err != nil {
		return err
	}
	_, err := io.ReadFull(r, make([]byte, binary.BigEndian.Uint32(hdr[3:])+1))
	return err
}

func longStr(s string) []byte {
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(s))), s...)
}

func serveHandshake(c net.Conn) {
	if _, err := io.ReadFull(c, make([]byte, 8)); err != nil { // protocol header
		return
	}
	start := append([]byte{0, 9}, longStr("")...) // version 0-9, empty server properties
	start = append(start, longStr("PLAIN")...)
	start = append(start, longStr("en_US")...)
	tune := binary.BigEndian.AppendUint16(nil, 0) // channel-max
	tune = binary.BigEndian.AppendUint32(tune, 131072)
	tune = binary.BigEndian.AppendUint16(tune, 0) // heartbeat
	steps := []struct {
		reply []byte
		reads int
	}{
		{methodFrame(10, 10, start), 1},     // connection.start, read start-ok
		{methodFrame(10, 30, tune), 2},      // connection.tune, read tune-ok and open
		{methodFrame(10, 41, []byte{0}), 1}, // connection.open-ok, read connection.close
		{methodFrame(10, 51, nil), 0},       // connection.close-ok
	}
	for _, st := range steps {
		if _, err := c.Write(st.reply); err != nil {
			return
		}
		for range st.reads {
			if err := readFrame(c); err != nil {
				return
			}
		}
	}
}
