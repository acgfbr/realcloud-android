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

// Porta aberta no roteador sem o host mexer em nada (P0.6): pede ao roteador, por UPnP ou
// NAT-PMP, que encaminhe a porta do WebRTC (UDP e TCP) para este computador. Com isso quem aluga
// conecta direto, de qualquer rede. Grátis e automático; se o roteador não deixar (ou houver
// CGNAT), ainda sobram IPv6 e a conexão direta por STUN.

const portmapLease = time.Hour

// Reach é o que o agente sabe sobre como ser alcançado de fora.
type Reach struct {
	Port       int      `json:"port"`
	Method     string   `json:"method"`               // upnp, nat-pmp ou "" (nenhum)
	ExternalIP string   `json:"externalIp,omitempty"` // IPv4 público do roteador
	CGNAT      bool     `json:"cgnat,omitempty"`      // o roteador está atrás de outro NAT da operadora
	IPv6       []string `json:"ipv6,omitempty"`       // IPv6 globais deste computador
	Error      string   `json:"error,omitempty"`
	UpdatedAt  int64    `json:"updatedAt"`
	// velocidade de envio da internet do host (speedtest.go)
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

// Run mapeia a porta e renova antes do prazo do roteador.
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
			wait = 10 * time.Minute // tenta de novo: o roteador pode ter reiniciado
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

// unmap tira a porta do roteador ao desligar o agente (melhor esforço).
func (p *PortMapper) unmap() {
	if gw, err := gateway.DiscoverGateway(); err == nil {
		c := natpmp.NewClientWithTimeout(gw, 2*time.Second)
		c.AddPortMapping("udp", p.port, 0, 0)
		c.AddPortMapping("tcp", p.port, 0, 0)
	}
}

func localIPv4() string {
	c, err := net.Dial("udp4", "1.1.1.1:53") // não envia nada: só escolhe a interface de saída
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

// isPublic: endereço roteável na internet (não privado, não CGNAT 100.64/10, não link-local).
func isPublic(a netip.Addr) bool {
	if !a.IsGlobalUnicast() || a.IsPrivate() {
		return false
	}
	if a.Is4() {
		b := a.As4()
		if b[0] == 100 && b[1]&0xc0 == 64 {
			return false // CGNAT da operadora
		}
	}
	return true
}
