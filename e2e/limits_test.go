package e2e

import (
	"encoding/binary"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestHeaderSize(t *testing.T) {
	be := startBackend(t, "A", false)
	f := startFerry(t, cfgJSON("", []string{be.addr}, oneRoute))
	if code := rawStatus(t, f.addr, "/", "a", "X-Big: "+strings.Repeat("a", 32<<10)); code != 200 {
		t.Errorf("header of 32 KiB: status %d, want 200", code)
	}
	if code := rawStatus(t, f.addr, "/", "a", "X-Big: "+strings.Repeat("a", 100<<10)); code != 431 {
		t.Errorf("header of 100 KiB: status %d, want 431", code)
	}
}

// The first frame of an HTTP/2 server announces its limits (RFC 9113, 6.5).
func TestHTTP2Settings(t *testing.T) {
	be := startBackend(t, "A", false)
	f := startFerry(t, cfgJSON(`"h2c":true,`, []string{be.addr}, oneRoute))
	c, err := net.Dial("tcp", f.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	io.WriteString(c, "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n\x00\x00\x00\x04\x00\x00\x00\x00\x00")
	head := make([]byte, 9)
	if _, err := io.ReadFull(c, head); err != nil || head[3] != 4 {
		t.Fatalf("first frame %v, %v, want SETTINGS", head, err)
	}
	body := make([]byte, int(head[0])<<16|int(head[1])<<8|int(head[2]))
	if _, err := io.ReadFull(c, body); err != nil {
		t.Fatal(err)
	}
	got := map[uint16]uint32{}
	for ; len(body) >= 6; body = body[6:] {
		got[binary.BigEndian.Uint16(body)] = binary.BigEndian.Uint32(body[2:])
	}
	const maxStreams, maxHeaderList = 3, 6
	if got[maxStreams] != 100 || got[maxHeaderList] > 70_000 || got[maxHeaderList] == 0 {
		t.Errorf("settings %v, want 100 streams and headers of about 64 KiB", got)
	}
}
