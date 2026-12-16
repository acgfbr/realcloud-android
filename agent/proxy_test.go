package main

import "testing"

func TestValidProxyURL(t *testing.T) {
	ok := []string{"socks5://u:p@1.2.3.4:1080", "http://h.example:3128", "socks5://a%27b:x%20y%24@1.2.3.4:1"}
	bad := []string{"", "socks5://1.2.3.4", "https://u:p@h:1", "socks5://u:p@h:1/x", "socks5://u:p'@h:1", "socks5://u:p@h:1; reboot",
		"socks5://u:$(x)@h:1", "socks5://u:`x`@h:1", "ftp://h:1"}
	for _, s := range ok {
		if !validProxyURL(s) {
			t.Errorf("deveria aceitar %q", s)
		}
	}
	for _, s := range bad {
		if validProxyURL(s) {
			t.Errorf("deveria recusar %q", s)
		}
	}
	if got := proxyHost("socks5://u:secret@1.2.3.4:1080"); got != "1.2.3.4:1080" {
		t.Errorf("proxyHost = %q", got)
	}
}
