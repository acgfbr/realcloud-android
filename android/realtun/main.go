//go:build linux

// realtun: the network side of the renter's work profile. The phone app's VpnService (ProxyVpn.java)
// captures every packet of the profile in a TUN device and hands its file descriptor to this process
// over an abstract unix socket; this process runs a userspace TCP/IP stack (gVisor, via tun2socks) and
// sends each TCP connection out through the renter's SOCKS5/HTTP proxy. Nothing from the profile leaves
// through the host's own internet connection.
//
// UDP: many proxy plans refuse SOCKS5 UDP ASSOCIATE, so DNS (port 53) is sent as
// DNS-over-TCP through the proxy and any other UDP is dropped (apps fall back from QUIC to TCP).
//
// Usage: librealtun.so -sock NAME   (the proxy URL comes on the first line of stdin, not in argv)
package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/xjasonlyu/tun2socks/v2/engine"
	M "github.com/xjasonlyu/tun2socks/v2/metadata"
	"github.com/xjasonlyu/tun2socks/v2/proxy"
	"github.com/xjasonlyu/tun2socks/v2/tunnel"
)

func main() {
	sock := flag.String("sock", "", "abstract unix socket name that receives the TUN fd")
	flag.Parse()
	log.SetFlags(0)
	log.SetPrefix("realtun: ")
	if *sock == "" {
		log.Fatal("missing -sock")
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		log.Fatal("missing proxy URL on stdin")
	}
	proxyURL := strings.TrimSpace(line)

	conn, fd, err := receiveFD(*sock)
	if err != nil {
		log.Fatal(err)
	}
	engine.Insert(&engine.Key{
		Device:     fmt.Sprintf("fd://%d", fd),
		Proxy:      proxyURL,
		MTU:        1500,
		LogLevel:   "warn",
		UDPTimeout: 30 * time.Second,
	})
	engine.Start()
	tunnel.T().SetProxy(&dnsOverTCP{Proxy: tunnel.T().Proxy()})
	log.Print("up")

	// The VpnService keeps the socket open while the VPN is up; when it closes (VPN stopped, app
	// killed), this process goes away with it.
	io.Copy(io.Discard, conn)
	log.Print("control socket closed, exiting")
	os.Exit(0)
}

// receiveFD accepts one connection from our own app (same uid) and reads the TUN fd (SCM_RIGHTS).
func receiveFD(name string) (*net.UnixConn, int, error) {
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: "@" + name, Net: "unix"})
	if err != nil {
		return nil, 0, err
	}
	defer l.Close()
	l.SetDeadline(time.Now().Add(30 * time.Second))
	for {
		c, err := l.AcceptUnix()
		if err != nil {
			return nil, 0, err
		}
		if !sameUID(c) {
			c.Close()
			continue
		}
		buf := make([]byte, 1)
		oob := make([]byte, syscall.CmsgSpace(4))
		_, oobn, _, _, err := c.ReadMsgUnix(buf, oob)
		if err != nil {
			c.Close()
			return nil, 0, err
		}
		msgs, err := syscall.ParseSocketControlMessage(oob[:oobn])
		if err != nil || len(msgs) == 0 {
			c.Close()
			return nil, 0, errors.New("no fd received")
		}
		fds, err := syscall.ParseUnixRights(&msgs[0])
		if err != nil || len(fds) == 0 {
			c.Close()
			return nil, 0, errors.New("no fd received")
		}
		return c, fds[0], nil
	}
}

func sameUID(c *net.UnixConn) bool {
	raw, err := c.SyscallConn()
	if err != nil {
		return false
	}
	var cred *syscall.Ucred
	raw.Control(func(fd uintptr) {
		cred, _ = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	})
	return cred != nil && int(cred.Uid) == os.Getuid()
}

// dnsOverTCP keeps TCP as is and turns UDP port 53 into DNS-over-TCP through the same proxy.
type dnsOverTCP struct{ proxy.Proxy }

func (d *dnsOverTCP) DialUDP(md *M.Metadata) (net.PacketConn, error) {
	if md.DstPort != 53 {
		return nil, errors.New("udp not supported by the proxy")
	}
	return &dnsConn{p: d.Proxy, md: *md, answers: make(chan []byte, 8), closed: make(chan struct{})}, nil
}

type dnsConn struct {
	p       proxy.Proxy
	md      M.Metadata
	answers chan []byte
	closed  chan struct{}
	once    sync.Once

	mu       sync.Mutex
	deadline time.Time
}

func (c *dnsConn) WriteTo(b []byte, to net.Addr) (int, error) {
	q := append([]byte(nil), b...)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		md := c.md
		md.Network = M.TCP
		conn, err := c.p.DialContext(ctx, &md)
		if err != nil {
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(10 * time.Second))
		msg := make([]byte, 2+len(q))
		binary.BigEndian.PutUint16(msg, uint16(len(q)))
		copy(msg[2:], q)
		if _, err := conn.Write(msg); err != nil {
			return
		}
		var n uint16
		if err := binary.Read(conn, binary.BigEndian, &n); err != nil {
			return
		}
		a := make([]byte, n)
		if _, err := io.ReadFull(conn, a); err != nil {
			return
		}
		select {
		case c.answers <- a:
		case <-c.closed:
		}
	}()
	return len(b), nil
}

func (c *dnsConn) ReadFrom(b []byte) (int, net.Addr, error) {
	c.mu.Lock()
	dl := c.deadline
	c.mu.Unlock()
	var timeout <-chan time.Time
	if !dl.IsZero() {
		t := time.NewTimer(time.Until(dl))
		defer t.Stop()
		timeout = t.C
	}
	select {
	case a := <-c.answers:
		return copy(b, a), c.md.UDPAddr(), nil
	case <-c.closed:
		return 0, nil, io.EOF
	case <-timeout:
		return 0, nil, os.ErrDeadlineExceeded
	}
}

func (c *dnsConn) Close() error                     { c.once.Do(func() { close(c.closed) }); return nil }
func (c *dnsConn) LocalAddr() net.Addr              { return &net.UDPAddr{IP: net.IPv4zero} }
func (c *dnsConn) SetDeadline(t time.Time) error    { return c.SetReadDeadline(t) }
func (c *dnsConn) SetWriteDeadline(time.Time) error { return nil }
func (c *dnsConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	return nil
}
