package main

import (
	"bytes"
	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
	"net"
	"net/url"
	"os"
	"sync/atomic"
	"syscall"
	"time"
)

const protocolICMP = 1
const protocolIPv6ICMP = 58

// Every request has its own ID and sequence number to find the reply to it
var pingCounter atomic.Uint32

func ipv4Payload(b []byte) []byte {
	if len(b) < ipv4.HeaderLen {
		return b
	}
	hdrlen := int(b[0]&0x0f) << 2
	if len(b) < hdrlen {
		return b
	}
	return b[hdrlen:]
}

//rtt is in nanoseconds
//TODO: check checksumm
func Ping(host string, isV4 bool) (rtt int64, up bool, err error) {
	//Prevent panic
	defer func() {
		if r := recover(); r != nil {
			rtt = -1
			up = false
			err = r.(error)
			return
		}
	}()

	var c net.Conn
	if isV4 {
		c, err = net.Dial("ip4:icmp", host)
	} else {
		c, err = net.Dial("ip6:ipv6-icmp", host)
	}
	if err != nil {
		return -1, false, nil
	}

	err = c.SetDeadline(time.Now().Add(time.Duration(Config.Checks.Timeout) * time.Second))
	if err != nil {
		return -1, false, err
	}
	defer c.Close()

	counter := pingCounter.Add(1)
	xid := int(counter >> 16)
	xseq := int(counter & 0xffff)
	start := time.Now()
	//Other programs can use the same ID and sequence number
	xdata := I64ToB(start.UnixNano())
	xdata = append(xdata, I64ToB(int64(os.Getpid()))...)

	var rq []byte
	if isV4 {
		rq, err = (&icmp.Message{
			Type: ipv4.ICMPTypeEcho,
			Code: 0,
			Body: &icmp.Echo{
				ID: xid, Seq: xseq,
				Data: xdata,
			},
		}).Marshal(nil)
	} else {
		rq, err = (&icmp.Message{
			Type: ipv6.ICMPTypeEchoRequest,
			Code: 0,
			Body: &icmp.Echo{
				ID: xid, Seq: xseq,
				Data: xdata,
			},
		}).Marshal(nil)
	}

	if err != nil {
		return -1, false, err
	}

	if _, err := c.Write(rq); err != nil {
		return -1, false, err
	}

	buf := make([]byte, 65535)
	//Socket receives all ICMP packets from this host, including replies to other requests.
	//Skip them until there is a reply to this one or the deadline set above is reached.
	for {
		var n int
		n, err = c.Read(buf)
		rtt = int64(time.Since(start))
		if err != nil {
			switch err := err.(type) {
			case *net.OpError:
				if err.Timeout() {
					return rtt, false, nil
				}
				if sysErr, ok := err.Err.(*os.SyscallError); ok {
					if errno, ok := sysErr.Err.(syscall.Errno); ok {
						if errno == syscall.ECONNABORTED || errno == syscall.ECONNRESET || errno == syscall.ECONNREFUSED || errno == syscall.ENETUNREACH || errno == syscall.EHOSTUNREACH || errno == syscall.EHOSTDOWN ||
							errno == syscall.Errno(10053) || errno == syscall.Errno(10054) || errno == syscall.Errno(10061) || errno == syscall.Errno(10060) {
							return rtt, false, nil
						}
					}
				}
			case *url.Error:
				if err, ok := err.Err.(net.Error); ok && err.Timeout() {
					return rtt, false, nil
				}
				if opErr, ok := err.Err.(*net.OpError); ok {
					if sysErr, ok := opErr.Err.(*os.SyscallError); ok {
						if errno, ok := sysErr.Err.(syscall.Errno); ok {
							if errno == syscall.ECONNABORTED || errno == syscall.ECONNRESET || errno == syscall.ECONNREFUSED || errno == syscall.ENETUNREACH || errno == syscall.EHOSTUNREACH || errno == syscall.EHOSTDOWN ||
								errno == syscall.Errno(10053) || errno == syscall.Errno(10054) || errno == syscall.Errno(10061) || errno == syscall.Errno(10060) {
								return rtt, false, nil
							}
						}
					}
				}
			case net.Error:
				if err.Timeout() {
					return rtt, false, nil
				}
			}
			return rtt, false, err
		}

		if isPingReply(buf[:n], isV4, xid, xseq, xdata) {
			return rtt, true, nil
		}
	}
}

func isPingReply(rsp []byte, isV4 bool, xid int, xseq int, xdata []byte) bool {
	var m *icmp.Message
	var err error
	if isV4 {
		m, err = icmp.ParseMessage(protocolICMP, ipv4Payload(rsp))
		if err != nil || m.Type != ipv4.ICMPTypeEchoReply {
			return false
		}
	} else {
		m, err = icmp.ParseMessage(protocolIPv6ICMP, rsp)
		if err != nil || m.Type != ipv6.ICMPTypeEchoReply {
			return false
		}
	}

	p, ok := m.Body.(*icmp.Echo)
	return ok && p.ID == xid && p.Seq == xseq && bytes.Equal(p.Data, xdata)
}
