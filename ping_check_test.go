package main

import (
	"errors"
	"net"
	"os"
	"sync"
	"testing"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv6"
)

func TestIsPingReply(t *testing.T) {
	data := []byte("data")
	packet := func(typ icmp.Type, id int, seq int, data string) []byte {
		b, err := (&icmp.Message{Type: typ, Body: &icmp.Echo{ID: id, Seq: seq, Data: []byte(data)}}).Marshal(nil)
		noError(t, err)
		return b
	}
	for name, c := range map[string]struct {
		packet []byte
		want   bool
	}{
		"reply":          {packet(ipv6.ICMPTypeEchoReply, 1, 2, "data"), true},
		"own request":    {packet(ipv6.ICMPTypeEchoRequest, 1, 2, "data"), false},
		"other id":       {packet(ipv6.ICMPTypeEchoReply, 3, 2, "data"), false},
		"other sequence": {packet(ipv6.ICMPTypeEchoReply, 1, 3, "data"), false},
		"other program":  {packet(ipv6.ICMPTypeEchoReply, 1, 2, "other"), false},
		"too short":      {[]byte{1}, false},
		"empty":          {nil, false},
	} {
		if got := isPingReply(c.packet, false, 1, 2, data); got != c.want {
			t.Errorf("%s: got %v, want %v", name, got, c.want)
		}
	}
	// Header length is longer than the packet
	isPingReply(append([]byte{0x4f}, make([]byte, 20)...), true, 1, 2, data)
}

// Replies to all requests are received by every socket
func TestPingConcurrent(t *testing.T) {
	c, err := net.Dial("ip4:icmp", "127.0.0.1")
	if errors.Is(err, os.ErrPermission) {
		t.Skip("no permission to create raw socket")
	}
	noError(t, err)
	c.Close()

	setTestConfig(t)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		for host, isV4 := range map[string]bool{"127.0.0.1": true, "::1": false} {
			wg.Go(func() {
				_, up, err := Ping(host, isV4)
				if err != nil || !up {
					t.Errorf("%s: up %v, error %v", host, up, err)
				}
			})
		}
	}
	wg.Wait()
}
