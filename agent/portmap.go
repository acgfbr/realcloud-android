package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/huin/goupnp/dcps/internetgateway2"
	"github.com/jackpal/gateway"
	natpmp "github.com/jackpal/go-nat-pmp"
)

// Port opened on the router without the host touching anything (P0.6): asks the router, via UPnP or
// NAT-PMP, to forward the WebRTC port (UDP and TCP) to this computer. That way renters
// connect directly, from any network. Free and automatic; if the router does not allow it (or there is
// CGNAT), IPv6 and the direct STUN connection are still left.

const portmapLease = time.Hour

// Reach is what the agent knows about how it can be reached from outside.
type Reach struct {
	Port       int      `json:"port"`
	Method     string   `json:"method"`               // upnp, nat-pmp or "" (none)
	ExternalIP string   `json:"externalIp,omitempty"` // router's public IPv4
	CGNAT      bool     `json:"cgnat,omitempty"`      // the router is behind another NAT from the ISP
	IPv6       []string `json:"ipv6,omitempty"`       // this computer's global IPv6 addresses
	Error      string   `json:"error,omitempty"`
	UpdatedAt  int64    `json:"updatedAt"`
	// upload speed of the host's internet (speedtest.go)
	UploadMbps float64 `json:"uploadMbps,omitempty"`
	UploadAt   int64   `json:"uploadAt,omitempty"`
}

type PortMapper struct {
	port int
	mu   sync.Mutex
	cur  Reach
}

func NewPortMapper(port int) *PortMapper { return &PortMapper{port: port} }

func (p *PortMapper) Reach() Reach {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cur
}

// Run maps the port and renews it before the router's lease expires.
func (p *PortMapper) Run(ctx context.Context) {
	for {
		r := p.mapOnce(ctx)
		p.mu.Lock()
		p.cur = r
		p.mu.Unlock()
		switch {
		case r.Method != "" && r.CGNAT:
			log.Printf("porta %d aberta no roteador por %s, mas o roteador está atrás de CGNAT da operadora (%s): de fora, só IPv6", p.port, r.Method, r.ExternalIP)
		case r.Method != "":
			log.Printf("porta %d aberta no roteador por %s: alcançável em %s:%d", p.port, r.Method, r.ExternalIP, p.port)
		default:
			log.Printf("porta %d: roteador não abriu a porta (%s); de fora, só IPv6/STUN", p.port, r.Error)
		}
		wait := portmapLease / 2
		if r.Method == "" {
			wait = 10 * time.Minute // try again: the router may have rebooted
		}
		select {
		case <-ctx.Done():
			p.unmap()
			return
		case <-time.After(wait):
		}
	}
}

func (p *PortMapper) mapOnce(ctx context.Context) Reach {
	r := Reach{Port: p.port, IPv6: globalIPv6(), UpdatedAt: time.Now().UnixMilli()}
	local := localIPv4()
	if local == "" {
		r.Error = "sem IPv4 local"
		return r
	}
	var errs []string
	if ip, err := p.upnp(ctx, local); err == nil {
		r.Method, r.ExternalIP = "upnp", ip
	} else {
		errs = append(errs, "UPnP: "+err.Error())
		if ip, err := p.natpmp(); err == nil {
			r.Method, r.ExternalIP = "nat-pmp", ip
		} else {
			errs = append(errs, "NAT-PMP: "+err.Error())
		}
	}
	if r.Method == "" {
		r.Error = fmt.Sprint(errs)
	}
	if a, err := netip.ParseAddr(r.ExternalIP); err == nil {
		r.CGNAT = !isPublic(a)
	}
	return r
}

type upnpClient interface {
	AddPortMappingCtx(ctx context.Context, remoteHost string, extPort uint16, proto string, intPort uint16, intClient string, enabled bool, desc string, lease uint32) error
	GetExternalIPAddressCtx(ctx context.Context) (string, error)
}

func (p *PortMapper) upnp(ctx context.Context, local string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var clients []upnpClient
	if cs, _, err := internetgateway2.NewWANIPConnection2ClientsCtx(ctx); err == nil {
		for _, c := range cs {
			clients = append(clients, c)
		}
	}
	if cs, _, err := internetgateway2.NewWANIPConnection1ClientsCtx(ctx); err == nil {
		for _, c := range cs {
			clients = append(clients, c)
		}
	}
	if cs, _, err := internetgateway2.NewWANPPPConnection1ClientsCtx(ctx); err == nil {
		for _, c := range cs {
			clients = append(clients, c)
		}
	}
	if len(clients) == 0 {
		return "", fmt.Errorf("nenhum roteador com UPnP respondeu")
	}
	var last error
	for _, c := range clients {
		ok := true
		for _, proto := range []string{"UDP", "TCP"} {
			if err := c.AddPortMappingCtx(ctx, "", uint16(p.port), proto, uint16(p.port), local, true, "Real Cloud WebRTC", uint32(portmapLease.Seconds())); err != nil {
				last, ok = err, false
				break
			}
		}
		if ok {
			ip, err := c.GetExternalIPAddressCtx(ctx)
			if err != nil {
				return "", err
			}
			return ip, nil
		}
	}
	return "", last
}

func (p *PortMapper) natpmp() (string, error) {
	gw, err := gateway.DiscoverGateway()
	if err != nil {
		return "", err
	}
	c := natpmp.NewClientWithTimeout(gw, 3*time.Second)
	for _, proto := range []string{"udp", "tcp"} {
		if _, err := c.AddPortMapping(proto, p.port, p.port, int(portmapLease.Seconds())); err != nil {
			return "", err
		}
	}
	ext, err := c.GetExternalAddress()
	if err != nil {
		return "", err
	}
	return net.IP(ext.ExternalIPAddress[:]).String(), nil
}

// unmap removes the port from the router when the agent shuts down (best effort).
func (p *PortMapper) unmap() {
	if gw, err := gateway.DiscoverGateway(); err == nil {
		c := natpmp.NewClientWithTimeout(gw, 2*time.Second)
		c.AddPortMapping("udp", p.port, 0, 0)
		c.AddPortMapping("tcp", p.port, 0, 0)
	}
}

func localIPv4() string {
	c, err := net.Dial("udp4", "1.1.1.1:53") // sends nothing: only picks the outgoing interface
	if err != nil {
		return ""
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP.String()
}

func globalIPv6() []string {
	var out []string
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok || n.IP.To4() != nil {
			continue
		}
		if ip, ok := netip.AddrFromSlice(n.IP); ok && isPublic(ip) {
			out = append(out, ip.String())
		}
	}
	return out
}

// isPublic: address routable on the internet (not private, not CGNAT 100.64/10, not link-local).
func isPublic(a netip.Addr) bool {
	if !a.IsGlobalUnicast() || a.IsPrivate() {
		return false
	}
	if a.Is4() {
		b := a.As4()
		if b[0] == 100 && b[1]&0xc0 == 64 {
			return false // ISP's CGNAT
		}
	}
	return true
}
