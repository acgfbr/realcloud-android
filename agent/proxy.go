package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"time"
)

// The renter's network (decided 08/12/2026): what the renter does on the phone never goes out through
// the host's internet. The platform sends, with the session, the proxy bound to that renter (always the
// same exit IP for the same customer); the agent hands it to the profile's app (PROXY_SET), which makes
// itself the profile's always-on VPN with lockdown and sends everything through the proxy
// (android/host-splash ProxyVpn.java + android/realtun). With lockdown, if the proxy or the VPN fails, the
// profile is offline: it never falls back to the host's IP.

var (
	errProxyInvalid   = errors.New("proxy inválido")
	errProxyNoProfile = errors.New("este celular não isola a rede do locatário (sem perfil de trabalho)")
	errProxyDown      = errors.New("a VPN do perfil não subiu com o proxy do locatário")
)

// validProxyURL: socks5:// or http:// with host and port; the URL goes into a shell command, so only
// characters that are safe inside single quotes reach it.
func validProxyURL(s string) bool {
	if len(s) > 512 || strings.ContainsAny(s, "' \t\r\n\\\"`$") {
		return false
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "socks5" && u.Scheme != "http") || u.Hostname() == "" || u.Port() == "" {
		return false
	}
	return u.Path == "" && u.RawQuery == ""
}

// sessionProxy: the proxy of this session (empty if none or if the session already ended).
func (r *Registry) sessionProxy(serial, sessionID string) (proxy string) {
	r.with(serial, func(d *Device) {
		if d.Session != nil && d.Session.ID == sessionID {
			proxy = d.Session.Proxy
		}
	})
	return
}

// applyProxy hands the proxy to the profile's app and waits for the VPN to be up.
func (r *Registry) applyProxy(ctx context.Context, serial string, user int, proxy string) error {
	if !validProxyURL(proxy) {
		return errProxyInvalid
	}
	res, err := r.hostCmdUser(ctx, serial, user, "PROXY_SET", "--es url "+shellQuote(proxy))
	if err != nil {
		return err
	}
	if !strings.HasPrefix(res, "ok") {
		// app older than 0.26 answers "unknown": no VPN, so no session for a renter that needs a proxy
		return fmt.Errorf("%w: %s", errProxyDown, strings.TrimSpace(res))
	}
	for i := 0; i < 20; i++ {
		if st, err := r.hostCmdUser(ctx, serial, user, "PROXY_STATE", ""); err == nil && strings.HasPrefix(st, "up") {
			r.store.Audit("session_proxy", serial, map[string]any{"user": user, "host": proxyHost(proxy)})
			log.Printf("%s: rede do perfil %d saindo pelo proxy %s", serial, user, proxyHost(proxy))
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return errProxyDown
}

// proxyHost: host:port only, for logs and audit (never the password).
func proxyHost(proxy string) string {
	if u, err := url.Parse(proxy); err == nil {
		return u.Host
	}
	return "?"
}
